package agent

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// The command gateways the agent can connect to, selected by Device.Broker.
const (
	// BrokerAzureIotHub is Azure IoT Hub, also selected by an empty broker:
	// the device_id, shared_access_key and azure_iot_hub_host login, the
	// devices/{device_id}/messages/devicebound/# topic and the device twin.
	BrokerAzureIotHub = "azure_iot_hub"
	// BrokerMQTT is any MQTT 3.1.1 broker (sc-139471): mqtt_broker_url, a
	// username and password or a client certificate, an optional private CA
	// and mqtt_command_topic. It has no device twin and no SAS token.
	BrokerMQTT = "mqtt"

	// DefaultMqttCommandTopic is the topic a generic broker delivers commands
	// on when mqtt_command_topic is unset; {device_id} is the device's id.
	DefaultMqttCommandTopic = "agents/{device_id}/commands"

	// DefaultMqttReportedTopic and DefaultMqttStatusTopic are the topics an
	// install gives a generic broker's agent for its state and its presence
	// when the configuration names none (sc-143992).
	DefaultMqttReportedTopic = "agents/{device_id}/reported"
	DefaultMqttStatusTopic   = "agents/{device_id}/status"
	// DefaultMqttDesiredTopic is the topic such an install gives it for its
	// runtime settings (sc-143995).
	DefaultMqttDesiredTopic = "agents/{device_id}/desired"

	deviceIDPlaceholder = "{device_id}"
)

// GenericBroker reports whether the device connects to a generic MQTT broker
// rather than IoT Hub.
func (d Device) GenericBroker() bool {
	return d.Broker == BrokerMQTT
}

// CommandTopic is the topic the agent subscribes to for commands: IoT Hub's
// cloud-to-device topic, or the generic broker's mqtt_command_topic (default
// DefaultMqttCommandTopic) with {device_id} substituted.
func (d Device) CommandTopic() string {
	if !d.GenericBroker() {
		return fmt.Sprintf("devices/%s/messages/devicebound/#", d.DeviceId)
	}
	topic := d.MqttCommandTopic
	if topic == "" {
		topic = DefaultMqttCommandTopic
	}
	return strings.ReplaceAll(topic, deviceIDPlaceholder, d.DeviceId)
}

// ResultsTopic is the topic command results are published to instead of
// being POSTed (sc-143991): mqtt_results_topic with {device_id} substituted.
// It is empty when results go over HTTPS: no results topic is set, or the
// device connects to IoT Hub, which has no topic to publish them to (install
// refuses that combination; see ValidateResultsTopic).
func (d Device) ResultsTopic() string {
	return d.ownTopic(d.MqttResultsTopic)
}

// ReportedTopic is the topic the agent keeps its state on, retained
// (sc-143992): mqtt_reported_topic with {device_id} substituted, empty when
// the state is not published there - the field is empty, or the device
// connects to IoT Hub, whose device twin carries it.
func (d Device) ReportedTopic() string {
	return d.ownTopic(d.MqttReportedTopic)
}

// StatusTopic is the topic the agent keeps its presence on, retained
// (sc-143992): mqtt_status_topic with {device_id} substituted, empty when it
// is off or the device connects to IoT Hub.
func (d Device) StatusTopic() string {
	return d.ownTopic(d.MqttStatusTopic)
}

// DesiredTopic is the topic the agent reads its runtime settings from
// (sc-143995): mqtt_desired_topic with {device_id} substituted, empty when it
// is off or the device connects to IoT Hub, whose device twin carries them.
func (d Device) DesiredTopic() string {
	return d.ownTopic(d.MqttDesiredTopic)
}

// ownTopic is a generic broker's topic template with {device_id}
// substituted; empty for an empty template and on IoT Hub.
func (d Device) ownTopic(template string) string {
	if !d.GenericBroker() || template == "" {
		return ""
	}
	return strings.ReplaceAll(template, deviceIDPlaceholder, d.DeviceId)
}

// maxTopicBytes is the longest topic MQTT 3.1.1 can carry: its length is a
// two-byte prefix.
const maxTopicBytes = 65535

// ValidateResultsTopic checks mqtt_results_topic; empty is valid. It needs
// broker "mqtt", it cannot be set together with postback_url (both say where
// results go), and it must pass checkOwnTopic. Config mode refuses an
// install that fails it; the service ignores a saved value that fails it,
// with one Error, and posts results over HTTPS.
func (d Device) ValidateResultsTopic() error {
	if d.MqttResultsTopic == "" {
		return nil
	}
	if !d.GenericBroker() {
		return fmt.Errorf(
			"mqtt_results_topic needs broker %q: Azure IoT Hub has no topic to publish results to",
			BrokerMQTT,
		)
	}
	if d.PostbackURL != "" {
		return errors.New(
			"postback_url and mqtt_results_topic both say where results go: set one",
		)
	}
	return d.checkOwnTopic("mqtt_results_topic", d.ResultsTopic(), "a result", "results")
}

// ValidateReportedTopic checks mqtt_reported_topic (sc-143992); empty is
// valid and turns it off. It needs broker "mqtt", it must pass
// checkOwnTopic, and it must be a topic of its own: the retained state
// would otherwise be replaced by a result or the presence. Config mode
// refuses an install that fails it; the service ignores a saved value that
// fails it, with one Error, and publishes no state.
func (d Device) ValidateReportedTopic() error {
	return d.validateStateTopic(
		"mqtt_reported_topic", d.MqttReportedTopic, "the state", "state",
		[][2]string{
			{"mqtt_results_topic", d.ResultsTopic()},
			{"mqtt_status_topic", d.StatusTopic()},
		},
	)
}

// ValidateStatusTopic checks mqtt_status_topic (sc-143992) by the rules of
// ValidateReportedTopic.
func (d Device) ValidateStatusTopic() error {
	return d.validateStateTopic(
		"mqtt_status_topic", d.MqttStatusTopic, "the presence", "presence",
		[][2]string{
			{"mqtt_results_topic", d.ResultsTopic()},
			{"mqtt_reported_topic", d.ReportedTopic()},
		},
	)
}

// ValidateDesiredTopic checks mqtt_desired_topic (sc-143995) by the same
// rules: the agent would otherwise read another device's settings (a
// wildcard), its settings as a command, or what it publishes itself as its
// settings. Only this check compares it with the topics the agent publishes
// to, so a saved configuration that gives two of them one topic loses the
// settings, not the state.
func (d Device) ValidateDesiredTopic() error {
	return d.validateOwnTopic(
		"mqtt_desired_topic", d.MqttDesiredTopic, "the settings document", "settings",
		"the runtime settings",
		[][2]string{
			{"mqtt_results_topic", d.ResultsTopic()},
			{"mqtt_reported_topic", d.ReportedTopic()},
			{"mqtt_status_topic", d.StatusTopic()},
		},
	)
}

// validateStateTopic checks one of the two state topics; others are the
// settings it must not share a topic with, each with its topic.
func (d Device) validateStateTopic(
	key, template, one, own string,
	others [][2]string,
) error {
	return d.validateOwnTopic(key, template, one, own, "the agent's state", others)
}

// validateOwnTopic checks a topic that carries one thing and nothing else;
// twin names what the device twin carries in its place on IoT Hub.
func (d Device) validateOwnTopic(
	key, template, one, own, twin string,
	others [][2]string,
) error {
	if template == "" {
		return nil
	}
	if !d.GenericBroker() {
		return fmt.Errorf(
			"%s needs broker %q: with Azure IoT Hub the device twin carries %s",
			key, BrokerMQTT, twin,
		)
	}
	topic := d.ownTopic(template)
	if err := d.checkOwnTopic(key, topic, one, own); err != nil {
		return err
	}
	for _, other := range others {
		if topic == other[1] {
			return fmt.Errorf(
				"%s and %s are both %q: give each its own topic",
				key, other[0], topic,
			)
		}
	}
	return nil
}

// WithTopicDefaults is the configuration an install saves for a generic
// broker (sc-143992): mqtt_reported_topic, mqtt_status_topic and
// mqtt_desired_topic (sc-143995) filled in with their defaults where the
// configuration names none. A default that does not fit the topics the
// configuration does name - a command topic of agents/{device_id}/# would
// receive all three - is left out, and why is returned: a configuration that
// installed before the fields existed still installs. IoT Hub's configuration
// is returned as it is.
func (d Device) WithTopicDefaults() (Device, []error) {
	if !d.GenericBroker() {
		return d, nil
	}
	var left []error
	if d.MqttReportedTopic == "" {
		d.MqttReportedTopic = DefaultMqttReportedTopic
		if err := d.ValidateReportedTopic(); err != nil {
			d.MqttReportedTopic = ""
			left = append(left, err)
		}
	}
	if d.MqttStatusTopic == "" {
		d.MqttStatusTopic = DefaultMqttStatusTopic
		if err := d.ValidateStatusTopic(); err != nil {
			d.MqttStatusTopic = ""
			left = append(left, err)
		}
	}
	if d.MqttDesiredTopic == "" {
		d.MqttDesiredTopic = DefaultMqttDesiredTopic
		if err := d.ValidateDesiredTopic(); err != nil {
			d.MqttDesiredTopic = ""
			left = append(left, err)
		}
	}
	return d, left
}

// checkOwnTopic checks a topic the agent publishes to or reads its settings
// from, {device_id} already substituted: it must not be empty, must be valid
// UTF-8 without NUL, must hold no + or # wildcard, must fit MQTT's 65535
// bytes, and must not be one the command subscription matches - the agent
// would receive each message on it as a command, answer it, and, where it
// publishes there itself, receive that answer in turn, without end. key names the setting, one what a message is ("a result") and
// own what the messages are ("results").
func (d Device) checkOwnTopic(key, topic, one, own string) error {
	switch {
	case topic == "":
		return fmt.Errorf("%s is empty once {device_id} is substituted", key)
	case !utf8.ValidString(topic) || strings.ContainsRune(topic, 0):
		return fmt.Errorf("%s %q is not a valid MQTT topic", key, topic)
	case strings.ContainsAny(topic, "+#"):
		return fmt.Errorf(
			"%s %q holds a wildcard (+ or #); %s is published to one topic",
			key, topic, one,
		)
	case len(topic) > maxTopicBytes:
		return fmt.Errorf("%s is %d bytes; MQTT allows %d", key, len(topic), maxTopicBytes)
	case TopicMatches(d.CommandTopic(), topic):
		return fmt.Errorf(
			"%s %q is one the command subscription %q receives; the agent would read its own %s as commands",
			key,
			topic,
			d.CommandTopic(),
			own,
		)
	}
	return nil
}

// TopicMatches reports whether the MQTT topic filter matches topic, per MQTT
// 3.1.1 section 4.7: + matches one level, a trailing # matches the level it
// stands in and everything below it, including the parent ("a/#" matches
// "a"). The rule that a wildcard at the first level does not match a topic
// starting with $ is not applied, so a caller asking whether two topics can
// meet errs on the side of yes.
func TopicMatches(filter, topic string) bool {
	f := strings.Split(filter, "/")
	t := strings.Split(topic, "/")
	for i, level := range f {
		if level == "#" {
			return true
		}
		if i >= len(t) {
			return false
		}
		if level != "+" && level != t[i] {
			return false
		}
	}
	return len(f) == len(t)
}

// ValidateBroker checks the connection settings of the broker the device
// selects: IoT Hub's shared_access_key and azure_iot_hub_host, or a generic
// broker's URL, one credential and its TLS material. An unknown broker is
// refused. Config mode refuses an install that fails it; the service builds
// its connection from the same rules, so a config edited by hand into
// something invalid fails at start with the same message.
func (d Device) ValidateBroker() error {
	switch d.Broker {
	case "", BrokerAzureIotHub:
		if d.SharedAccessKey == "" {
			return errors.New("missing required field: shared_access_key")
		}
		if d.AzureIotHubHost == "" {
			return errors.New("missing required field: azure_iot_hub_host")
		}
		return nil
	case BrokerMQTT:
		return d.validateGenericBroker()
	default:
		return fmt.Errorf(
			"unknown broker %q: leave it empty or set %q for Azure IoT Hub, or %q for an MQTT broker",
			d.Broker,
			BrokerAzureIotHub,
			BrokerMQTT,
		)
	}
}

func (d Device) validateGenericBroker() error {
	if d.MqttBrokerURL == "" {
		return errors.New("missing required field: mqtt_broker_url")
	}
	if _, err := d.GenericBrokerURL(); err != nil {
		return err
	}

	password := d.MqttUsername != "" || d.MqttPassword != ""
	if password && (d.MqttUsername == "" || d.MqttPassword == "") {
		return errors.New("mqtt_username and mqtt_password go together: set both or neither")
	}
	cert := d.MqttClientCertPEM != "" || d.MqttClientKeyPEM != ""
	if cert && (d.MqttClientCertPEM == "" || d.MqttClientKeyPEM == "") {
		return errors.New(
			"mqtt_client_cert_pem and mqtt_client_key_pem go together: set both or neither",
		)
	}
	if !password && !cert {
		return errors.New(
			"missing credential: set mqtt_username and mqtt_password, or mqtt_client_cert_pem and mqtt_client_key_pem",
		)
	}
	if _, err := d.MqttTLSConfig(); err != nil {
		return err
	}
	if d.CommandTopic() == "" {
		return errors.New("mqtt_command_topic is empty once {device_id} is substituted")
	}
	return nil
}

// Schemes a generic broker URL may use. The encrypted ones are always
// allowed; the plain ones only with mqtt_allow_insecure, since the password
// and every command would cross the network in the clear.
var (
	secureMqttSchemes = map[string]string{
		"tls":   "8883",
		"ssl":   "8883",
		"mqtts": "8883",
		"wss":   "443",
	}
	insecureMqttSchemes = map[string]string{"tcp": "1883", "mqtt": "1883", "ws": "80"}
)

// GenericBrokerURL parses mqtt_broker_url, refusing a plain scheme unless
// mqtt_allow_insecure is set, and fills in the scheme's default port when the
// URL names none.
func (d Device) GenericBrokerURL() (*url.URL, error) {
	u, err := url.Parse(d.MqttBrokerURL)
	if err != nil {
		return nil, fmt.Errorf("mqtt_broker_url %q: %w", d.MqttBrokerURL, err)
	}
	port, secure := secureMqttSchemes[u.Scheme]
	if !secure {
		var plain bool
		if port, plain = insecureMqttSchemes[u.Scheme]; !plain {
			return nil, fmt.Errorf(
				"mqtt_broker_url %q: unsupported scheme %q (use tls:// or wss://)",
				d.MqttBrokerURL, u.Scheme,
			)
		}
		if !d.MqttAllowInsecure {
			return nil, fmt.Errorf(
				"mqtt_broker_url %q is not encrypted: use tls:// or wss://, or set mqtt_allow_insecure to send the credentials and commands in the clear",
				d.MqttBrokerURL,
			)
		}
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("mqtt_broker_url %q names no host", d.MqttBrokerURL)
	}
	if u.Port() == "" {
		u.Host = u.Hostname() + ":" + port
		if strings.Contains(u.Hostname(), ":") {
			u.Host = "[" + u.Hostname() + "]:" + port
		}
	}
	return u, nil
}

// MisplacedPrivateKeys refuses a private key in mqtt_ca_pem or
// mqtt_client_cert_pem, naming each field that holds one (sc-151164). The
// TLS configuration would not notice: AppendCertsFromPEM and X509KeyPair skip
// any block that is not a certificate, so a CA bundle with the CA's key in it,
// or a combined certificate-and-key file, connects. But neither field is a
// credential, so a key in one would be logged by the install, kept in
// config.json beside the settings and shown in the support bundle. Config
// mode refuses it at install, whatever the broker. The service does not: a
// saved one keeps connecting - refusing it would take a working agent offline
// - and this error is logged once at start. postback_ca_pem has its own
// check, NormalizePostbackCA.
func (d Device) MisplacedPrivateKeys() error {
	var errs []error
	if HoldsPrivateKey(d.MqttCAPEM) {
		errs = append(errs, errors.New(
			mqttCAPEMKey+" holds a private key: give only the CA's certificate",
		))
	}
	if HoldsPrivateKey(d.MqttClientCertPEM) {
		errs = append(errs, errors.New(
			mqttClientCertPEMKey+" holds a private key: give only the certificate here, "+
				"and the key in mqtt_client_key_pem",
		))
	}
	return errors.Join(errs...)
}

// MqttTLSConfig is the TLS configuration a generic broker is dialled with:
// TLS 1.2 or later, the system's trust store plus mqtt_ca_pem, and the client
// certificate when one is set.
func (d Device) MqttTLSConfig() (*tls.Config, error) {
	cfg, _, err := d.mqttTLS()
	return cfg, err
}

// BrokerCertificates lists the certificates a generic broker's TLS
// configuration is built from, for the expiry check (sc-143994): the client
// certificate's leaf, the intermediates mqtt_client_cert_pem carries after it
// (they are sent with it on every handshake), then every certificate in
// mqtt_ca_pem - from the parse MqttTLSConfig builds the connection from. Empty
// on IoT Hub, whose SAS login holds no certificate; MqttTLSConfig's error for
// material it refuses.
func (d Device) BrokerCertificates() ([]Certificate, error) {
	if !d.GenericBroker() {
		return nil, nil
	}
	_, certs, err := d.mqttTLS()
	return certs, err
}

// mqttTLS is MqttTLSConfig and the certificates it holds, client first.
func (d Device) mqttTLS() (*tls.Config, []Certificate, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	var cas []Certificate

	if d.MqttCAPEM != "" {
		parsed := pemCertificates(d.MqttCAPEM)
		if len(parsed) == 0 {
			return nil, nil, errors.New(mqttCAPEMKey + " holds no PEM certificate")
		}
		cfg.RootCAs = systemPoolWith(parsed)
		for _, ca := range parsed {
			cas = append(cas, certificateOf(CertificateRoleBrokerCA, ca))
		}
	}

	var client []Certificate
	if d.MqttClientCertPEM != "" || d.MqttClientKeyPEM != "" {
		pair, err := tls.X509KeyPair([]byte(d.MqttClientCertPEM), []byte(d.MqttClientKeyPEM))
		if err != nil {
			return nil, nil, fmt.Errorf("mqtt_client_cert_pem and mqtt_client_key_pem: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
		client = clientCertificates(pair)
	}

	return cfg, append(client, cas...), nil
}

// clientCertificates is the leaf of a client certificate pair and the
// intermediates after it. X509KeyPair has parsed the leaf already, to match
// it with the key; an intermediate that does not parse is left out here, as
// the broker would refuse it at the handshake whatever its dates.
func clientCertificates(pair tls.Certificate) []Certificate {
	var certs []Certificate
	leaf := pair.Leaf
	if leaf == nil && len(pair.Certificate) > 0 {
		leaf, _ = x509.ParseCertificate(pair.Certificate[0])
	}
	if leaf != nil {
		certs = append(certs, certificateOf(CertificateRoleClient, leaf))
	}
	for i := 1; i < len(pair.Certificate); i++ {
		cert, err := x509.ParseCertificate(pair.Certificate[i])
		if err != nil {
			continue
		}
		certs = append(certs, certificateOf(CertificateRoleClientIntermediate, cert))
	}
	return certs
}
