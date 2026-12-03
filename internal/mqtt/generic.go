package mqtt

import (
	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// newGenericClientOptions builds the options for a generic MQTT 3.1.1 broker
// (sc-139471): the one broker mqtt_broker_url names, dialled by the same
// openConnection as IoT Hub (so a wss:// broker goes through the outbound
// proxy the way IoT Hub's WebSocket does), the device id as the client id,
// the username and password and/or the client certificate, and the system
// trust store plus mqtt_ca_pem.
func newGenericClientOptions(
	device agent.Device,
	proxy utils.ProxyFunc,
) (*mqtt.ClientOptions, error) {
	if err := device.ValidateBroker(); err != nil {
		return nil, err
	}
	broker, err := device.GenericBrokerURL()
	if err != nil {
		return nil, err
	}
	tlsConfig, err := device.MqttTLSConfig()
	if err != nil {
		return nil, err
	}
	if proxy == nil {
		if proxy, err = utils.ResolveProxy(""); err != nil {
			return nil, err
		}
	}

	opts := mqtt.NewClientOptions()
	opts.AddBroker(broker.String())
	opts.SetCustomOpenConnectionFn(openConnection(proxy))
	opts.SetClientID(device.DeviceId)
	if device.MqttUsername != "" {
		opts.SetUsername(device.MqttUsername)
		opts.SetPassword(device.MqttPassword)
	}
	opts.SetTLSConfig(tlsConfig)

	return opts, nil
}
