//go:build integration

// Command stubbroker is a deliberately minimal MQTT 3.1.1 broker used by the
// integration test suite to reproduce the failure mode sc-106107 fixed: a broker
// that completes the TLS handshake, answers CONNECT with a normal CONNACK, and
// keeps answering PINGREQ so keepalive stays healthy — while never sending
// SUBACK for the client's SUBSCRIBE.
//
// That combination is what Azure IoT Hub produces when it throttles a device,
// and what a middlebox that half-opens a connection (stateful firewall or VPN
// idle-timeout, captive portal, some SD-WAN appliances) produces incidentally.
// It cannot be simulated by cutting the network — a severed connection is
// detected by keepalive and surfaces as a normal reconnect. It has to be a
// broker that stays alive and simply withholds the acknowledgement.
//
// The broker implements only the packet types the agent exercises and keeps no
// session state; it is a test fixture, not a usable MQTT server.
//
// It mints its own certificate chain on startup and writes the CA certificate to
// -ca-out so the caller can install it into the host trust store, since the agent
// verifies the broker's TLS certificate against the system roots like any other
// Azure IoT Hub connection. The certificate always carries the loopback
// addresses as SANs, so the agent can be pointed straight at 127.0.0.1 and no
// hosts-file entry (nor any name resolution) is involved.
//
// Whether a SUBSCRIBE is acknowledged is read from -mode-file on every packet,
// so the harness can flip the broker between withholding and acknowledging
// without restarting it or disturbing the live connection.
//
// It sits behind the `integration` build tag so it stays out of
// `go test ./...`: as an untested CI fixture its statements would otherwise
// count against the repository coverage threshold. It is still linted, because
// the tag is listed in .golangci.yml. Build it with
// `go build -tags integration ./test/stubbroker`.
package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// MQTT 3.1.1 control packet types, in the high nibble of the fixed header.
const (
	pktConnect     byte = 1
	pktConnack     byte = 2
	pktPublish     byte = 3
	pktPuback      byte = 4
	pktSubscribe   byte = 8
	pktSuback      byte = 9
	pktUnsubscribe byte = 10
	pktUnsuback    byte = 11
	pktPingreq     byte = 12
	pktPingresp    byte = 13
	pktDisconnect  byte = 14
)

// modeAck is the -mode-file content that makes the broker acknowledge
// subscriptions normally. Any other content (including a missing file) withholds
// the acknowledgement, so the default — and the failure mode on a misconfigured
// harness — is the one the scenario is built around.
const modeAck = "ack"

// certValidity is deliberately short. macOS rejects TLS server certificates with
// an excessive lifetime even when the issuing root is locally trusted, so a
// long-lived fixture certificate would fail verification on one of the three
// platforms only.
const certValidity = 30 * 24 * time.Hour

// The fixture's two CAs. brokerCAName is in the host's trust store while a job
// runs, so privateCAName must differ: a verifier that looks an issuer up by
// name would otherwise find the trusted one.
const (
	brokerCAName  = "Rewst Integration Test Stub Broker CA"
	privateCAName = "Rewst Integration Test Private Postback CA"
)

func main() {
	listen := flag.String("listen", ":8883", "address to listen on")
	host := flag.String("host", "", "DNS name to issue the server certificate for (required)")
	caOut := flag.String("ca-out", "", "path to write the CA certificate PEM to (required)")
	modeFile := flag.String(
		"mode-file",
		"",
		fmt.Sprintf("path to a file containing %q to acknowledge subscriptions; "+
			"any other content withholds SUBACK", modeAck),
	)
	engineListen := flag.String(
		"engine-listen",
		"",
		"plain-HTTP address for the stand-in engine (trigger + control surface); empty disables (sc-117887)",
	)
	postbackListen := flag.String(
		"postback-listen",
		"",
		"TLS address for the stand-in engine's postback receiver, served with the broker's CA; empty disables",
	)
	privatePostbackListen := flag.String(
		"private-postback-listen",
		"",
		"TLS address for a second postback receiver, whose certificate a CA of its own issued "+
			"(sc-143993); empty disables; needs -private-postback-ca-out",
	)
	privatePostbackCAOut := flag.String(
		"private-postback-ca-out",
		"",
		"path to write that CA's certificate PEM to, for the agent's postback_ca_pem; "+
			"no host trust store is to hold it",
	)
	engineTimeout := flag.Duration(
		"engine-timeout",
		165*time.Second,
		"how long the trigger waits for the device's postback before answering like the real engine's ceiling (408)",
	)
	logPath := flag.String(
		"log",
		"",
		"path to write this broker's log to (defaults to stderr)",
	)
	wsListen := flag.String(
		"ws-listen",
		"",
		"TLS address for MQTT over WebSocket at "+webSocketPath+"; empty disables (sc-129691)",
	)
	proxyListen := flag.String(
		"proxy-listen",
		"",
		"address for the HTTP proxy, which tunnels any :443 to -ws-listen; empty disables; needs -ws-listen",
	)
	genericAuth := flag.String(
		"generic-auth",
		"",
		"user:password a generic MQTT broker requires in CONNECT (sc-139471); empty plays IoT Hub",
	)
	genericTopic := flag.String(
		"generic-topic",
		"agents/{device_id}/commands",
		"the command topic in generic mode; {device_id} is the client id",
	)
	genericDesiredTopic := flag.String(
		"generic-desired-topic",
		"agents/{device_id}/desired",
		"the topic generic mode keeps a device's desired properties on, as one retained document",
	)
	postbackPath := flag.String(
		"postback-path",
		"/results/",
		"a second path prefix the engine takes postbacks on, beside Rewst's "+
			"/webhooks/custom/action/, for a postback_url template (sc-139472); empty disables",
	)
	proxyAuth := flag.String(
		"proxy-auth",
		"agent:s3cret-proxy",
		"user:pass the proxy requires as Basic Proxy-Authorization; empty requires none",
	)
	flag.Parse()

	// Redirected here rather than by the launching shell because on Windows the
	// broker has to be started detached from the step that launches it (a child
	// tied to that step's console is reaped when the step ends), and a detached
	// launch has nowhere to attach a redirect. Set up before anything else so a
	// startup failure - a port already in use, say - lands in the file the
	// harness reports rather than on a stderr nobody is reading.
	if *logPath != "" {
		logFile, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to open log file %s: %v\n", *logPath, err)
			os.Exit(1)
		}
		defer func() { _ = logFile.Close() }()
		log.SetOutput(logFile)
	}

	if *host == "" || *caOut == "" {
		log.Fatal("both -host and -ca-out are required")
	}

	if *proxyListen != "" && *wsListen == "" {
		log.Fatal(
			"-proxy-listen needs -ws-listen: the proxy tunnels :443 to the WebSocket endpoint",
		)
	}

	if (*privatePostbackListen == "") != (*privatePostbackCAOut == "") {
		log.Fatal("-private-postback-listen and -private-postback-ca-out go together")
	}

	tlsConfig, caPEM, err := newTLSConfig(*host, brokerCAName)
	if err != nil {
		log.Fatalf("failed to mint certificate chain: %v", err)
	}
	// The optional listeners are bound before the CA is written, so a port
	// that is taken fails the start step - which waits for the CA - with the
	// reason in the log, instead of an exit after the step has passed.
	var wsLn, proxyLn, privateLn net.Listener
	if *wsListen != "" {
		if wsLn, err = net.Listen("tcp", *wsListen); err != nil {
			log.Fatalf("failed to listen for WebSocket on %s: %v", *wsListen, err)
		}
	}
	if *proxyListen != "" {
		if proxyLn, err = net.Listen("tcp", *proxyListen); err != nil {
			log.Fatalf("failed to listen for the proxy on %s: %v", *proxyListen, err)
		}
	}
	if *privatePostbackListen != "" {
		privateTLS, privateCAPEM, err := newTLSConfig(*host, privateCAName)
		if err != nil {
			log.Fatalf("failed to mint the private certificate chain: %v", err)
		}
		if privateLn, err = tls.Listen("tcp", *privatePostbackListen, privateTLS); err != nil {
			log.Fatalf("failed to listen for private postbacks on %s: %v",
				*privatePostbackListen, err)
		}
		if err := os.WriteFile(*privatePostbackCAOut, privateCAPEM, 0o644); err != nil {
			log.Fatalf("failed to write the private CA certificate: %v", err)
		}
	}
	if err := os.WriteFile(*caOut, caPEM, 0o644); err != nil {
		log.Fatalf("failed to write CA certificate: %v", err)
	}

	listener, err := tls.Listen("tcp", *listen, tlsConfig)
	if err != nil {
		log.Fatalf("failed to listen on %s: %v", *listen, err)
	}
	defer func() { _ = listener.Close() }()

	log.Printf("stub broker listening on %s for %s (mode file %q)", *listen, *host, *modeFile)

	postbackBase := ""
	if *postbackListen != "" {
		postbackBase = "https://" + hostPort(*host, *postbackListen)
	}
	h := newHub(postbackBase, *engineTimeout)
	h.extraPostbackPath = *postbackPath
	if *genericAuth != "" {
		user, password, ok := strings.Cut(*genericAuth, ":")
		if !ok || password == "" {
			log.Fatal("-generic-auth must be user:password")
		}
		h.genericUser, h.genericPassword, h.genericTopic = user, password, *genericTopic
		h.genericDesiredTopic = *genericDesiredTopic
		log.Printf("generic MQTT broker mode: user %q, command topic %q", user, *genericTopic)
	}
	broker = h
	if *engineListen != "" {
		go func() {
			log.Printf("stub engine (trigger + control) listening on http://%s", *engineListen)
			if err := http.ListenAndServe(*engineListen, h.engineMux()); err != nil {
				log.Fatalf("engine listener failed: %v", err)
			}
		}()
	}
	if *postbackListen != "" {
		go func() {
			srv := &http.Server{
				Addr:      *postbackListen,
				Handler:   h.postbackMux(),
				TLSConfig: tlsConfig.Clone(),
			}
			log.Printf("stub engine postback receiver listening on %s", postbackBase)
			if err := srv.ListenAndServeTLS("", ""); err != nil {
				log.Fatalf("postback listener failed: %v", err)
			}
		}()
	}

	if privateLn != nil {
		go func() {
			log.Printf("stub engine postback receiver behind a private CA listening on https://%s",
				hostPort(*host, *privatePostbackListen))
			srv := &http.Server{
				Handler:           h.postbackMux(),
				ReadHeaderTimeout: 10 * time.Second,
			}
			if err := srv.Serve(privateLn); err != nil {
				log.Fatalf("private postback listener failed: %v", err)
			}
		}()
	}

	if wsLn != nil {
		go serveWebSocket(wsLn, tlsConfig, *modeFile)
	}
	if proxyLn != nil {
		wsTarget := hostPort(*host, *wsListen)
		go func() {
			log.Printf("stub proxy listening on %s (auth %t, :443 -> %s)",
				*proxyListen, *proxyAuth != "", wsTarget)
			srv := &http.Server{
				Handler:           proxyHandler(*proxyAuth, wsTarget, proxies),
				ReadHeaderTimeout: 10 * time.Second,
			}
			if err := srv.Serve(proxyLn); err != nil {
				log.Fatalf("proxy listener failed: %v", err)
			}
		}()
	}

	for {
		conn, err := listener.Accept()
		if err != nil {
			log.Printf("accept failed: %v", err)
			continue
		}
		if refuseDirect.Load() {
			log.Printf("[%s] direct MQTT refused", conn.RemoteAddr())
			_ = conn.Close()
			continue
		}
		go serve(conn, *modeFile)
	}
}

// newTLSConfig mints a throwaway CA named caName and a leaf certificate for
// host, returning a server TLS config using the leaf and the CA certificate in
// PEM form. A real two-level chain is used rather than a single self-signed
// certificate because the platform verifiers differ in how willingly they
// accept a certificate that is simultaneously its own root and the TLS leaf.
func newTLSConfig(host, caName string) (*tls.Config, []byte, error) {
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: caName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(certValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(
		rand.Reader,
		caTemplate,
		caTemplate,
		&caKey.PublicKey,
		caKey,
	)
	if err != nil {
		return nil, nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, nil, err
	}

	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(certValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		// The loopback addresses are always present so the agent can be pointed
		// straight at 127.0.0.1, with no hosts-file entry and therefore no name
		// resolution involved at all. The verifiers on all three platforms match
		// against the SAN, not the common name, so an IP host has to land in
		// IPAddresses; putting an IP literal in DNSNames would simply never match.
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsLoopback() {
			leafTemplate.IPAddresses = append(leafTemplate.IPAddresses, ip)
		}
	} else {
		leafTemplate.DNSNames = []string{host}
	}
	leafDER, err := x509.CreateCertificate(
		rand.Reader,
		leafTemplate,
		caCert,
		&leafKey.PublicKey,
		caKey,
	)
	if err != nil {
		return nil, nil, err
	}

	cert := tls.Certificate{
		Certificate: [][]byte{leafDER, caDER},
		PrivateKey:  leafKey,
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, caPEM, nil
}

// acknowledgesSubscriptions reports whether the broker should currently answer a
// SUBSCRIBE. It is re-read per packet so the harness can flip the behavior on a
// live connection.
func acknowledgesSubscriptions(modeFile string) bool {
	if modeFile == "" {
		return false
	}
	content, err := os.ReadFile(modeFile)
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(content)) == modeAck
}

// broker is the hub the connection handlers report to; set once in main.
var broker *hub

func serve(conn net.Conn, modeFile string) {
	defer func() { _ = conn.Close() }()

	remote := conn.RemoteAddr().String()
	log.Printf("[%s] connection accepted", remote)
	client := &clientConn{conn: conn}
	defer func() {
		if client.clientID != "" && broker != nil {
			// Before the connection is forgotten, so a snapshot that no
			// longer counts it implies its will was published.
			if client.will != nil {
				broker.publishWill(client.clientID, client.will)
			}
			broker.disconnected(client.clientID, client)
		}
	}()

	for {
		packetType, flags, payload, err := readPacket(conn)
		if err != nil {
			if err != io.EOF {
				log.Printf("[%s] read failed: %v", remote, err)
			}
			log.Printf("[%s] connection closed", remote)
			return
		}

		switch packetType {
		case pktConnect:
			if id, err := connectClientID(payload); err == nil {
				client.clientID = id
			} else {
				log.Printf("[%s] CONNECT without a parseable client id: %v", remote, err)
			}
			options, err := parseConnectOptions(payload)
			if broker != nil && broker.generic() {
				user := options.user
				if err != nil || !broker.authorized(client.clientID, user, options.password) {
					// Return code 4: bad user name or password. The password
					// itself is never logged.
					log.Printf(
						"[%s] CONNECT (client %q, user %q) refused: bad user name or password",
						remote, client.clientID, user,
					)
					_ = client.write(pktConnack, 0, []byte{0x00, 0x04})
					return
				}
			}
			if broker != nil && client.clientID != "" &&
				!broker.connected(client.clientID, client) {
				// Offline through the control surface: close without a CONNACK, the
				// way a severed network path looks to the agent.
				log.Printf(
					"[%s] CONNECT (client %q) refused: device offline",
					remote,
					client.clientID,
				)
				return
			}
			// The will is kept only for an accepted connection (sc-143992).
			client.will = options.will
			log.Printf("[%s] CONNECT (client %q) -> CONNACK", remote, client.clientID)
			// Variable header: session-present flag 0, return code 0 (accepted).
			if err := client.write(pktConnack, 0, []byte{0x00, 0x00}); err != nil {
				log.Printf("[%s] failed to send CONNACK: %v", remote, err)
				return
			}

		case pktPingreq:
			// Answered unconditionally, including while withholding SUBACK: a
			// healthy keepalive is what makes the reproduction faithful. Without
			// it the client would tear the connection down on ping timeout and
			// exercise the ordinary connection-lost path instead.
			log.Printf("[%s] PINGREQ -> PINGRESP", remote)
			if err := client.write(pktPingresp, 0, nil); err != nil {
				log.Printf("[%s] failed to send PINGRESP: %v", remote, err)
				return
			}

		case pktSubscribe:
			if len(payload) < 2 {
				log.Printf("[%s] malformed SUBSCRIBE", remote)
				return
			}
			packetID := payload[:2]
			if !acknowledgesSubscriptions(modeFile) {
				log.Printf("[%s] SUBSCRIBE -> withholding SUBACK", remote)
				break
			}
			filters, err := subscribeFilters(payload[2:])
			if err != nil {
				log.Printf("[%s] malformed SUBSCRIBE: %v", remote, err)
				return
			}
			log.Printf("[%s] SUBSCRIBE %v -> SUBACK", remote, filters)
			// One granted-QoS byte per requested topic filter: QoS 1 for the
			// cloud-to-device topic regardless of what was asked (a broker may
			// grant lower, never higher), QoS 0 for the twin topics, as IoT Hub
			// grants them.
			suback := []byte{packetID[0], packetID[1]}
			c2d, twinDesired, desired := false, false, false
			for _, f := range filters {
				switch {
				case broker != nil && broker.isCommandFilter(client.clientID, f) &&
					broker.refusesCommands(client.clientID):
					log.Printf("[%s] refusing %s with 0x80", remote, f)
					suback = append(suback, 0x80)
				case broker != nil && broker.isCommandFilter(client.clientID, f):
					suback = append(suback, 0x01)
					c2d = true
				case broker != nil && broker.isDesiredFilter(client.clientID, f):
					suback = append(suback, 0x01)
					desired = true
				case f == twinDesiredFilter:
					suback = append(suback, 0x00)
					twinDesired = true
				case f == twinResponseFilter:
					suback = append(suback, 0x00)
					client.twinResponses = true
				default:
					suback = append(suback, 0x00)
				}
			}
			if err := client.write(pktSuback, 0, suback); err != nil {
				log.Printf("[%s] failed to send SUBACK: %v", remote, err)
				return
			}
			// The device is now listening: deliver whatever it is owed.
			if client.clientID != "" && broker != nil {
				if twinDesired {
					broker.twinSubscribed(client.clientID, client)
				}
				if c2d {
					broker.subscribed(client.clientID, client)
				}
				if desired {
					broker.desiredSubscribed(client.clientID, client)
				}
			}

		case pktUnsubscribe:
			if len(payload) < 2 {
				log.Printf("[%s] malformed UNSUBSCRIBE", remote)
				return
			}
			packetID := payload[:2]
			if !acknowledgesSubscriptions(modeFile) {
				log.Printf("[%s] UNSUBSCRIBE -> withholding UNSUBACK", remote)
				break
			}
			log.Printf("[%s] UNSUBSCRIBE -> UNSUBACK", remote)
			if err := client.write(pktUnsuback, 0, packetID); err != nil {
				log.Printf("[%s] failed to send UNSUBACK: %v", remote, err)
				return
			}

		case pktPublish:
			// The agent's device-twin reported-properties publish is QoS 0 and
			// needs no response. A QoS 1 publish is acknowledged so the fixture
			// stays correct if that ever changes; its packet id follows the topic.
			qos := (flags >> 1) & 0x03
			if len(payload) < 2 {
				log.Printf("[%s] malformed PUBLISH", remote)
				return
			}
			topicLen := int(payload[0])<<8 | int(payload[1])
			if len(payload) < 2+topicLen {
				log.Printf("[%s] malformed PUBLISH", remote)
				return
			}
			topic := string(payload[2 : 2+topicLen])
			body := payload[2+topicLen:]
			if qos > 0 {
				if len(body) < 2 {
					log.Printf("[%s] malformed PUBLISH", remote)
					return
				}
				body = body[2:]
			}
			// A reported-properties PATCH is kept per device so the harness can
			// read what the agent reports about itself (sc-129687), and answered
			// with 204 on the response topic when the device listens there, as
			// IoT Hub does. A GET is answered with the whole twin (sc-129688).
			if client.clientID != "" && broker != nil {
				switch {
				case strings.HasPrefix(topic, "$iothub/twin/PATCH/properties/reported/"):
					version := broker.recordTwin(client.clientID, body)
					if client.twinResponses {
						respond := fmt.Sprintf(
							"$iothub/twin/res/204/?$rid=%s&$version=%d",
							requestID(topic), version,
						)
						if err := client.publish(respond, nil); err != nil {
							log.Printf("[%s] failed to answer the twin PATCH: %v", remote, err)
							return
						}
					}
				case strings.HasPrefix(topic, "$iothub/twin/GET/"):
					if client.twinResponses {
						if err := broker.twinGet(
							client.clientID,
							client,
							requestID(topic),
						); err != nil {
							log.Printf("[%s] failed to answer the twin GET: %v", remote, err)
							return
						}
					}
				case !strings.HasPrefix(topic, "$iothub/"):
					// Anything else a device publishes - the results of an
					// agent with mqtt_results_topic (sc-143991) - is kept for
					// the control surface before it is acknowledged.
					broker.recordPublish(client.clientID, topic, qos, flags&0x01 != 0, body)
				}
			}
			if qos != 1 {
				log.Printf("[%s] PUBLISH (qos %d) -> no response required", remote, qos)
				break
			}
			packetID := payload[2+topicLen : 2+topicLen+2]
			log.Printf("[%s] PUBLISH (qos 1) -> PUBACK", remote)
			if err := client.write(pktPuback, 0, packetID); err != nil {
				log.Printf("[%s] failed to send PUBACK: %v", remote, err)
				return
			}

		case pktPuback:
			// The device acknowledged a C2D message we published to it.
			if len(payload) < 2 {
				log.Printf("[%s] malformed PUBACK", remote)
				return
			}
			if client.clientID != "" && broker != nil {
				broker.puback(client.clientID, uint16(payload[0])<<8|uint16(payload[1]))
			}
		case pktDisconnect:
			log.Printf("[%s] DISCONNECT", remote)
			client.will = nil
			return

		default:
			log.Printf("[%s] ignoring packet type %d", remote, packetType)
		}
	}
}

// readPacket reads one MQTT control packet, returning its type, its fixed-header
// flags, and the remaining bytes (variable header plus payload).
func readPacket(conn net.Conn) (byte, byte, []byte, error) {
	var header [1]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return 0, 0, nil, err
	}

	remaining, err := readRemainingLength(conn)
	if err != nil {
		return 0, 0, nil, err
	}

	payload := make([]byte, remaining)
	if remaining > 0 {
		if _, err := io.ReadFull(conn, payload); err != nil {
			return 0, 0, nil, err
		}
	}

	return header[0] >> 4, header[0] & 0x0F, payload, nil
}

// readRemainingLength decodes MQTT's variable-length integer encoding: seven
// bits per byte, with the top bit signalling that another byte follows, up to
// four bytes.
func readRemainingLength(conn net.Conn) (int, error) {
	var (
		value      int
		multiplier = 1
	)
	for i := 0; i < 4; i++ {
		var b [1]byte
		if _, err := io.ReadFull(conn, b[:]); err != nil {
			return 0, err
		}
		value += int(b[0]&0x7F) * multiplier
		if b[0]&0x80 == 0 {
			return value, nil
		}
		multiplier *= 128
	}
	return 0, fmt.Errorf("malformed remaining length")
}

func writePacket(conn net.Conn, packetType, flags byte, payload []byte) error {
	packet := []byte{packetType<<4 | flags}
	packet = append(packet, encodeRemainingLength(len(payload))...)
	packet = append(packet, payload...)
	_, err := conn.Write(packet)
	return err
}

func encodeRemainingLength(length int) []byte {
	var encoded []byte
	for {
		b := byte(length % 128)
		length /= 128
		if length > 0 {
			b |= 0x80
		}
		encoded = append(encoded, b)
		if length == 0 {
			return encoded
		}
	}
}

// hostPort joins the advertised host with the port part of a listen address
// (":8443" or "127.0.0.1:8443"), so the postback URL points at the address the
// certificate was issued for.
func hostPort(host, listen string) string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	return net.JoinHostPort(host, port)
}

// The device-twin topic filters the agent subscribes to (sc-129688).
const (
	twinDesiredFilter  = "$iothub/twin/PATCH/properties/desired/#"
	twinResponseFilter = "$iothub/twin/res/#"
)

// subscribeFilters parses a SUBSCRIBE payload after the packet id: a sequence
// of length-prefixed topic filters, each followed by its requested QoS byte.
func subscribeFilters(b []byte) ([]string, error) {
	var filters []string
	for len(b) > 0 {
		if len(b) < 2 {
			return nil, fmt.Errorf("truncated topic filter length")
		}
		n := int(b[0])<<8 | int(b[1])
		if len(b) < 2+n+1 {
			return nil, fmt.Errorf("truncated topic filter")
		}
		filters = append(filters, string(b[2:2+n]))
		b = b[2+n+1:]
	}
	if len(filters) == 0 {
		return nil, fmt.Errorf("no topic filters")
	}
	return filters, nil
}

// requestID extracts the $rid query parameter from a twin topic, "" if none.
func requestID(topic string) string {
	_, query, ok := strings.Cut(topic, "?")
	if !ok {
		return ""
	}
	for _, kv := range strings.Split(query, "&") {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "$rid" {
			return v
		}
	}
	return ""
}
