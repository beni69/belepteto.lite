package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

func wantBrokerCloses(t *testing.T, b *Broker) {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		_ = b.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(mqttCloseTimeout + 5*time.Second):
		t.Fatal("broker did not close")
	}
}

func dial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn.(*net.TCPConn)
}

func TestBrokerClosesWhileClientsDisconnect(t *testing.T) {
	for range 20 {
		b, addr := startTestBroker(t)
		connectTestClient(t, addr, "test-controller")

		// Every disconnect removes the client from this list. Doing only that, and
		// constantly, makes it certain to happen at the critical moment.
		stop := make(chan struct{})
		for range 4 {
			go func() {
				for {
					select {
					case <-stop:
						return
					default:
						b.server.Clients.Delete("another-client")
					}
				}
			}()
		}
		wantBrokerCloses(t, b)
		close(stop)
	}
}

func TestBrokerClosesWithSilentConnection(t *testing.T) {
	b, addr := startTestBroker(t)
	conn := dial(t, addr)
	// Once this client is connected, the earlier connection was accepted too.
	connectTestClient(t, addr, "test-controller")

	wantBrokerCloses(t, b)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Errorf("connection is still open: %v", err)
	}
}

func TestBrokerClosesWithClientThatStoppedReading(t *testing.T) {
	b, addr := startTestBroker(t)
	conn := dial(t, addr)
	_ = conn.SetReadBuffer(4096)
	write := func(packet string) {
		t.Helper()
		if _, err := conn.Write([]byte(packet)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	write("\x10\x11\x00\x04MQTT\x04\x02\x00\x00\x00\x05stuck") // CONNECT without keepalive
	write("\x82\x09\x00\x01\x00\x04test\x00")                  // SUBSCRIBE to test
	waitForCondition(t, func() bool {
		cl, ok := b.server.Clients.Get("stuck")
		return ok && len(cl.State.Subscriptions.GetAll()) == 1
	})

	// Fill the connection's buffers until the broker cannot write any more.
	payload := strings.Repeat("x", 1<<20)
	for range 32 {
		if err := b.PublishString("test", payload, QoSAtMostOnce); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	wantBrokerCloses(t, b)
}
