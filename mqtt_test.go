package main

import (
	"io"
	"log/slog"
	"testing"
	"time"
)

func newTestBroker(t *testing.T) *Broker {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// :0 lets the OS pick a free port so parallel test runs don't collide.
	b, err := NewBroker(logger, ":0")
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	if err := b.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// testServices is the MQTT side of the app wired to one test store: a broker,
// the access service, and the controller localDB sync, all started.
type testServices struct {
	broker *Broker
	topics ControllerTopics
	access *AccessService
	dbsync *DBSync
}

// newTestServices builds a test broker plus the access and dbsync services
// wired to the given store. Used by web-layer tests that need the router's
// MQTT-backed dependencies.
func newTestServices(t *testing.T, store *Store) testServices {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := newTestBroker(t)
	topics := NewControllerTopics("TEST")
	metrics := NewMetrics("TEST", logger)
	access := NewAccessService(store, b, topics, logger, metrics)
	// Tests receive the commands in the server itself, not as a connected client.
	access.controllerOnline = func() bool { return true }
	if err := access.Start(); err != nil {
		t.Fatalf("access.Start: %v", err)
	}
	t.Cleanup(access.Close)
	dbsync := NewDBSync(store, b, topics, logger, metrics)
	if err := dbsync.Start(); err != nil {
		t.Fatalf("dbsync.Start: %v", err)
	}
	t.Cleanup(dbsync.Close)
	return testServices{broker: b, topics: topics, access: access, dbsync: dbsync}
}

func TestBrokerInlinePublishSubscribe(t *testing.T) {
	b := newTestBroker(t)

	got := make(chan string, 1)
	if err := b.Subscribe("controller/1619/cardRead", func(topic string, payload []byte) {
		got <- topic + "|" + string(payload)
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	if err := b.PublishString("controller/1619/cardRead", `{"id":1}`, QoSExactlyOnce); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	select {
	case msg := <-got:
		want := `controller/1619/cardRead|{"id":1}`
		if msg != want {
			t.Fatalf("got %q, want %q", msg, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not receive the message")
	}
}

func TestBrokerMultipleSubscriptions(t *testing.T) {
	b := newTestBroker(t)

	a := make(chan []byte, 1)
	c := make(chan []byte, 1)
	if err := b.Subscribe("controller/1619/heartbeat", func(_ string, p []byte) { a <- p }); err != nil {
		t.Fatalf("subscribe a: %v", err)
	}
	if err := b.Subscribe("controller/1619/syslog", func(_ string, p []byte) { c <- p }); err != nil {
		t.Fatalf("subscribe c: %v", err)
	}

	_ = b.PublishString("controller/1619/heartbeat", "hb", QoSAtMostOnce)
	_ = b.PublishString("controller/1619/syslog", "log", QoSExactlyOnce)

	for i := 0; i < 2; i++ {
		select {
		case p := <-a:
			if string(p) != "hb" {
				t.Errorf("heartbeat payload = %q", p)
			}
		case p := <-c:
			if string(p) != "log" {
				t.Errorf("syslog payload = %q", p)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for messages")
		}
	}
}
