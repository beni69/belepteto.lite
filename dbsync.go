package main

import (
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	// The daily full reconcile runs at this server-local wall-clock time.
	dbSyncHour   = 4
	dbSyncMinute = 0

	// Limits for reassembling segmented dbPush dumps in memory.
	maxDBPushSegments   = 1024
	maxDBPushAssemblies = 8
	dbPushAssemblyTTL   = 2 * time.Minute

	// When the controller subscribes to dbControl (it connected or
	// reconnected), a reconcile is requested after this delay. The delay lets
	// the SUBACK go out first and folds repeated subscriptions into one `get`.
	dbSyncSubscribeDelay = time.Second
)

// DBSync keeps the controller's localDB equal to the set of permanently
// allowed cards. The controller only consults localDB when the server does not
// answer a cardRead in time, so this is the offline fallback list.
//
// A full reconcile asks the controller for its current list (`get`), rebuilds
// the segmented dbPush reply, and sends `delete`/`add` for the differences.
// It runs at startup, daily at 04:00, and shortly after the controller
// subscribes to dbControl. Revocations are also sent immediately through
// RevokeCard/RevokeUserCards.
type DBSync struct {
	store  *Store
	broker *Broker
	topics ControllerTopics
	logger *slog.Logger

	metrics *Metrics

	mu         sync.Mutex
	assemblies map[uint64]*dbPushAssembly

	// reconcileMu serializes reconciles so two dumps never interleave diffs.
	reconcileMu sync.Mutex

	// subscribeDelay and pendingReconcile coalesce reconciles triggered by
	// controller subscriptions. pendingReconcile is guarded by mu.
	subscribeDelay   time.Duration
	pendingReconcile *time.Timer

	stop      chan struct{}
	closeOnce sync.Once
}

type dbPushAssembly struct {
	count    int
	segments map[int][]string
	started  time.Time
}

func NewDBSync(store *Store, broker *Broker, topics ControllerTopics, logger *slog.Logger, metrics *Metrics) *DBSync {
	return &DBSync{
		store:          store,
		broker:         broker,
		topics:         topics,
		logger:         logger.With("component", "dbsync"),
		metrics:        metrics,
		assemblies:     make(map[uint64]*dbPushAssembly),
		subscribeDelay: dbSyncSubscribeDelay,
		stop:           make(chan struct{}),
	}
}

// Start subscribes to dbPush, watches for the controller subscribing to
// dbControl, requests an initial reconcile, and starts the daily schedule.
func (d *DBSync) Start() error {
	if err := d.broker.Subscribe(d.topics.DBPush(), d.metrics.Counted(topicDBPush, d.onDBPush)); err != nil {
		return err
	}
	d.broker.OnClientSubscribed(d.onClientSubscribed)
	d.RequestReconcile()
	go d.schedule()
	return nil
}

// Close stops the daily schedule and any pending subscribe-triggered reconcile.
func (d *DBSync) Close() {
	d.closeOnce.Do(func() { close(d.stop) })
	d.mu.Lock()
	if d.pendingReconcile != nil {
		d.pendingReconcile.Stop()
		d.pendingReconcile = nil
	}
	d.mu.Unlock()
}

// onClientSubscribed requests a reconcile when a network client starts
// listening on dbControl, which in practice means the controller has (re)
// connected and may have missed earlier commands.
func (d *DBSync) onClientSubscribed(clientID, filter string) {
	if !filterMatchesTopic(filter, d.topics.DBControl()) {
		return
	}
	d.logger.Info("controller subscribed to dbControl", "client", clientID, "filter", filter)

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pendingReconcile != nil {
		return
	}
	select {
	case <-d.stop:
		return
	default:
	}
	d.pendingReconcile = time.AfterFunc(d.subscribeDelay, func() {
		d.mu.Lock()
		d.pendingReconcile = nil
		d.mu.Unlock()
		select {
		case <-d.stop:
			return
		default:
		}
		d.RequestReconcile()
	})
}

func (d *DBSync) schedule() {
	for {
		now := time.Now()
		timer := time.NewTimer(nextDailyRun(now, dbSyncHour, dbSyncMinute).Sub(now))
		select {
		case <-d.stop:
			timer.Stop()
			return
		case <-timer.C:
			d.RequestReconcile()
		}
	}
}

// nextDailyRun returns the first hour:minute wall-clock time in now's location
// strictly after now. The date is recomputed each time, so DST shifts are
// handled.
func nextDailyRun(now time.Time, hour, minute int) time.Time {
	y, m, day := now.Date()
	next := time.Date(y, m, day, hour, minute, 0, 0, now.Location())
	if !next.After(now) {
		next = time.Date(y, m, day+1, hour, minute, 0, 0, now.Location())
	}
	return next
}

// RequestReconcile asks the controller to push its localDB. The reconcile runs
// when the complete dump arrives.
func (d *DBSync) RequestReconcile() {
	if err := d.broker.PublishString(d.topics.DBControl(), DBGet, QoSExactlyOnce); err != nil {
		d.logger.Error("publish dbControl get", "err", err)
		return
	}
	d.logger.Info("requested controller localDB")
}

// RevokeCard removes one card from the controller's localDB right away. Cards
// without a known plaintext UID are skipped; they can't have been added by the
// server, and the next reconcile removes them by hash if they are present.
func (d *DBSync) RevokeCard(c *Card) {
	if c == nil || c.CardUIDPlain == nil || *c.CardUIDPlain == "" {
		return
	}
	d.RevokeUIDs([]string{*c.CardUIDPlain})
}

// RevokeUserCards removes all of a user's cards from the controller's localDB
// right away. Call it after the user loses permanent door access.
func (d *DBSync) RevokeUserCards(userID uint) {
	uids, err := d.store.UserCardPlainUIDs(userID)
	if err != nil {
		d.logger.Error("list user card UIDs for revoke", "user", userID, "err", err)
		return
	}
	d.RevokeUIDs(uids)
}

// RevokeUIDs sends `delete <uid>` for each UID.
func (d *DBSync) RevokeUIDs(uids []string) {
	for _, uid := range uids {
		d.publish(DBDelete(uid))
	}
	if len(uids) > 0 {
		d.logger.Info("revoked cards on controller", "count", len(uids))
	}
}

func (d *DBSync) publish(cmd string) {
	if err := d.broker.PublishString(d.topics.DBControl(), cmd, QoSAtLeastOnce); err != nil {
		d.logger.Error("publish dbControl", "err", err)
	}
}

// onDBPush collects dump segments. Per the spec, a dump may arrive without a
// preceding `get`, so every complete dump is reconciled.
func (d *DBSync) onDBPush(_ string, payload []byte) {
	var msg DBPushMsg
	if err := json.Unmarshal(payload, &msg); err != nil {
		d.metrics.InvalidMessage(topicDBPush)
		d.logger.Error("parse dbPush", "err", err)
		return
	}
	if msg.SegmentCount <= 0 || msg.SegmentCount > maxDBPushSegments ||
		msg.SegmentIndex < 0 || msg.SegmentIndex >= msg.SegmentCount {
		d.metrics.InvalidMessage(topicDBPush)
		d.logger.Warn("dbPush with invalid segment", "id", msg.ID,
			"segmentIndex", msg.SegmentIndex, "segmentCount", msg.SegmentCount)
		return
	}

	cards, complete := d.addSegment(msg, time.Now())
	if complete {
		d.reconcile(msg.ID, cards)
	}
}

// addSegment stores one segment and returns the full dump, in segment order,
// once every segment of its ID has arrived.
func (d *DBSync) addSegment(msg DBPushMsg, now time.Time) ([]string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	for id, a := range d.assemblies {
		if now.Sub(a.started) > dbPushAssemblyTTL {
			d.logger.Warn("dropping incomplete dbPush", "id", id,
				"received", len(a.segments), "segmentCount", a.count)
			delete(d.assemblies, id)
		}
	}

	a := d.assemblies[msg.ID]
	if a == nil {
		if len(d.assemblies) >= maxDBPushAssemblies {
			d.logger.Warn("too many incomplete dbPush dumps, ignoring segment", "id", msg.ID)
			return nil, false
		}
		a = &dbPushAssembly{count: msg.SegmentCount, segments: make(map[int][]string), started: now}
		d.assemblies[msg.ID] = a
	}
	if a.count != msg.SegmentCount {
		d.logger.Warn("dbPush segment count changed, dropping dump", "id", msg.ID,
			"was", a.count, "now", msg.SegmentCount)
		delete(d.assemblies, msg.ID)
		return nil, false
	}
	if _, dup := a.segments[msg.SegmentIndex]; dup {
		return nil, false
	}
	a.segments[msg.SegmentIndex] = msg.DB
	if len(a.segments) < a.count {
		return nil, false
	}

	delete(d.assemblies, msg.ID)
	var all []string
	for i := 0; i < a.count; i++ {
		all = append(all, a.segments[i]...)
	}
	return all, true
}

// reconcile compares the controller's dump with the permanently allowed cards
// by hash. Extra entries are deleted using the UID exactly as the controller
// reported it. Missing cards are added when their plaintext UID is known.
func (d *DBSync) reconcile(dumpID uint64, pushed []string) {
	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()

	want, err := d.store.ControllerCards()
	if err != nil {
		d.logger.Error("list controller cards", "err", err)
		return
	}
	wanted := make(map[string]struct{}, len(want))
	for _, c := range want {
		wanted[c.Hash] = struct{}{}
	}

	have := make(map[string]struct{}, len(pushed))
	var deleted, added, awaitingScan int
	for _, uid := range pushed {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			continue
		}
		h := hashCardUID(uid)
		if _, seen := have[h]; seen {
			continue
		}
		have[h] = struct{}{}
		if _, ok := wanted[h]; ok {
			continue
		}
		d.publish(DBDelete(uid))
		deleted++
	}

	for _, c := range want {
		if _, ok := have[c.Hash]; ok {
			continue
		}
		if c.UID == nil || *c.UID == "" {
			awaitingScan++
			continue
		}
		d.publish(DBAdd(*c.UID))
		added++
	}

	d.logger.Info("controller localDB reconciled", "dumpID", dumpID,
		"controllerCards", len(have), "allowedCards", len(want),
		"added", added, "deleted", deleted, "awaitingScan", awaitingScan)
}
