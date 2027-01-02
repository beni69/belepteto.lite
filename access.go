package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
)

var (
	ErrDoorAccessDenied  = errors.New("door access denied")
	ErrControllerOffline = errors.New("the door controller is offline")
	ErrPairingBusy       = errors.New("the reader is busy with another pairing")
)

// doorControlExpiry is what the protocol recommends for doorControl.
const doorControlExpiry = time.Second

// PairingState is the lifecycle of the single global pairing session.
type PairingState string

const (
	PairingIdle      PairingState = "idle"
	PairingWaiting   PairingState = "waiting"
	PairingPaired    PairingState = "paired"
	PairingTimeout   PairingState = "timeout"
	PairingDuplicate PairingState = "duplicate"
	PairingBusy      PairingState = "busy"
	PairingDenied    PairingState = "denied"
	PairingError     PairingState = "error"
)

// PairingStatus is what the frontend poll endpoint reads.
type PairingStatus struct {
	State   PairingState
	Message string
}

// AccessService handles card-read decisions, remote door opens, and the single
// global card-pairing session. It subscribes to cardRead and publishes
// doorControl / command responses. It also logs the events that the controller
// handled on its own and reports on entries.
type AccessService struct {
	store   *Store
	broker  *Broker
	topics  ControllerTopics
	logger  *slog.Logger
	metrics *Metrics
	timeout time.Duration

	// controllerOnline reports whether a door command can reach the controller.
	// It needs both signs: another client, such as a monitoring tool, can be
	// subscribed to the topic, and a controller that lost power stays connected
	// until its keepalive runs out. The heartbeat alone stays recent for a while
	// after a disconnect.
	// Tests replace it, because they have no connected controller.
	controllerOnline func() bool

	mu      sync.Mutex
	pairing *pairingSession
	// lastResult holds the outcome of the most recent pairing attempt per user,
	// so the poll endpoint can report paired/timeout/duplicate once the session
	// itself is gone.
	lastResult map[uint]PairingStatus
	timer      *time.Timer

	// reported saves the events from entries. It is set by Start.
	reported *eventRecorder
}

type pairingSession struct {
	userID  uint
	byAdmin bool
}

func NewAccessService(store *Store, broker *Broker, topics ControllerTopics, logger *slog.Logger, metrics *Metrics) *AccessService {
	return &AccessService{
		store:      store,
		broker:     broker,
		topics:     topics,
		logger:     logger.With("component", "access"),
		metrics:    metrics,
		timeout:    10 * time.Second,
		lastResult: make(map[uint]PairingStatus),
		controllerOnline: func() bool {
			return metrics.ControllerUp() && broker.HasConnectedSubscriber(topics.DoorControl())
		},
	}
}

// CanOpenDoorAt checks the current account and access window for a user. It is
// used both to decide whether the UI should show remote open and to enforce the
// policy again when a user submits an open request.
func (a *AccessService) CanOpenDoorAt(userID uint, at time.Time) (bool, error) {
	user, err := a.store.UserByID(userID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return a.userHasDoorAccess(user, at)
}

func (a *AccessService) CanOpenDoor(userID uint) (bool, error) {
	return a.CanOpenDoorAt(userID, time.Now().UTC())
}

func (a *AccessService) userHasDoorAccess(user *User, at time.Time) (bool, error) {
	if !user.Active {
		return false, nil
	}
	if user.PermanentAccess {
		return true, nil
	}
	return a.store.HasActiveAccessGrant(user.ID, at.UTC())
}

// OpenDoorForUser rechecks authorization immediately before publishing the
// controller's remote-open command. Unlike card-read replies, remote opens have
// no card-read correlation ID, so the protocol command is plain "open". via is the
// API client that asked on the user's behalf, or nil if the user asked directly.
// An open that cannot reach the controller is refused, so that the entry log does
// not show someone entering who could not.
func (a *AccessService) OpenDoorForUser(userID uint, via *APIClient) error {
	now := time.Now().UTC()
	allowed, err := a.CanOpenDoorAt(userID, now)
	if err != nil {
		return err
	}
	if !allowed {
		a.metrics.AccessEvent(accessRemote, false)
		return ErrDoorAccessDenied
	}
	logger := a.logger.With("user", userID)
	if via != nil {
		logger = logger.With("api_client_id", via.ID, "api_client", via.Name)
	}
	if !a.controllerOnline() {
		logger.Warn("remote door open refused: controller offline")
		return ErrControllerOffline
	}
	if err := a.publishDoorControl(DoorOpen); err != nil {
		return err
	}
	a.metrics.AccessEvent(accessRemote, true)
	entry := &Entry{UserID: &userID, CreatedAt: now}
	if via != nil {
		entry.APIClientID, entry.APIClient = &via.ID, &via.Name
	}
	if err := a.store.CreateEntry(entry); err != nil {
		logger.Error("log remote door open", "err", err)
	}
	logger.Info("remote door open requested")
	return nil
}

// publishDoorControl sends a command that is only useful right away. The expiry
// keeps the broker from queueing it for an offline controller. It does not stop a
// command that is already in a stalled connection, which arrives late.
func (a *AccessService) publishDoorControl(cmd string) error {
	return a.broker.PublishExpiring(a.topics.DoorControl(), []byte(cmd), QoSExactlyOnce, doorControlExpiry)
}

// Start subscribes to the controller's cardRead and entries topics. Call it
// before the broker starts: messages that arrive without a subscription are
// acknowledged to the controller and lost.
func (a *AccessService) Start() error {
	a.reported = newEventRecorder(a.store, a.logger, a.metrics)
	if err := a.broker.Subscribe(a.topics.CardRead(), a.metrics.Counted(topicCardRead, a.onCardRead)); err != nil {
		return err
	}
	return a.broker.Subscribe(a.topics.Entries(), a.metrics.Counted(topicEntries, a.onEntry))
}

// Close saves the reported events that are still queued and stops any running
// pairing timer. Call it after the broker is closed, so that no more arrive.
func (a *AccessService) Close() {
	if a.reported != nil {
		a.reported.Close()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
}

// StartPairing begins a pairing session in which userID adds a card to their own
// account. It is denied if the card policy does not allow that. If a session for
// another account is already active, the request is rejected as busy. If one for
// this account is active, it simply continues. The error is also kept as the
// user's pairing status.
func (a *AccessService) StartPairing(userID uint) error {
	return a.startPairing(pairingSession{userID: userID})
}

// StartAdminPairing is StartPairing on behalf of an administrator, for whom only
// the active-card limit applies.
func (a *AccessService) StartAdminPairing(userID uint) error {
	return a.startPairing(pairingSession{userID: userID, byAdmin: true})
}

func (a *AccessService) startPairing(session pairingSession) error {
	userID := session.userID

	// A double click, a reload, or a second tab can start the same pairing
	// again. The reader is still waiting for the card, so keep reporting that.
	a.mu.Lock()
	active := a.pairing != nil && a.pairing.userID == userID
	a.mu.Unlock()
	if active {
		return nil
	}

	if err := a.store.CheckCardPairing(userID, session.byAdmin); err != nil {
		a.setResult(userID, a.pairingFailure(err))
		return err
	}

	a.mu.Lock()
	if a.pairing != nil {
		own := a.pairing.userID == userID // started since the check above
		a.mu.Unlock()
		if own {
			return nil
		}
		a.setResult(userID, PairingStatus{State: PairingBusy, Message: "The reader is busy with another pairing. Try again shortly."})
		return ErrPairingBusy
	}
	a.pairing = &session
	a.lastResult[userID] = PairingStatus{State: PairingWaiting, Message: "Waiting for a card swipe…"}
	a.timer = time.AfterFunc(a.timeout, func() { a.onTimeout(userID) })
	a.mu.Unlock()

	if err := a.broker.PublishString(a.topics.Command(), CmdAlternativeColorOn, QoSAtLeastOnce); err != nil {
		a.logger.Error("publish alternativeColorOn", "err", err)
	}
	a.logger.Info("pairing started", "user", userID)
	return nil
}

// pairingFailure describes why a card could not be paired.
func (a *AccessService) pairingFailure(err error) PairingStatus {
	switch {
	case errors.Is(err, ErrCardPairingDisabled):
		return PairingStatus{State: PairingDenied, Message: "An administrator has turned off adding cards for this account."}
	case errors.Is(err, ErrCardLimitReached):
		return PairingStatus{State: PairingDenied, Message: "This account has reached its active card limit. Remove or suspend a card first."}
	case errors.Is(err, ErrDuplicate):
		return PairingStatus{State: PairingDuplicate, Message: "That card is already registered."}
	default:
		a.logger.Error("pair card", "err", err)
		return PairingStatus{State: PairingError, Message: "Could not complete pairing. Try again."}
	}
}

func (a *AccessService) onTimeout(userID uint) {
	a.mu.Lock()
	// Only act if this user's session is still the active one.
	if a.pairing == nil || a.pairing.userID != userID {
		a.mu.Unlock()
		return
	}
	a.pairing = nil
	a.timer = nil
	a.lastResult[userID] = PairingStatus{State: PairingTimeout, Message: "No card detected. Pairing timed out."}
	a.mu.Unlock()

	a.publishColorOff()
	a.logger.Info("pairing timed out", "user", userID)
}

// PairingStatusFor returns the current pairing status for a user.
func (a *AccessService) PairingStatusFor(userID uint) PairingStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st, ok := a.lastResult[userID]; ok {
		return st
	}
	return PairingStatus{State: PairingIdle}
}

func (a *AccessService) setResult(userID uint, st PairingStatus) {
	a.mu.Lock()
	a.lastResult[userID] = st
	a.mu.Unlock()
}

func (a *AccessService) publishColorOff() {
	if err := a.broker.PublishString(a.topics.Command(), CmdAlternativeColorOff, QoSAtLeastOnce); err != nil {
		a.logger.Error("publish alternativeColorOff", "err", err)
	}
}

// onCardRead is the inline subscription handler for cardRead messages.
func (a *AccessService) onCardRead(_ string, payload []byte) {
	received := time.Now()

	var msg CardReadMsg
	if err := json.Unmarshal(payload, &msg); err != nil {
		a.metrics.InvalidMessage(topicCardRead)
		a.logger.Error("parse cardRead", "err", err)
		return
	}
	if len(msg.Cards) == 0 {
		a.metrics.InvalidMessage(topicCardRead)
		a.logger.Warn("cardRead with no cards", "id", msg.ID)
		return
	}
	for i := range msg.Cards {
		// Preserve the reader's separators and only uppercase the UID for the
		// database lookup and log records.
		msg.Cards[i].CardID = strings.ToUpper(msg.Cards[i].CardID)
	}

	// Decide whether this read is a pairing attempt or a normal access attempt.
	a.mu.Lock()
	pairing := a.pairing
	a.mu.Unlock()

	if pairing != nil {
		a.handlePairingRead(*pairing, msg)
	} else {
		a.handleAccessRead(msg, received)
	}

	// Cards paired before plaintext UIDs were stored only have a hash. Capture
	// the UID now so the controller localDB sync can add the card. This runs
	// after the reply so it never delays the open/deny decision.
	for _, sc := range msg.Cards {
		filled, err := a.store.BackfillCardPlainUID(sc.CardID)
		if err != nil {
			a.logger.Error("backfill card UID", "err", err)
		} else if filled {
			a.logger.Info("captured card UID for controller sync", "uid_prefix", cardUIDPrefix(sc.CardID))
		}
	}
}

// handleAccessRead runs the open/deny decision and then logs the read. The answer
// must not wait for a database write: if it is late, the controller decides from
// its localDB, which does not have people with time-limited access.
func (a *AccessService) handleAccessRead(msg CardReadMsg, receivedAt time.Time) {
	received := receivedAt.UTC()
	anyMatch := false
	var matchedUser *User
	var matchedCardUID string
	reads := make([]CardRead, 0, len(msg.Cards))

	for _, sc := range msg.Cards {
		card, user, err := a.store.CardOwner(sc.CardID)
		var uid *uint
		accepted := false
		if err == nil {
			// Log the owner even if the read is denied, so that the log shows
			// whose suspended card was tried.
			uid = &user.ID
			if !card.Suspended() {
				accepted, err = a.userHasDoorAccess(user, received)
				if err != nil {
					a.logger.Error("check scheduled access", "user", user.ID, "err", err)
					accepted = false
				}
			}
			if accepted {
				anyMatch = true
				matchedUser = user
				matchedCardUID = sc.CardID
			}
		} else if !errors.Is(err, ErrNotFound) {
			a.logger.Error("look up card owner", "err", err)
		}

		reads = append(reads, CardRead{
			CardUID:   sc.CardID,
			UserID:    uid,
			Accepted:  accepted,
			CreatedAt: received,
		})
	}

	if anyMatch {
		if err := a.publishDoorControl(DoorControlWithID(DoorOpen, msg.ID)); err != nil {
			a.logger.Error("publish open", "err", err)
		} else {
			// receivedAt and not received: UTC() drops the monotonic clock.
			a.metrics.CardReadAnswered(time.Since(receivedAt))
		}
		a.metrics.AccessEvent(SourceServer, true)
		a.logCardReads(reads)
		// Record the entry (the door opening) for the matched user.
		if matchedUser != nil {
			if err := a.store.CreateEntry(&Entry{
				UserID:    &matchedUser.ID,
				CardUID:   &matchedCardUID,
				CreatedAt: received,
			}); err != nil {
				a.logger.Error("log entry", "err", err)
			}
		}
		a.logger.Info("access granted", "readID", msg.ID, "user", matchedUser.ID)
		return
	}

	if err := a.publishDoorControl(DoorControlWithID(DoorDeny, msg.ID)); err != nil {
		a.logger.Error("publish deny", "err", err)
	} else {
		a.metrics.CardReadAnswered(time.Since(receivedAt))
	}
	a.metrics.AccessEvent(SourceServer, false)
	a.logCardReads(reads)
	a.logger.Info("access denied", "readID", msg.ID)
}

func (a *AccessService) logCardReads(reads []CardRead) {
	for i := range reads {
		if err := a.store.CreateCardRead(&reads[i]); err != nil {
			a.logger.Error("log cardRead", "err", err)
		}
	}
}

// onEntry queues an event that the controller already handled without the
// server: a card checked against its localDB, or an opening with the physical
// button. It never publishes a door command.
func (a *AccessService) onEntry(_ string, payload []byte) {
	received := time.Now().UTC()

	msg, err := ParseEntryMsg(payload)
	if err != nil {
		a.metrics.InvalidMessage(topicEntries)
		a.logger.Error("invalid entries message", "err", err)
		return
	}
	event := ReportedEvent{Type: msg.Type, Card: msg.Card, Accepted: msg.Accepted, At: received}
	if PlausibleEventTime(msg.Timestamp, received) {
		event.At = EventTime(msg.Timestamp, received)
		event.ControllerTime = true
	} else if msg.Timestamp != 0 {
		// The event did happen, so keep it, but a wrong time would hide it at
		// one end of the log.
		a.logger.Warn("entries message has an implausible time, using the time of receipt",
			"type", msg.Type, "timestamp", msg.Timestamp)
	}
	a.reported.Add(event)
}

// handlePairingRead assigns the first scanned card to the pairing user.
func (a *AccessService) handlePairingRead(session pairingSession, msg CardReadMsg) {
	userID := session.userID
	uid := msg.Cards[0].CardID

	// Tell the controller to do nothing with this read (no open, no deny, no
	// localDB lookup) — the user is assigning a card, not entering. Unlike open
	// and deny, ignore does not take the cardRead ID. Like them, it must not wait
	// for a database write.
	if err := a.publishDoorControl(DoorIgnore); err != nil {
		a.logger.Error("publish ignore", "err", err)
	}
	defer a.endPairing()

	if err := a.store.PairCard(userID, uid, session.byAdmin); err != nil {
		a.setResult(userID, a.pairingFailure(err))
		return
	}
	a.setResult(userID, PairingStatus{State: PairingPaired, Message: "Card paired successfully."})
	a.logger.Info("card paired", "user", userID, "uid_prefix", cardUIDPrefix(uid))
}

// endPairing clears the active session and its timer, then turns the reader
// color back to normal.
func (a *AccessService) endPairing() {
	a.mu.Lock()
	a.pairing = nil
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	a.mu.Unlock()
	a.publishColorOff()
}
