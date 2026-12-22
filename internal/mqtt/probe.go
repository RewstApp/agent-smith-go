package mqtt

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/gorilla/websocket"
)

// BrokerRoute is one broker the agent's next connection would try, in order,
// and the proxy it would go through, empty for a direct connection.
type BrokerRoute struct {
	Broker string
	Proxy  string
}

// BrokerRoutes lists the brokers a connection for device through proxy
// would try, in paho's order, each with the proxy it would go through (nil
// is the environment's, as the client options read it). Two settings with
// the same routes reach the broker the same way: a proxy_url change that
// leaves them as they were cannot cut the agent off (sc-151162). It reads
// only the broker settings, as NewClientOptions does, never the
// credentials; the proxy is compared with its own, which are never logged
// from here.
func BrokerRoutes(device agent.Device, proxy utils.ProxyFunc) ([]BrokerRoute, error) {
	proxy, err := resolvedProxy(proxy)
	if err != nil {
		return nil, err
	}
	var brokers []*url.URL
	if device.Broker == agent.BrokerMQTT {
		broker, err := device.GenericBrokerURL()
		if err != nil {
			return nil, err
		}
		brokers = append(brokers, broker)
	} else {
		for _, raw := range Brokers(device.AzureIotHubHost, proxy) {
			broker, err := url.Parse(raw)
			if err != nil {
				return nil, err
			}
			brokers = append(brokers, broker)
		}
	}
	routes := make([]BrokerRoute, 0, len(brokers))
	for _, broker := range brokers {
		route := BrokerRoute{Broker: broker.String()}
		if via := BrokerProxy(proxy, broker); via != nil {
			route.Proxy = via.String()
		}
		routes = append(routes, route)
	}
	return routes, nil
}

// ProbeBrokers opens the connection the agent's next cycle would open for
// device through proxy (sc-151162): each broker in the order paho tries
// them, through dialBroker, under the same connect timeout, and closes it
// before any MQTT packet is sent, so it never touches the device's session
// or a connection already up. It returns nil as soon as one broker opens,
// as a connection would go on to use it, or why each one failed, on one
// line.
//
// A WebSocket upgrade the far end answers with an HTTP status other than
// 101 also counts as reached: the tunnel and TLS got through, and whether a
// broker accepts an upgrade without the MQTT credentials is the broker's
// business, not the proxy's. A connection the proxy lets through and then
// breaks is what the trial after the check is for.
func ProbeBrokers(ctx context.Context, device agent.Device, proxy utils.ProxyFunc) error {
	proxy, err := resolvedProxy(proxy)
	if err != nil {
		return err
	}
	opts, err := NewClientOptions(device, proxy)
	if err != nil {
		return err
	}
	if len(opts.Servers) == 0 {
		return errors.New("no broker to connect to")
	}
	var failures []string
	for _, broker := range opts.Servers {
		attempt, cancel := context.WithTimeout(ctx, connectTimeout(*opts))
		conn, err := dialBroker(attempt, broker, *opts, proxy)
		cancel()
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if errors.Is(err, websocket.ErrBadHandshake) {
			return nil
		}
		failures = append(failures, fmt.Sprintf("%s: %v", Transport(broker), err))
		if ctx.Err() != nil {
			break
		}
	}
	return errors.New(strings.Join(failures, "; "))
}

// resolvedProxy is proxy, or the environment's when it is nil, as the client
// options resolve it.
func resolvedProxy(proxy utils.ProxyFunc) (utils.ProxyFunc, error) {
	if proxy != nil {
		return proxy, nil
	}
	return utils.ResolveProxy("")
}
