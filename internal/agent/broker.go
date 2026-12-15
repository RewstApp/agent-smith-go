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
	if !d.GenericBroker() || d.MqttResultsTopic == "" {
		return ""
	}
	return strings.ReplaceAll(d.MqttResultsTopic, deviceIDPlaceholder, d.DeviceId)
}

// maxTopicBytes is the longest topic MQTT 3.1.1 can carry: its length is a
// two-byte prefix.
const maxTopicBytes = 65535

// ValidateResultsTopic checks mqtt_results_topic; empty is valid. It needs
// broker "mqtt", it cannot be set together with postback_url (both say where
// results go), and once {device_id} is substituted it must be a topic a
// client may publish to - not empty, valid UTF-8 without NUL, no + or #
// wildcard, at most 65535 bytes - that the command subscription does not
// match: the agent would receive each result it published as a command,
// answer it, and receive that answer in turn, without end. Config mode
// refuses an install that fails it; the service ignores a saved value that
// fails it, with one Error, and posts results over HTTPS.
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
	topic := d.ResultsTopic()
	switch {
	case topic == "":
		return errors.New("mqtt_results_topic is empty once {device_id} is substituted")
	case !utf8.ValidString(topic) || strings.ContainsRune(topic, 0):
		return fmt.Errorf("mqtt_results_topic %q is not a valid MQTT topic", topic)
	case strings.ContainsAny(topic, "+#"):
		return fmt.Errorf(
			"mqtt_results_topic %q holds a wildcard (+ or #); a result is published to one topic",
			topic,
		)
	case len(topic) > maxTopicBytes:
		return fmt.Errorf(
			"mqtt_results_topic is %d bytes; MQTT allows %d",
			len(topic),
			maxTopicBytes,
		)
	case TopicMatches(d.CommandTopic(), topic):
		return fmt.Errorf(
			"mqtt_results_topic %q is one the command subscription %q receives; the agent would read its own results as commands",
			topic,
			d.CommandTopic(),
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

// MqttTLSConfig is the TLS configuration a generic broker is dialled with:
// TLS 1.2 or later, the system's trust store plus mqtt_ca_pem, and the client
// certificate when one is set.
func (d Device) MqttTLSConfig() (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}

	if d.MqttCAPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(d.MqttCAPEM)) {
			return nil, errors.New("mqtt_ca_pem holds no PEM certificate")
		}
		cfg.RootCAs = pool
	}

	if d.MqttClientCertPEM != "" || d.MqttClientKeyPEM != "" {
		pair, err := tls.X509KeyPair([]byte(d.MqttClientCertPEM), []byte(d.MqttClientKeyPEM))
		if err != nil {
			return nil, fmt.Errorf("mqtt_client_cert_pem and mqtt_client_key_pem: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}

	return cfg, nil
}
