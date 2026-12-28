package mqtt

import (
	"bufio"
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/gorilla/websocket"
)

const probeProxyPass = "s3cret-probe"

// probeBroker is a generic broker on wss:// that upgrades with the given
// status (101 completes the upgrade) and counts the WebSocket upgrade
// requests it receives while set to 101 and the bytes sent after an
// upgrade, which the probe must never send. A request is counted before
// Upgrade writes the 101
// (sc-153307): the probe returns as soon as it reads it, and a count made
// after Upgrade returned could still be missing when the test looked.
type probeBroker struct {
	srv      *httptest.Server
	status   atomic.Int32
	upgrades atomic.Int32
	sent     atomic.Int32
}

func newProbeBroker(t *testing.T) *probeBroker {
	t.Helper()
	b := &probeBroker{}
	b.status.Store(http.StatusSwitchingProtocols)
	upgrader := websocket.Upgrader{Subprotocols: []string{"mqtt"}}
	b.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status := int(b.status.Load()); status != http.StatusSwitchingProtocols {
			w.WriteHeader(status)
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			b.upgrades.Add(1)
		}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			_, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			b.sent.Add(int32(len(msg)))
		}
	}))
	t.Cleanup(b.srv.Close)
	return b
}

// device is a generic broker's configuration for b, trusting its certificate.
func (b *probeBroker) device() agent.Device {
	return agent.Device{
		DeviceId:      "probe-01",
		Broker:        agent.BrokerMQTT,
		MqttBrokerURL: "wss://" + b.srv.Listener.Addr().String() + "/mqtt",
		MqttUsername:  "agent",
		MqttPassword:  "broker-pass",
		MqttCAPEM: string(pem.EncodeToMemory(&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: b.srv.Certificate().Raw,
		})),
	}
}

// probeProxy is an HTTP CONNECT proxy answering with status; anything but a
// 200 ends the tunnel. A tunnel is counted before the 200 is written, for
// the same reason as probeBroker's upgrades.
type probeProxy struct {
	ln      net.Listener
	status  atomic.Value
	tunnels atomic.Int32
}

func newProbeProxy(t *testing.T) *probeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &probeProxy{ln: ln}
	p.status.Store("HTTP/1.1 200 Connection Established")
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				line := p.status.Load().(string)
				established := strings.HasSuffix(line, "Established")
				if established {
					p.tunnels.Add(1)
				}
				_, _ = io.WriteString(c, line+"\r\n\r\n")
				if !established {
					return
				}
				up, err := net.Dial("tcp", req.Host)
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				go func() { _, _ = io.Copy(up, c) }()
				_, _ = io.Copy(c, up)
			}(c)
		}
	}()
	return p
}

func (p *probeProxy) url() string {
	return "http://agent:" + probeProxyPass + "@" + p.ln.Addr().String()
}

func resolve(t *testing.T, raw string) utils.ProxyFunc {
	t.Helper()
	proxy, err := utils.ResolveProxy(raw)
	if err != nil {
		t.Fatal(err)
	}
	return proxy
}

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
	} {
		t.Setenv(name, "")
	}
}

// The check before a proxy_url is applied (sc-151162) opens the connection
// the agent's next cycle would open, through the proxy, and stops before
// MQTT: a proxy that tunnels passes, one that refuses the credentials or is
// not listening fails naming why, without the password, and a broker that
// answers the upgrade with an HTTP status still counts as reached.
func TestProbeBrokers_OpensTheNextConnectionThroughTheProxy(t *testing.T) {
	clearProxyEnv(t)
	broker := newProbeBroker(t)
	proxy := newProbeProxy(t)
	device := broker.device()
	ctx := context.Background()

	if err := ProbeBrokers(ctx, device, resolve(t, proxy.url())); err != nil {
		t.Fatalf("a working proxy failed the check: %v", err)
	}
	if proxy.tunnels.Load() != 1 || broker.upgrades.Load() != 1 {
		t.Errorf("tunnels %d, upgrades %d: the check did not go through the proxy",
			proxy.tunnels.Load(), broker.upgrades.Load())
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) && broker.sent.Load() == 0 {
		// sleep-ok: poll inside a bounded wait for bytes that must not come
		time.Sleep(10 * time.Millisecond)
	}
	if broker.sent.Load() != 0 {
		t.Errorf("the check sent %d bytes of MQTT after the upgrade", broker.sent.Load())
	}

	proxy.status.Store("HTTP/1.1 407 Proxy Authentication Required")
	err := ProbeBrokers(ctx, device, resolve(t, proxy.url()))
	if err == nil || !strings.Contains(err.Error(), "407") {
		t.Errorf("a proxy refusing the credentials gave %v", err)
	}
	if err != nil && strings.Contains(err.Error(), probeProxyPass) {
		t.Errorf("the error carries the proxy password: %v", err)
	}

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://agent:" + probeProxyPass + "@" + closed.Addr().String()
	_ = closed.Close()
	err = ProbeBrokers(ctx, device, resolve(t, dead))
	if err == nil || !strings.Contains(err.Error(), "failed to reach the proxy") ||
		!strings.Contains(err.Error(), "MQTT over WebSocket") {
		t.Errorf("a proxy that is not listening gave %v", err)
	}
	if err != nil && strings.Contains(err.Error(), probeProxyPass) {
		t.Errorf("the error carries the proxy password: %v", err)
	}

	proxy.status.Store("HTTP/1.1 200 Connection Established")
	broker.status.Store(http.StatusUnauthorized)
	if err := ProbeBrokers(ctx, device, resolve(t, proxy.url())); err != nil {
		t.Errorf("a broker that answered the upgrade through the proxy failed the check: %v", err)
	}
}

// A cancelled check stops at the first broker rather than trying the next.
func TestProbeBrokers_StopsWhenCancelled(t *testing.T) {
	clearProxyEnv(t)
	hub := agent.Device{DeviceId: "d", AzureIotHubHost: "127.0.0.1", SharedAccessKey: "c2VjcmV0"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ProbeBrokers(ctx, hub, noProxy)
	if err == nil || strings.Count(err.Error(), "MQTT over") != 1 {
		t.Errorf("a cancelled check gave %v, want one broker's error", err)
	}
}

// The routes say which brokers the next connection tries and through which
// proxy: IoT Hub's WebSocket goes first through a proxy and its 8883 is
// always direct, a hub NO_PROXY exempts is direct, and a generic broker on
// tls:// never goes through one.
func TestBrokerRoutes(t *testing.T) {
	clearProxyEnv(t)
	hub := agent.Device{DeviceId: "d", AzureIotHubHost: "hub.example.net"}
	direct, err := BrokerRoutes(hub, resolve(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	want := []BrokerRoute{
		{Broker: "tls://hub.example.net:8883"},
		{Broker: "wss://hub.example.net:443/$iothub/websocket"},
	}
	if !slices.Equal(direct, want) {
		t.Errorf("direct: %+v", direct)
	}

	proxied, err := BrokerRoutes(hub, resolve(t, "http://agent:pw@proxy.corp:3128"))
	if err != nil {
		t.Fatal(err)
	}
	want = []BrokerRoute{
		{
			Broker: "wss://hub.example.net:443/$iothub/websocket",
			Proxy:  "http://agent:pw@proxy.corp:3128",
		},
		{Broker: "tls://hub.example.net:8883"},
	}
	if !slices.Equal(proxied, want) {
		t.Errorf("proxied: %+v", proxied)
	}

	t.Setenv("NO_PROXY", "hub.example.net")
	exempt, err := BrokerRoutes(hub, resolve(t, "http://proxy.corp:3128"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(exempt, direct) {
		t.Errorf("a hub NO_PROXY exempts: %+v", exempt)
	}
	t.Setenv("NO_PROXY", "")

	generic := agent.Device{
		DeviceId: "d", Broker: agent.BrokerMQTT, MqttBrokerURL: "tls://broker.example",
	}
	plain, err := BrokerRoutes(generic, resolve(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	viaProxy, err := BrokerRoutes(generic, resolve(t, "http://proxy.corp:3128"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plain, viaProxy) || len(plain) != 1 || plain[0].Proxy != "" {
		t.Errorf("a tls:// broker: %+v, %+v", plain, viaProxy)
	}
}
