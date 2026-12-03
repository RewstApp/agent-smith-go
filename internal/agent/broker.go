package agent

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"strings"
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
