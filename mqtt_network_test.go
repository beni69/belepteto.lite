package main

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

// freePort asks the OS for an available TCP port and returns it.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// TestBrokerAcceptsNetworkClient proves the embedded broker accepts a real MQTT
// client over TCP and routes its publish to an inline subscription — the exact
// path the cardreader will use.
func TestBrokerAcceptsNetworkClient(t *testing.T) {
	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	b, err := NewBroker(logger, addr)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	if err := b.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer b.Close()

	got := make(chan []byte, 1)
	if err := b.Subscribe("controller/1619/cardRead", func(_ string, p []byte) {
		got <- p
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	opts := paho.NewClientOptions().
		AddBroker("tcp://" + addr).
		SetClientID("test-cardreader").
		SetConnectTimeout(3 * time.Second)
	client := paho.NewClient(opts)
	if tok := client.Connect(); tok.WaitTimeout(3*time.Second) && tok.Error() != nil {
		t.Fatalf("connect: %v", tok.Error())
	}
	defer client.Disconnect(250)

	payload := `{"cards":[{"cardID":"aa:bb:cc:dd:00:00:00:00"}],"id":42,"timestamp":0}`
	tok := client.Publish("controller/1619/cardRead", QoSExactlyOnce, false, payload)
	tok.WaitTimeout(3 * time.Second)
	if tok.Error() != nil {
		t.Fatalf("publish: %v", tok.Error())
	}

	select {
	case p := <-got:
		if string(p) != payload {
			t.Fatalf("payload mismatch: got %q", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("inline subscription did not receive the network publish")
	}
}

// TestExpiringCommandIsNotDeliveredLate covers a controller with a persistent
// session that is offline while the door is opened.
func TestExpiringCommandIsNotDeliveredLate(t *testing.T) {
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	b, err := NewBroker(slog.New(slog.NewTextHandler(io.Discard, nil)), addr)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	if err := b.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer b.Close()

	const topic = "controller/1619/doorControl"
	got := make(chan string, 4)
	connect := func() paho.Client {
		client := paho.NewClient(paho.NewClientOptions().
			AddBroker("tcp://" + addr).
			SetClientID("controller").
			SetCleanSession(false).
			SetDefaultPublishHandler(func(_ paho.Client, m paho.Message) { got <- string(m.Payload()) }))
		if tok := client.Connect(); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
			t.Fatalf("connect: %v", tok.Error())
		}
		return client
	}
	client := connect()
	if tok := client.Subscribe(topic, QoSExactlyOnce, nil); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
		t.Fatalf("subscribe: %v", tok.Error())
	}
	if err := b.PublishExpiring(topic, []byte(DoorOpen), QoSExactlyOnce, doorControlExpiry); err != nil {
		t.Fatal(err)
	}
	if v := waitFor(t, got); v != DoorOpen {
		t.Fatalf("online controller got %q", v)
	}
	client.Disconnect(100)

	// The plain message shows that the session does survive the reconnect.
	if err := b.PublishExpiring(topic, []byte(DoorOpen), QoSExactlyOnce, doorControlExpiry); err != nil {
		t.Fatal(err)
	}
	if err := b.PublishString(topic, "kept", QoSExactlyOnce); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second)
	defer connect().Disconnect(100)
	if v := waitFor(t, got); v != "kept" {
		t.Fatalf("after reconnect the controller got %q, want only the message without expiry", v)
	}
	select {
	case v := <-got:
		t.Fatalf("unexpected late command %q", v)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestHasConnectedSubscriber(t *testing.T) {
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	b, err := NewBroker(slog.New(slog.NewTextHandler(io.Discard, nil)), addr)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	if err := b.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer b.Close()

	const topic = "controller/1619/doorControl"
	if err := b.Subscribe(topic, func(string, []byte) {}); err != nil {
		t.Fatal(err)
	}
	if b.HasConnectedSubscriber(topic) {
		t.Error("the server's own subscription counts")
	}

	for _, filter := range []string{topic, "controller/1619/#", "$share/group/" + topic} {
		client := paho.NewClient(paho.NewClientOptions().
			AddBroker("tcp://" + addr).
			SetClientID("controller " + filter).
			SetCleanSession(false))
		if tok := client.Connect(); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
			t.Fatalf("connect: %v", tok.Error())
		}
		if b.HasConnectedSubscriber(topic) {
			t.Errorf("%s: a client counts before it subscribes", filter)
		}
		if tok := client.Subscribe(filter, QoSExactlyOnce, nil); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
			t.Fatalf("subscribe: %v", tok.Error())
		}
		if !b.HasConnectedSubscriber(topic) {
			t.Errorf("%s: a connected subscriber does not count", filter)
		}
		// The session and its subscription stay, but the client is gone.
		client.Disconnect(100)
		waitForCondition(t, func() bool { return !b.HasConnectedSubscriber(topic) })
	}
}
