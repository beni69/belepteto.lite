package main

import (
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

func newTestHealthcheck(b *Broker) *Healthcheck {
	return NewHealthcheck(b, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestHealthcheckPublishesUntilClosed(t *testing.T) {
	b := newTestBroker(t)
	sent := make(chan string, 64)
	// The literal topic and payloads are what the controller firmware expects.
	if err := b.Subscribe("backend/healthcheck", func(_ string, p []byte) { sent <- string(p) }); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h := newTestHealthcheck(b)
	h.interval = 20 * time.Millisecond
	h.Start()
	for range 3 {
		if got := waitFor(t, sent); got != "true" {
			t.Fatalf("healthcheck = %q, want true", got)
		}
	}

	h.Close()
	h.Close() // closing twice is safe and reports down only once
	last := waitFor(t, sent)
	for last == "true" {
		last = waitFor(t, sent)
	}
	if last != "false" {
		t.Fatalf("healthcheck after Close = %q, want false", last)
	}
	expectNothing(t, sent)
}

func TestHealthcheckSentToNewSubscriber(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	b, err := NewBroker(logger, addr)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	if err := b.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })

	h := newTestHealthcheck(b)
	h.interval = time.Hour // only the startup and subscribe messages are left
	h.subscribeDelay = 50 * time.Millisecond
	h.Start()
	t.Cleanup(h.Close)

	controller := connectTestClient(t, addr, "test-controller")
	received := make(chan string, 16)
	qos := make(chan byte, 16)
	subscribeClient(t, controller, BackendHealthcheck, func(_ paho.Client, m paho.Message) {
		qos <- m.Qos()
		received <- string(m.Payload())
	})
	if got := waitFor(t, received); got != HealthcheckUp {
		t.Fatalf("healthcheck = %q, want %q", got, HealthcheckUp)
	}
	if got := <-qos; got != QoSAtLeastOnce {
		t.Fatalf("QoS = %d, want %d", got, QoSAtLeastOnce)
	}
	expectNothing(t, received)
}

func startTestBroker(t *testing.T) (*Broker, string) {
	t.Helper()
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	b, err := NewBroker(slog.New(slog.NewTextHandler(io.Discard, nil)), addr)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	if err := b.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return b, addr
}

// Closing the broker right after the healthcheck, as on shutdown, must not cut
// off the last message.
func TestHealthcheckDownReachesClients(t *testing.T) {
	// With one processor, the broker's write goroutines do not get to run unless
	// Close waits for them.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for range 5 {
		b, addr := startTestBroker(t)
		received := make(chan string, 64)
		const clients = 3
		for i := range clients {
			client := connectTestClient(t, addr, fmt.Sprintf("test-controller-%d", i))
			subscribeClient(t, client, BackendHealthcheck, func(_ paho.Client, m paho.Message) {
				if string(m.Payload()) == HealthcheckDown {
					received <- HealthcheckDown
				}
			})
		}

		h := newTestHealthcheck(b)
		h.Start()
		h.Close()
		_ = b.Close()
		for range clients {
			waitFor(t, received)
		}
	}
}

func TestHealthcheckMergesSubscriptions(t *testing.T) {
	b := newTestBroker(t)
	sent := make(chan string, 64)
	if err := b.Subscribe(BackendHealthcheck, func(_ string, p []byte) { sent <- string(p) }); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	h := newTestHealthcheck(b)
	h.interval = time.Hour
	h.subscribeDelay = 100 * time.Millisecond
	h.Start()
	t.Cleanup(h.Close)
	waitFor(t, sent) // startup

	for round := range 2 { // a later subscription gets its own message
		for range 20 {
			h.onClientSubscribed("test-controller", BackendHealthcheck)
			time.Sleep(time.Millisecond)
		}
		if got := waitFor(t, sent); got != HealthcheckUp {
			t.Fatalf("round %d: healthcheck = %q, want %q", round, got, HealthcheckUp)
		}
		expectNothing(t, sent)
	}
}

func TestHealthcheckNotQueuedForDisconnectedClient(t *testing.T) {
	b, addr := startTestBroker(t)
	t.Cleanup(func() { _ = b.Close() })
	client := paho.NewClient(paho.NewClientOptions().
		AddBroker("tcp://" + addr).SetClientID("test-controller").SetCleanSession(false))
	if tok := client.Connect(); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
		t.Fatalf("connect: %v", tok.Error())
	}
	subscribeClient(t, client, "#", nil)
	client.Disconnect(100)
	session, ok := b.server.Clients.Get("test-controller")
	if !ok {
		t.Fatal("persistent session is missing")
	}
	waitForCondition(t, session.Closed)

	h := newTestHealthcheck(b)
	h.publish(HealthcheckUp)
	if err := b.PublishString("controller/TEST/dbControl", DBGet, QoSAtLeastOnce); err != nil {
		t.Fatalf("PublishString: %v", err)
	}
	queued := session.State.Inflight.GetAll(false)
	if len(queued) != 1 || queued[0].TopicName != "controller/TEST/dbControl" {
		t.Fatalf("queued messages = %+v, want only dbControl", queued)
	}
}

// A controller with a persistent session must not get a backlog of outdated
// messages when it reconnects, but other queued messages must survive.
func TestPublishExpiringNotQueuedForever(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	b, err := NewBroker(logger, addr)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	if err := b.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })

	received := make(chan string, 16)
	connect := func() paho.Client {
		client := paho.NewClient(paho.NewClientOptions().
			AddBroker("tcp://" + addr).
			SetClientID("test-controller").
			SetCleanSession(false).
			SetDefaultPublishHandler(func(_ paho.Client, m paho.Message) { received <- string(m.Payload()) }))
		if tok := client.Connect(); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
			t.Fatalf("connect: %v", tok.Error())
		}
		return client
	}

	client := connect()
	subscribeClient(t, client, "#", nil)
	client.Disconnect(100)

	for range 3 {
		if err := b.PublishExpiring("test/expiring", []byte("outdated"), QoSAtLeastOnce, time.Second); err != nil {
			t.Fatalf("PublishExpiring: %v", err)
		}
	}
	revoke := DBDelete("AA:BB:CC:DD:00:00:00:00")
	if err := b.PublishString("controller/TEST/dbControl", revoke, QoSAtLeastOnce); err != nil {
		t.Fatalf("PublishString: %v", err)
	}
	// Expiry has one-second resolution and is checked once per second.
	time.Sleep(3500 * time.Millisecond)

	client = connect()
	t.Cleanup(func() { client.Disconnect(100) })
	if got := waitFor(t, received); got != revoke {
		t.Fatalf("first queued message = %q, want %q", got, revoke)
	}
	expectNothing(t, received)
}
