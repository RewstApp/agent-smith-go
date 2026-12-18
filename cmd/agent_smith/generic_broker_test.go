package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	inmqtt "github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

// recordingMQTTClient records every topic the cycle subscribes and publishes
// to.
type recordingMQTTClient struct {
	mockMQTTClient
	mu         sync.Mutex
	subscribed []string
	published  []string
}

func (c *recordingMQTTClient) Subscribe(
	topic string,
	_ byte,
	_ pahomqtt.MessageHandler,
) pahomqtt.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subscribed = append(c.subscribed, topic)
	return &mockMQTTToken{}
}

func (c *recordingMQTTClient) SubscribeMultiple(
	filters map[string]byte,
	_ pahomqtt.MessageHandler,
) pahomqtt.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	for topic := range filters {
		c.subscribed = append(c.subscribed, topic)
	}
	return &mockMQTTToken{}
}

func (c *recordingMQTTClient) Publish(topic string, _ byte, _ bool, _ interface{}) pahomqtt.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.published = append(c.published, topic)
	return &mockMQTTToken{}
}

func (c *recordingMQTTClient) topics() ([]string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.subscribed...), append([]string(nil), c.published...)
}

// A cycle on a generic MQTT broker (sc-139471) subscribes to its command
// topic and nothing else, publishes nothing to a device twin, names what it
// skips once, and still keeps health.json for --diagnostic.
func TestExecute_AGenericBrokerSkipsTheTwin(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.json")
	logPath := filepath.Join(tmpDir, "test.log")
	device := agent.Device{
		DeviceId:             "test-device",
		RewstEngineHost:      "engine.example",
		Broker:               agent.BrokerMQTT,
		MqttBrokerURL:        "tls://broker.example:8883",
		MqttUsername:         "agent",
		MqttPassword:         "generic-broker-password",
		MqttCommandTopic:     "fleet/{device_id}/commands",
		LoggingLevel:         "info",
		DisableAutoUpdates:   true,
		DisableAgentPostback: true,
	}
	configBytes, _ := json.Marshal(device)
	if err := os.WriteFile(configPath, configBytes, utils.DefaultFileMod); err != nil {
		t.Fatal(err)
	}

	client := &recordingMQTTClient{}
	var opts *pahomqtt.ClientOptions
	origNewClient := inmqtt.NewClient
	inmqtt.NewClient = func(o *pahomqtt.ClientOptions) pahomqtt.Client {
		opts = o
		return client
	}
	defer func() { inmqtt.NewClient = origNewClient }()

	svc := &serviceContext{
		ConfigFile:    configPath,
		LogFile:       logPath,
		OrgId:         "test-org",
		Executor:      &mockExecutor{},
		updatesDir:    filepath.Join(tmpDir, "updates"),
		healthFileDir: tmpDir,
	}
	stop := make(chan struct{})
	running := make(chan struct{}, 1)
	done := make(chan service.ServiceExitCode, 1)
	go func() { done <- svc.Execute(stop, running) }()

	healthPath := filepath.Join(tmpDir, healthFileName)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(healthPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval inside a bounded wait
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Execute did not exit within timeout")
	}

	logBytes, _ := os.ReadFile(logPath)
	log := string(logBytes)
	if _, err := os.Stat(healthPath); err != nil {
		t.Fatalf("health.json was not written: %v\n%s", err, log)
	}
	subscribed, published := client.topics()
	if len(subscribed) != 1 || subscribed[0] != "fleet/test-device/commands" {
		t.Errorf("subscribed to %v, want only fleet/test-device/commands", subscribed)
	}
	for _, topic := range published {
		if strings.HasPrefix(topic, "$iothub/") {
			t.Errorf("published to the IoT Hub twin topic %s", topic)
		}
	}
	if opts == nil || opts.Username != "agent" || len(opts.Servers) != 1 ||
		opts.Servers[0].String() != "tls://broker.example:8883" {
		t.Errorf("client options %+v, want the generic broker's", opts)
	}
	if n := strings.Count(
		log,
		"Connected to a generic MQTT broker; IoT Hub features are skipped",
	); n != 1 {
		t.Errorf("the skipped features were named %d times, want once:\n%s", n, log)
	}
	if strings.Contains(log, "Device twin reported properties updated") {
		t.Errorf("the twin's reported properties were updated:\n%s", log)
	}
	if !strings.Contains(log, `topic=fleet/test-device/commands`) {
		t.Errorf("the subscribe line does not name the generic topic:\n%s", log)
	}
}

func TestSasRenewal_OnlyIoTHubRenews(t *testing.T) {
	hub := agent.Device{DeviceId: "d"}
	after, renews := sasRenewal(hub)
	lifetime := hub.SasTokenLifetime()
	if !renews || after != lifetime-utils.SasTokenRenewMargin(lifetime) {
		t.Errorf("IoT Hub: %s, %t; want a renewal a margin before %s", after, renews, lifetime)
	}
	if _, renews := sasRenewal(agent.Device{Broker: agent.BrokerMQTT}); renews {
		t.Error("a generic broker has no SAS token to renew")
	}
}

func TestValidateConfiguration_PerBroker(t *testing.T) {
	generic := agent.Device{
		DeviceId:        "d",
		RewstEngineHost: "engine.example",
		Broker:          agent.BrokerMQTT,
		MqttBrokerURL:   "tls://broker.example:8883",
		MqttUsername:    "agent",
		MqttPassword:    "secret",
	}
	if err := validateConfiguration(generic); err != nil {
		t.Errorf("a generic broker needs no IoT Hub fields: %v", err)
	}
	generic.MqttPassword = ""
	generic.MqttUsername = ""
	if err := validateConfiguration(generic); err == nil ||
		!strings.Contains(err.Error(), "missing credential") {
		t.Errorf("a generic broker without a credential: %v", err)
	}
	generic.Broker = "mosquito"
	if err := validateConfiguration(generic); err == nil ||
		!strings.Contains(err.Error(), `unknown broker "mosquito"`) {
		t.Errorf("an unknown broker: %v", err)
	}
	generic.DeviceId = ""
	if err := validateConfiguration(generic); err == nil ||
		err.Error() != "missing required field: device_id" {
		t.Errorf("the common fields are checked first: %v", err)
	}
}

func genericTarget() agentInfo {
	return agentInfo{OrgId: "org", Device: &agent.Device{
		DeviceId:      "d",
		Broker:        agent.BrokerMQTT,
		MqttBrokerURL: "tls://broker.example",
		MqttUsername:  "agent",
		MqttPassword:  "secret",
	}}
}

// --diagnostic dials the generic broker the agent uses, not IoT Hub's 8883
// and 443 probes, and names it.
func TestRunConnectivityTest_DialsTheGenericBroker(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	captureDiagnostic(t)
	dialer := &mockTLSDialer{}
	checks := recordChecks(func() {
		runConnectivityTestWith(genericTarget(), dialer, time.Now())
	})

	if len(dialer.calls) != 1 || dialer.calls[0] != "broker tls://broker.example:8883" {
		t.Fatalf("dialled %v, want only the generic broker", dialer.calls)
	}
	byName := map[string]checkResult{}
	for _, c := range checks {
		byName[c.Name] = c
	}
	if _, ok := byName[checkHubDirect8883]; ok {
		t.Error("the IoT Hub 8883 probe ran for a generic broker")
	}
	broker, transport := byName[checkHubBroker], byName[checkHubTransport]
	if !broker.OK || !broker.Advisory ||
		!strings.Contains(broker.Detail, "MQTT over TLS (8883) to broker.example:8883") {
		t.Errorf("hub.broker %+v", broker)
	}
	if !transport.OK || transport.Detail != "The agent connects with MQTT over TLS (8883)" {
		t.Errorf("hub.transport %+v", transport)
	}

	dialer = &mockTLSDialer{brokerErr: errors.New("x509: certificate signed by unknown authority")}
	checks = recordChecks(func() {
		runConnectivityTestWith(genericTarget(), dialer, time.Now())
	})
	failed := map[string]checkResult{}
	for _, c := range checks {
		failed[c.Name] = c
	}
	if failed[checkHubTransport].OK ||
		!strings.Contains(failed[checkHubBroker].Detail, "unknown authority") {
		t.Errorf("a refused certificate: %+v", failed)
	}
}

func TestRunConnectivityTest_AnInvalidGenericBrokerIsNamed(t *testing.T) {
	target := genericTarget()
	target.Device.MqttBrokerURL = "tcp://broker.example"
	captureDiagnostic(t)
	dialer := &mockTLSDialer{}
	checks := recordChecks(func() {
		runConnectivityTestWith(target, dialer, time.Now())
	})
	if len(dialer.calls) != 0 || len(checks) != 1 || checks[0].Name != checkHubConfigured ||
		!strings.Contains(checks[0].Detail, "is not encrypted") {
		t.Errorf("checks %+v, calls %v", checks, dialer.calls)
	}
}

// The bundle masks a generic broker's password, key and URL credentials, and
// scrubs them from every entry.
func TestRedactConfig_MasksTheGenericBrokersSecrets(t *testing.T) {
	raw, _ := json.Marshal(agent.Device{
		DeviceId:         "d",
		Broker:           agent.BrokerMQTT,
		MqttBrokerURL:    "tls://agent:url-password-123@broker.example:8883",
		MqttUsername:     "agent",
		MqttPassword:     "broker-password-123",
		MqttClientKeyPEM: "-----BEGIN EC PRIVATE KEY-----\nkey-material-123\n-----END EC PRIVATE KEY-----\n",
	})
	out, secrets, err := redactConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"broker-password-123", "key-material-123", "url-password-123"} {
		if strings.Contains(string(out), leaked) {
			t.Errorf("config.json in the bundle carries %q:\n%s", leaked, out)
		}
	}
	scrubbed := string(scrub([]byte("log: broker-password-123 url-password-123"), secrets))
	if strings.Contains(scrubbed, "password-123") {
		t.Errorf("the secrets were not scrubbed from other entries: %s", scrubbed)
	}
}
