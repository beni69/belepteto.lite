package main

import (
	"net"
	"sync"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

// mqttCloseTimeout is how long clients get to take the DISCONNECT when the
// broker closes, before their connections are cut.
const mqttCloseTimeout = 2 * time.Second

// tcpListener is Mochi's TCP listener with its own Close, because closing Mochi
// v2.7.9 can hang forever:
//
//   - if a client disconnects at the same moment, since Clients.GetByListener
//     takes a read lock twice (mochi-mqtt/server#488);
//   - if a connection has not sent its CONNECT yet, since only registered
//     clients are disconnected, but all connections are waited for
//     (mochi-mqtt/server#551);
//   - if a client stopped reading, since sending it the DISCONNECT blocks.
//
// Use listeners.TCP directly again once a release fixes these.
type tcpListener struct {
	*listeners.TCP
	server *mqtt.Server

	mu      sync.Mutex
	closing bool
	conns   map[net.Conn]struct{}
	served  sync.WaitGroup // one per entry in conns
}

func newTCPListener(server *mqtt.Server, config listeners.Config) *tcpListener {
	return &tcpListener{
		TCP:    listeners.NewTCP(config),
		server: server,
		conns:  make(map[net.Conn]struct{}),
	}
}

// Serve accepts connections and keeps track of them until they end.
func (l *tcpListener) Serve(establish listeners.EstablishFn) {
	l.TCP.Serve(func(id string, conn net.Conn) error {
		if !l.add(conn) {
			return conn.Close()
		}
		defer l.remove(conn)
		return establish(id, conn)
	})
}

// Close stops accepting connections, disconnects the clients, and waits until
// every connection has ended. It does not use Mochi's function for that.
func (l *tcpListener) Close(listeners.CloseFn) {
	l.mu.Lock()
	l.closing = true
	l.mu.Unlock()
	l.TCP.Close(func(string) {})

	// Cutting the connection also releases a write that is blocked on it.
	timer := time.AfterFunc(mqttCloseTimeout, l.cutConnections)
	defer timer.Stop()
	for _, cl := range l.server.Clients.GetAll() {
		if cl.Net.Listener == l.ID() && !cl.Closed() {
			_ = l.server.DisconnectClient(cl, packets.ErrServerShuttingDown)
		}
	}

	// What is left has not sent a CONNECT, or did so only just now.
	l.cutConnections()
	l.served.Wait()
}

// add reports whether the connection may be served.
func (l *tcpListener) add(conn net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing {
		return false
	}
	l.conns[conn] = struct{}{}
	l.served.Add(1)
	return true
}

func (l *tcpListener) remove(conn net.Conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.conns, conn)
	l.served.Done()
}

func (l *tcpListener) cutConnections() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for conn := range l.conns {
		_ = conn.Close()
	}
}
