package main

import (
	"log/slog"
	"sync"
	"time"
)

// ReportedEvent is an event that the controller handled without the server and
// reported afterwards.
type ReportedEvent struct {
	Type     string // EntryOffline, EntryTimeout, or EntryManual
	Card     string // empty for EntryManual
	Accepted bool
	At       time.Time
	// ControllerTime is set if At is the controller's own time of the event and
	// not the time of receipt. Only then can a repeated report be recognized.
	ControllerTime bool
}

const (
	eventQueueSize = 1024
	eventBatchSize = 256
)

// eventRetryDelays are the waits between attempts to save a batch.
var eventRetryDelays = []time.Duration{time.Second, 5 * time.Second, 15 * time.Second}

// eventRecorder saves reported events in the background. The broker runs message
// handlers on the connection's read loop, so saving a backlog there would hold
// up the card reads behind it. Queued events are saved together, which keeps a
// backlog short: the broker has already acknowledged them, so the controller
// will not send them again.
type eventRecorder struct {
	store   *Store
	logger  *slog.Logger
	metrics *Metrics

	// mu lets Close wait for running Add calls before it closes the queue.
	mu     sync.RWMutex
	closed bool
	queue  chan ReportedEvent
	stop   chan struct{} // closed by Close to skip the retry delays
	done   chan struct{}
}

func newEventRecorder(store *Store, logger *slog.Logger, metrics *Metrics) *eventRecorder {
	r := &eventRecorder{
		store:   store,
		logger:  logger,
		metrics: metrics,
		queue:   make(chan ReportedEvent, eventQueueSize),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go r.run()
	return r
}

// Add queues an event. It blocks while the queue is full.
func (r *eventRecorder) Add(event ReportedEvent) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		// A handler was still running when the broker closed.
		r.save([]ReportedEvent{event})
		return
	}
	r.queue <- event
}

// Close saves the queued events and stops. Closing twice is safe.
func (r *eventRecorder) Close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.stop)
		close(r.queue)
	}
	r.mu.Unlock()
	<-r.done
}

func (r *eventRecorder) run() {
	defer close(r.done)
	for event := range r.queue {
		// This is the only reader, so the events counted here can be received
		// without blocking.
		batch := []ReportedEvent{event}
		for range min(len(r.queue), eventBatchSize-1) {
			batch = append(batch, <-r.queue)
		}
		r.save(batch)
	}
}

// save stores a batch as a whole, retrying if the database is not available. If
// that fails, it logs what is needed to add the events by hand. Every event is
// counted in the metrics, except for one that was reported before.
func (r *eventRecorder) save(batch []ReportedEvent) {
	for attempt := 0; ; attempt++ {
		saved, err := r.store.SaveReportedEvents(batch)
		if err == nil {
			for _, e := range saved {
				r.metrics.AccessEvent(e.Type, e.Accepted)
				r.logger.Info("event reported by controller", "type", e.Type, "accepted", e.Accepted, "at", e.At)
			}
			return
		}
		if attempt == len(eventRetryDelays) {
			for _, e := range batch {
				r.metrics.AccessEvent(e.Type, e.Accepted)
				r.logger.Error("reported event lost", "type", e.Type, "at", e.At,
					"accepted", e.Accepted, "uid_prefix", cardUIDPrefix(e.Card), "err", err)
			}
			return
		}
		r.logger.Warn("save reported events, will retry", "count", len(batch), "err", err)
		select {
		case <-time.After(eventRetryDelays[attempt]):
		case <-r.stop:
		}
	}
}
