package main

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

// Broker wraps an embedded Mochi-MQTT server and exposes a small
// Publish/Subscribe API backed by the inline client. TLS and real
// authentication (client certs, ACLs) plug into the listener config and auth
// hook later; for now it accepts all connections.
type Broker struct {
	server *mqtt.Server
	addr   string
	subID  int

	// expiringClient publishes messages that have an expiry, see PublishExpiring.
	expiringClient *mqtt.Client

	subscribeMu       sync.RWMutex
	subscribeHandlers []SubscribeHandler
}

// MessageHandler receives the topic and raw payload of an inbound message.
type MessageHandler func(topic string, payload []byte)

// SubscribeHandler is told when a network client successfully subscribes to a
// filter. It runs on the broker's packet-handling goroutine before the SUBACK
// is sent, so it must not block.
type SubscribeHandler func(clientID, filter string)

func NewBroker(logger *slog.Logger, addr string) (*Broker, error) {
	server := mqtt.New(&mqtt.Options{
		InlineClient: true,
		Logger:       logger.With("component", "mqtt"),
	})

	// Allow-all auth for now. Replaced by cert-based auth + ACL hooks later.
	if err := server.AddHook(new(authHook), nil); err != nil {
		return nil, fmt.Errorf("add auth hook: %w", err)
	}

	b := &Broker{server: server, addr: addr}
	b.expiringClient = server.NewClient(nil, "local", "inline-expiring", true)
	b.expiringClient.Properties.ProtocolVersion = 5
	if err := server.AddHook(&subscribeHook{broker: b}, nil); err != nil {
		return nil, fmt.Errorf("add subscribe hook: %w", err)
	}

	tcp := newTCPListener(server, listeners.Config{
		ID:      "tcp",
		Address: addr,
	})
	if err := server.AddListener(tcp); err != nil {
		return nil, fmt.Errorf("add tcp listener: %w", err)
	}

	return b, nil
}

// Start begins serving in a background goroutine. Serve() itself returns once
// listeners are established, so this does not block.
func (b *Broker) Start() error {
	return b.server.Serve()
}

func (b *Broker) Close() error {
	return b.server.Close()
}

// WaitDelivered waits until connected clients have acknowledged every message
// sent to them, and reports whether they did so in time. Publishing only queues
// a message, and Close drops what is still queued.
func (b *Broker) WaitDelivered(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		// Sleep first: QoS 0 messages are not acknowledged, but this gives them
		// time to go out.
		time.Sleep(50 * time.Millisecond)
		if b.delivered() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

func (b *Broker) delivered() bool {
	for _, cl := range b.server.Clients.GetAll() {
		if !cl.Net.Inline && !cl.Closed() && cl.State.Inflight.Len() > 0 {
			return false
		}
	}
	return true
}

// Publish sends a message to a topic via the inline client.
func (b *Broker) Publish(topic string, payload []byte, qos byte) error {
	return b.server.Publish(topic, payload, false, qos)
}

// PublishExpiring is Publish for messages that are worthless after a while.
// Messages with QoS above 0 are queued for disconnected clients that have a
// persistent session, and the expiry removes them from that queue.
//
// Mochi only expires messages published by an MQTT 5 client, and its own inline
// client is MQTT 3.1.1, so these go through a separate inline client.
func (b *Broker) PublishExpiring(topic string, payload []byte, qos byte, expiry time.Duration) error {
	return b.server.InjectPacket(b.expiringClient, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: qos},
		TopicName:   topic,
		Payload:     payload,
		PacketID:    uint16(qos), // only needed to pass validation, as in Server.Publish
		Properties:  packets.Properties{MessageExpiryInterval: uint32(expiry / time.Second)},
	})
}

// PublishString is a convenience for the plaintext commands the controller
// expects (doorControl, command, dbControl).
func (b *Broker) PublishString(topic, payload string, qos byte) error {
	return b.Publish(topic, []byte(payload), qos)
}

// Subscribe registers an inline subscription. Each call gets a unique
// subscription id so multiple subscriptions coexist.
func (b *Broker) Subscribe(filter string, handler MessageHandler) error {
	b.subID++
	return b.server.Subscribe(filter, b.subID, func(_ *mqtt.Client, _ packets.Subscription, pk packets.Packet) {
		handler(pk.TopicName, pk.Payload)
	})
}

// HasConnectedSubscriber reports whether a connected network client would get a
// message to this topic. Disconnected clients with a persistent session keep
// their subscriptions but do not count, and neither does the server itself. A
// client that lost power counts until its keepalive runs out.
func (b *Broker) HasConnectedSubscriber(topic string) bool {
	connected := func(subscriptions map[string]packets.Subscription) bool {
		for id := range subscriptions {
			if cl, ok := b.server.Clients.Get(id); ok && !cl.Net.Inline && !cl.Closed() {
				return true
			}
		}
		return false
	}
	subscribers := b.server.Topics.Subscribers(topic)
	if connected(subscribers.Subscriptions) {
		return true
	}
	for _, group := range subscribers.Shared {
		if connected(group) {
			return true
		}
	}
	return false
}

// OnClientSubscribed registers a handler for successful subscriptions by
// network clients. Subscriptions made by the server's own inline client are
// not reported.
func (b *Broker) OnClientSubscribed(handler SubscribeHandler) {
	b.subscribeMu.Lock()
	defer b.subscribeMu.Unlock()
	b.subscribeHandlers = append(b.subscribeHandlers, handler)
}

func (b *Broker) notifySubscribed(clientID, filter string) {
	b.subscribeMu.RLock()
	handlers := b.subscribeHandlers
	b.subscribeMu.RUnlock()
	for _, h := range handlers {
		h(clientID, filter)
	}
}

// authHook allows everything, except that it keeps healthchecks from being queued
// for disconnected clients with a persistent session. They are outdated by the
// time the client is back, and would crowd out important messages in the queue,
// such as card revocations. The expiry alone does not prevent that: Mochi ignores
// it for an MQTT 5 client whose Receive Maximum is used up, and expired messages
// never free it again.
type authHook struct {
	auth.AllowHook
}

func (h *authHook) OnACLCheck(cl *mqtt.Client, topic string, write bool) bool {
	return write || topic != BackendHealthcheck || !cl.Closed()
}

// subscribeHook forwards successful network-client subscriptions to the
// broker's SubscribeHandlers.
type subscribeHook struct {
	mqtt.HookBase
	broker *Broker
}

func (h *subscribeHook) ID() string { return "subscribe-observer" }

func (h *subscribeHook) Provides(b byte) bool { return b == mqtt.OnSubscribed }

func (h *subscribeHook) OnSubscribed(cl *mqtt.Client, pk packets.Packet, reasonCodes []byte) {
	if cl == nil || cl.Net.Inline {
		return
	}
	for i, sub := range pk.Filters {
		// Reason codes below 0x80 are granted QoS levels; anything else failed.
		if i >= len(reasonCodes) || reasonCodes[i] >= packets.ErrUnspecifiedError.Code {
			continue
		}
		h.broker.notifySubscribed(cl.ID, sub.Filter)
	}
}

// filterMatchesTopic reports whether an MQTT subscription filter, optionally
// shared ($share/<group>/<filter>), receives messages published to topic.
func filterMatchesTopic(filter, topic string) bool {
	if mqtt.IsSharedFilter(filter) {
		parts := strings.SplitN(filter, "/", 3)
		if len(parts) < 3 {
			return false
		}
		filter = parts[2]
	}
	// Wildcards in the first level never match topics starting with '$'.
	if strings.HasPrefix(topic, "$") && (strings.HasPrefix(filter, "+") || strings.HasPrefix(filter, "#")) {
		return false
	}

	f := strings.Split(filter, "/")
	t := strings.Split(topic, "/")
	for i, level := range f {
		if level == "#" {
			return i == len(f)-1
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
