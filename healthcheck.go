package main

import (
	"log/slog"
	"sync"
	"time"
)

const (
	// The spec recommends the expiry but gives no interval or controller timeout.
	// Its first version asked for a message at least every minute and had the
	// controller go offline after 2 minutes. This is well within both, and three
	// messages fit in the expiry.
	healthcheckInterval = 10 * time.Second
	healthcheckExpiry   = 30 * time.Second

	// A client that subscribes to the healthcheck gets one after this delay,
	// which lets the SUBACK go out first.
	healthcheckSubscribeDelay = time.Second

	// On shutdown, clients get this long to acknowledge HealthcheckDown.
	healthcheckDownTimeout = time.Second
	// healthcheckCloseTimeout limits Close if a client that stopped reading
	// blocks the broker.
	healthcheckCloseTimeout = 2 * time.Second
)

// Healthcheck tells controllers that the server can process cards. A controller
// that hears nothing for a while treats the server as offline and decides from
// its own card list.
//
// It publishes HealthcheckUp at startup, periodically, and shortly after a
// client subscribes, so that a controller that just connected does not wait for
// the next periodic message. Close publishes HealthcheckDown.
type Healthcheck struct {
	broker *Broker
	logger *slog.Logger

	interval       time.Duration
	subscribeDelay time.Duration

	// pendingSubscribed merges the messages for clients that subscribe at about
	// the same time, since each message goes to every subscriber.
	mu                sync.Mutex
	pendingSubscribed *time.Timer

	subscribed chan struct{}
	stop       chan struct{}
	done       chan struct{}
	closeOnce  sync.Once
}

func NewHealthcheck(broker *Broker, logger *slog.Logger) *Healthcheck {
	return &Healthcheck{
		broker:         broker,
		logger:         logger.With("component", "healthcheck"),
		interval:       healthcheckInterval,
		subscribeDelay: healthcheckSubscribeDelay,
		subscribed:     make(chan struct{}, 1),
		stop:           make(chan struct{}),
		done:           make(chan struct{}),
	}
}

// Start begins publishing. Call it once the server answers card reads.
func (h *Healthcheck) Start() {
	h.broker.OnClientSubscribed(h.onClientSubscribed)
	go h.run()
}

// Close stops publishing, reports the server as down, and waits until connected
// clients have received that. It must only be called after Start, and before the
// broker is closed.
func (h *Healthcheck) Close() {
	h.closeOnce.Do(func() { close(h.stop) })
	select {
	case <-h.done:
	case <-time.After(healthcheckCloseTimeout):
		h.logger.Warn("healthcheck did not stop in time")
	}
}

// run does all the publishing, so HealthcheckDown is always the last message.
func (h *Healthcheck) run() {
	defer close(h.done)
	ticker := time.NewTicker(h.interval)
	defer ticker.Stop()

	h.publish(HealthcheckUp)
	for {
		select {
		case <-h.stop:
			h.publish(HealthcheckDown)
			if !h.broker.WaitDelivered(healthcheckDownTimeout) {
				h.logger.Warn("not every client acknowledged the shutdown")
			}
			return
		case <-ticker.C:
		case <-h.subscribed:
		}
		h.publish(HealthcheckUp)
	}
}

func (h *Healthcheck) onClientSubscribed(_, filter string) {
	if !filterMatchesTopic(filter, BackendHealthcheck) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pendingSubscribed != nil {
		return
	}
	h.pendingSubscribed = time.AfterFunc(h.subscribeDelay, func() {
		h.mu.Lock()
		h.pendingSubscribed = nil
		h.mu.Unlock()
		select {
		case h.subscribed <- struct{}{}:
		default: // one is already due
		}
	})
}

func (h *Healthcheck) publish(state string) {
	if err := h.broker.PublishExpiring(BackendHealthcheck, []byte(state), QoSAtLeastOnce, healthcheckExpiry); err != nil {
		h.logger.Error("publish healthcheck", "state", state, "err", err)
	}
}
