package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

// accessFixture wires a store + broker + access service and captures messages
// published to the controller's doorControl and command topics.
type accessFixture struct {
	store   *Store
	broker  *Broker
	access  *AccessService
	topics  ControllerTopics
	metrics *Metrics
	door    chan string
	cmd     chan string
}

func newAccessFixture(t *testing.T) *accessFixture {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := newTestStore(t)
	broker := newTestBroker(t)
	topics := NewControllerTopics("TEST")
	metrics := NewMetrics("TEST", logger)
	if err := metrics.Start(broker, topics); err != nil {
		t.Fatalf("metrics.Start: %v", err)
	}
	access := NewAccessService(store, broker, topics, logger, metrics)
	// Tests receive the commands in the server itself, not as a connected client.
	access.controllerOnline = func() bool { return true }
	if err := access.Start(); err != nil {
		t.Fatalf("access.Start: %v", err)
	}
	t.Cleanup(access.Close)

	f := &accessFixture{
		store:   store,
		broker:  broker,
		access:  access,
		topics:  topics,
		metrics: metrics,
		door:    make(chan string, 8),
		cmd:     make(chan string, 8),
	}
	if err := broker.Subscribe(topics.DoorControl(), func(_ string, p []byte) { f.door <- string(p) }); err != nil {
		t.Fatalf("subscribe door: %v", err)
	}
	if err := broker.Subscribe(topics.Command(), func(_ string, p []byte) { f.cmd <- string(p) }); err != nil {
		t.Fatalf("subscribe cmd: %v", err)
	}
	return f
}

func (f *accessFixture) sendCardRead(t *testing.T, json string) {
	t.Helper()
	if err := f.broker.PublishString(f.topics.CardRead(), json, QoSExactlyOnce); err != nil {
		t.Fatalf("publish cardRead: %v", err)
	}
}

func waitFor(t *testing.T, ch chan string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for published message")
		return ""
	}
}

func TestAccessGrantedForActiveCard(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	seedCard(t, f.store, u.ID, "aa:bb:cc:dd:00:00:00:00", "mine")

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:dd:00:00:00:00"}],"id":777,"timestamp":0}`)

	if got := waitFor(t, f.door); got != "open 777" {
		t.Fatalf("doorControl = %q, want %q", got, "open 777")
	}

	// A CardRead (accepted) and an Entry should be logged.
	waitForCondition(t, func() bool {
		var reads, entries int64
		f.store.db.Model(&CardRead{}).Where("accepted = ?", true).Count(&reads)
		f.store.db.Model(&Entry{}).Count(&entries)
		return reads == 1 && entries == 1
	})

	var entry Entry
	if err := f.store.db.Where("user_id = ?", u.ID).First(&entry).Error; err != nil {
		t.Fatalf("load card entry: %v", err)
	}
	uid := "aa:bb:cc:dd:00:00:00:00"
	if entry.CardUID == nil || *entry.CardUID != hashCardUID(uid) {
		t.Fatalf("card entry CardUID = %v, want %q", entry.CardUID, hashCardUID(uid))
	}
	if entry.CardUIDPrefix == nil || *entry.CardUIDPrefix != cardUIDPrefix(uid) {
		t.Fatalf("card entry CardUIDPrefix = %v, want %q", entry.CardUIDPrefix, cardUIDPrefix(uid))
	}
}

func TestAccessDeniedForUnknownCard(t *testing.T) {
	f := newAccessFixture(t)

	f.sendCardRead(t, `{"cards":[{"cardID":"ff:ff:ff:ff"}],"id":5,"timestamp":0}`)

	if got := waitFor(t, f.door); got != "deny 5" {
		t.Fatalf("doorControl = %q, want %q", got, "deny 5")
	}
	waitForCondition(t, func() bool {
		var reads, entries int64
		f.store.db.Model(&CardRead{}).Where("accepted = ?", false).Count(&reads)
		f.store.db.Model(&Entry{}).Count(&entries)
		return reads == 1 && entries == 0
	})
}

// A slow disk must not delay the door, so the answer is sent before anything is
// written. The log still has the time at which the card was read.
func TestAccessAnswerIsSentBeforeLogging(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	seedCard(t, f.store, u.ID, "aa:bb:cc:03", "")

	count := func() (reads, entries int64) {
		f.store.db.Model(&CardRead{}).Count(&reads)
		f.store.db.Model(&Entry{}).Count(&entries)
		return reads, entries
	}
	// This runs while the answer is being published.
	var answeredAt time.Time
	var readsBefore, entriesBefore int64
	if err := f.broker.Subscribe(f.topics.DoorControl(), func(string, []byte) {
		answeredAt = time.Now()
		readsBefore, entriesBefore = count()
	}); err != nil {
		t.Fatalf("subscribe door: %v", err)
	}

	var wantReads, wantEntries int64
	for _, tc := range []struct {
		card, answer string
		entries      int64
	}{
		{"aa:bb:cc:03", "open 1", 1},
		{"ff:ff:ff:ff", "deny 1", 0},
	} {
		f.sendCardRead(t, `{"cards":[{"cardID":"`+tc.card+`"}],"id":1,"timestamp":0}`)
		if got := waitFor(t, f.door); got != tc.answer {
			t.Fatalf("doorControl = %q, want %q", got, tc.answer)
		}
		if readsBefore != wantReads || entriesBefore != wantEntries {
			t.Errorf("%s: logged %d reads and %d entries before the answer, want %d and %d",
				tc.answer, readsBefore, entriesBefore, wantReads, wantEntries)
		}
		wantReads++
		wantEntries += tc.entries
		if reads, entries := count(); reads != wantReads || entries != wantEntries {
			t.Errorf("%s: logged %d reads and %d entries, want %d and %d",
				tc.answer, reads, entries, wantReads, wantEntries)
		}
		var read CardRead
		if err := f.store.db.Last(&read).Error; err != nil {
			t.Fatalf("load card read: %v", err)
		}
		if read.CreatedAt.After(answeredAt) {
			t.Errorf("%s: read logged at %v, after the answer at %v", tc.answer, read.CreatedAt, answeredAt)
		}
	}
}

func TestSuspendedCardIsDeniedWithoutDeletingCardOrHistory(t *testing.T) {
	f := newAccessFixture(t)
	user := seedUser(t, f.store, "owner@example.com", "pw", false)
	card := seedCard(t, f.store, user.ID, "aa:bb:cc:99", "keychain")

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:99"}],"id":991,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "open 991" {
		t.Fatalf("initial doorControl = %q, want %q", got, "open 991")
	}
	if _, err := f.store.SetUserCardActive(user.ID, card.ID, false); err != nil {
		t.Fatalf("suspend card: %v", err)
	}

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:99"}],"id":992,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "deny 992" {
		t.Fatalf("suspended card doorControl = %q, want %q", got, "deny 992")
	}

	var reads []CardRead
	if err := f.store.db.Where("card_uid = ?", card.CardUID).Order("id ASC").Find(&reads).Error; err != nil {
		t.Fatalf("load card read history: %v", err)
	}
	if len(reads) != 2 || !reads[0].Accepted || reads[1].Accepted {
		t.Fatalf("card read history after suspension = %+v, want accepted then denied", reads)
	}

	// An admin suspension is denied and attributed the same way.
	if _, err := f.store.SetAdminUserCardActive(user.ID, card.ID, false); err != nil {
		t.Fatalf("admin suspend card: %v", err)
	}
	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:99"}],"id":993,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "deny 993" {
		t.Fatalf("admin-suspended card doorControl = %q, want %q", got, "deny 993")
	}
	views, total, err := f.store.ListCardReads(logFilter{}, 10, 0)
	if err != nil || total != 3 {
		t.Fatalf("list card reads: total = %d, err = %v", total, err)
	}
	for _, view := range views {
		if view.Email != user.Email {
			t.Errorf("read (accepted %v) logged for %q, want %q", view.Accepted, view.Email, user.Email)
		}
	}
	if _, entries, err := f.store.ListEntries(logFilter{}, 10, 0); err != nil || entries != 1 {
		t.Errorf("entries = %d, %v; denied reads should not add any", entries, err)
	}
	if _, err := f.store.SetAdminUserCardActive(user.ID, card.ID, true); err != nil {
		t.Fatalf("admin reactivate card: %v", err)
	}
	if _, err := f.store.SetUserCardActive(user.ID, card.ID, false); err != nil {
		t.Fatalf("suspend card again: %v", err)
	}
	cards, err := f.store.CardsByUser(user.ID)
	if err != nil || len(cards) != 1 || cards[0].Active || cards[0].AdminSuspended || cards[0].Label != "keychain" {
		t.Fatalf("card after suspension = %+v, err = %v", cards, err)
	}
}

func TestAccessDeniedForInactiveUser(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	seedCard(t, f.store, u.ID, "aa:bb:cc:01", "")
	if err := f.store.SetUserActive(u.ID, false); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:01"}],"id":9,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "deny 9" {
		t.Fatalf("doorControl = %q, want %q", got, "deny 9")
	}
	views, _, err := f.store.ListCardReads(logFilter{}, 10, 0)
	if err != nil || len(views) != 1 || views[0].Accepted || views[0].Email != u.Email {
		t.Errorf("read of a deactivated user's card = %+v, %v; want denied with the owner", views, err)
	}
}

func TestScheduledUserNeedsCurrentAccessGrant(t *testing.T) {
	f := newAccessFixture(t)
	allowed := seedUser(t, f.store, "allowed@example.com", "pw", false)
	denied := seedUser(t, f.store, "denied@example.com", "pw", false)
	seedCard(t, f.store, allowed.ID, "aa:bb:cc:10", "")
	seedCard(t, f.store, denied.ID, "aa:bb:cc:11", "")
	if err := f.store.SetUserPermanentAccess(allowed.ID, false); err != nil {
		t.Fatalf("make first user time-limited: %v", err)
	}
	if err := f.store.SetUserPermanentAccess(denied.ID, false); err != nil {
		t.Fatalf("make second user time-limited: %v", err)
	}
	now := time.Now().UTC()
	if _, err := f.store.CreateManualAccessGrant(allowed.ID, now.Add(-time.Minute), now.Add(time.Minute)); err != nil {
		t.Fatalf("create active window: %v", err)
	}

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:10"}],"id":110,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "open 110" {
		t.Fatalf("doorControl = %q, want %q", got, "open 110")
	}

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:11"}],"id":111,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "deny 111" {
		t.Fatalf("doorControl = %q, want %q", got, "deny 111")
	}
}

func TestTemporaryWindowDoesNotRemovePermanentAccess(t *testing.T) {
	f := newAccessFixture(t)
	user := seedUser(t, f.store, "permanent@example.com", "pw", false)
	seedCard(t, f.store, user.ID, "aa:bb:cc:12", "")
	now := time.Now().UTC()
	if _, err := f.store.CreateManualAccessGrant(user.ID, now.Add(-2*time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatalf("create expired window: %v", err)
	}

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:12"}],"id":112,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "open 112" {
		t.Fatalf("doorControl = %q, want %q", got, "open 112")
	}
}

func TestAccessUIDFormattingIsSignificant(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	seedCard(t, f.store, u.ID, "aa:bb:cc:dd", "")

	// Uppercasing is allowed, but removing separators is no longer equivalent.
	f.sendCardRead(t, `{"cards":[{"cardID":"AABBCCDD"}],"id":1,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "deny 1" {
		t.Fatalf("doorControl = %q, want %q", got, "deny 1")
	}
}

func TestAccessMultiCardAnyMatchOpens(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	seedCard(t, f.store, u.ID, "aa:bb:cc:02", "")

	// First card unknown, second is valid.
	f.sendCardRead(t, `{"cards":[{"cardID":"de:ad:be:ef"},{"cardID":"aa:bb:cc:02"}],"id":3,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "open 3" {
		t.Fatalf("doorControl = %q, want %q", got, "open 3")
	}
	// Both scanned cards get a CardRead row, and the accepted card is attached
	// to the resulting entry.
	waitForCondition(t, func() bool {
		var reads, entries int64
		f.store.db.Model(&CardRead{}).Count(&reads)
		f.store.db.Model(&Entry{}).Count(&entries)
		return reads == 2 && entries == 1
	})
	var entry Entry
	if err := f.store.db.Where("user_id = ?", u.ID).First(&entry).Error; err != nil {
		t.Fatalf("load multi-card entry: %v", err)
	}
	uid := "aa:bb:cc:02"
	if entry.CardUID == nil || *entry.CardUID != hashCardUID(uid) {
		t.Fatalf("multi-card entry CardUID = %v, want %q", entry.CardUID, hashCardUID(uid))
	}
	if entry.CardUIDPrefix == nil || *entry.CardUIDPrefix != cardUIDPrefix(uid) {
		t.Fatalf("multi-card entry CardUIDPrefix = %v, want %q", entry.CardUIDPrefix, cardUIDPrefix(uid))
	}
}

func TestRemoteOpenPublishesAndLogsEntry(t *testing.T) {
	f := newAccessFixture(t)
	user := seedUser(t, f.store, "remote@example.com", "pw", false)

	if err := f.access.OpenDoorForUser(user.ID, nil); err != nil {
		t.Fatalf("remote open: %v", err)
	}
	if got := waitFor(t, f.door); got != DoorOpen {
		t.Fatalf("doorControl = %q, want %q", got, DoorOpen)
	}

	waitForCondition(t, func() bool {
		var count int64
		f.store.db.Model(&Entry{}).Where("user_id = ?", user.ID).Count(&count)
		return count == 1
	})
	var entry Entry
	if err := f.store.db.Where("user_id = ?", user.ID).First(&entry).Error; err != nil {
		t.Fatalf("load remote entry: %v", err)
	}
	if entry.CardUID != nil {
		t.Fatalf("remote entry CardUID = %v, want nil", entry.CardUID)
	}
}

func TestRemoteOpenChecksCurrentAccessAndActiveUser(t *testing.T) {
	f := newAccessFixture(t)
	allowed := seedUser(t, f.store, "allowed-remote@example.com", "pw", false)
	denied := seedUser(t, f.store, "denied-remote@example.com", "pw", false)
	inactive := seedUser(t, f.store, "inactive-remote@example.com", "pw", false)
	for _, user := range []*User{allowed, denied} {
		if err := f.store.SetUserPermanentAccess(user.ID, false); err != nil {
			t.Fatalf("make user scheduled-only: %v", err)
		}
	}
	if err := f.store.SetUserActive(inactive.ID, false); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}

	now := time.Now().UTC()
	if _, err := f.store.CreateManualAccessGrant(allowed.ID, now.Add(-time.Minute), now.Add(time.Minute)); err != nil {
		t.Fatalf("create current grant: %v", err)
	}
	if _, err := f.store.CreateManualAccessGrant(denied.ID, now.Add(-2*time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatalf("create expired grant: %v", err)
	}

	if canOpen, err := f.access.CanOpenDoorAt(allowed.ID, now); err != nil || !canOpen {
		t.Fatalf("current grant access = %v, err = %v; want true", canOpen, err)
	}
	if canOpen, err := f.access.CanOpenDoorAt(denied.ID, now); err != nil || canOpen {
		t.Fatalf("expired grant access = %v, err = %v; want false", canOpen, err)
	}
	if canOpen, err := f.access.CanOpenDoorAt(inactive.ID, now); err != nil || canOpen {
		t.Fatalf("inactive user access = %v, err = %v; want false", canOpen, err)
	}

	if err := f.access.OpenDoorForUser(denied.ID, nil); !errors.Is(err, ErrDoorAccessDenied) {
		t.Fatalf("open expired grant error = %v, want ErrDoorAccessDenied", err)
	}
	if err := f.access.OpenDoorForUser(inactive.ID, nil); !errors.Is(err, ErrDoorAccessDenied) {
		t.Fatalf("open inactive user error = %v, want ErrDoorAccessDenied", err)
	}
	if got := len(f.door); got != 0 {
		t.Fatalf("denied remote opens published %d door commands", got)
	}

	if err := f.access.OpenDoorForUser(allowed.ID, nil); err != nil {
		t.Fatalf("open with current grant: %v", err)
	}
	if got := waitFor(t, f.door); got != DoorOpen {
		t.Fatalf("doorControl = %q, want %q", got, DoorOpen)
	}
}

func TestRemoteOpenIsRefusedWhileControllerIsOffline(t *testing.T) {
	f := newAccessFixture(t)
	f.access.controllerOnline = func() bool { return false }
	user := seedUser(t, f.store, "remote@example.com", "pw", false)

	if err := f.access.OpenDoorForUser(user.ID, nil); !errors.Is(err, ErrControllerOffline) {
		t.Fatalf("open error = %v, want ErrControllerOffline", err)
	}
	expectNothing(t, f.door)
	var entries int64
	if err := f.store.db.Model(&Entry{}).Count(&entries).Error; err != nil || entries != 0 {
		t.Errorf("entry count = %d, err = %v; want 0", entries, err)
	}
	wantSeries(t, scrape(t, f.metrics), map[string]string{
		`belepteto_access_events_total{controller="TEST",result="accepted",source="remote"}`: "0",
		`belepteto_access_events_total{controller="TEST",result="denied",source="remote"}`:   "0",
	})
}

// The other tests replace controllerOnline. This one uses the real check with a
// controller that connects over the network.
func TestRemoteOpenNeedsConnectedControllerWithHeartbeat(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	broker, err := NewBroker(logger, addr)
	if err != nil {
		t.Fatal(err)
	}
	topics := NewControllerTopics("TEST")
	metrics := NewMetrics("TEST", logger)
	now := time.Unix(1_800_000_000, 0)
	metrics.controller.now = func() time.Time { return now }
	if err := metrics.Start(broker, topics); err != nil {
		t.Fatal(err)
	}
	if err := broker.Start(); err != nil {
		t.Fatal(err)
	}
	defer broker.Close()
	store := newTestStore(t)
	access := NewAccessService(store, broker, topics, logger, metrics)
	user := seedUser(t, store, "remote@example.com", "pw", false)

	door := make(chan string, 8)
	refused := func(when string) {
		t.Helper()
		if err := access.OpenDoorForUser(user.ID, nil); !errors.Is(err, ErrControllerOffline) {
			t.Fatalf("%s: open error = %v, want ErrControllerOffline", when, err)
		}
		expectNothing(t, door)
	}
	opens := func(when string) {
		t.Helper()
		if err := access.OpenDoorForUser(user.ID, nil); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if got := waitFor(t, door); got != DoorOpen {
			t.Fatalf("%s: controller got %q, want %q", when, got, DoorOpen)
		}
	}

	publish(t, broker, topics.Heartbeat(), specHeartbeat)
	refused("heartbeat but no subscriber")

	client := paho.NewClient(paho.NewClientOptions().AddBroker("tcp://" + addr).SetClientID("controller"))
	if tok := client.Connect(); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
		t.Fatalf("connect: %v", tok.Error())
	}
	defer client.Disconnect(100)
	if tok := client.Subscribe(topics.DoorControl(), QoSExactlyOnce, func(_ paho.Client, m paho.Message) {
		door <- string(m.Payload())
	}); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
		t.Fatalf("subscribe: %v", tok.Error())
	}
	now = now.Add(heartbeatTimeout)
	opens("connected, heartbeat just recent enough")

	// A controller without power, or only a monitoring tool on the topic.
	now = now.Add(time.Second)
	refused("connected, heartbeat too old")
	publish(t, broker, topics.Heartbeat(), specHeartbeat)
	opens("heartbeat is back")

	client.Disconnect(100)
	waitForCondition(t, func() bool { return !broker.HasConnectedSubscriber(topics.DoorControl()) })
	refused("disconnected, heartbeat still recent")

	var entries int64
	if err := store.db.Model(&Entry{}).Count(&entries).Error; err != nil || entries != 2 {
		t.Errorf("entry count = %d, err = %v; want 2", entries, err)
	}
}

func TestRefusedRemoteOpenLogsAPIClient(t *testing.T) {
	f := newAccessFixture(t)
	f.access.controllerOnline = func() bool { return false }
	var logs bytes.Buffer
	f.access.logger = slog.New(slog.NewTextHandler(&logs, nil))
	user := seedUser(t, f.store, "remote@example.com", "pw", false)

	if err := f.access.OpenDoorForUser(user.ID, &APIClient{ID: 7, Name: "Door app"}); !errors.Is(err, ErrControllerOffline) {
		t.Fatalf("open error = %v, want ErrControllerOffline", err)
	}
	if got := logs.String(); !strings.Contains(got, `api_client_id=7 api_client="Door app"`) {
		t.Errorf("log = %q, want the API client", got)
	}
}

func TestPairingHappyPath(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)

	f.access.StartPairing(u.ID)
	if got := waitFor(t, f.cmd); got != CmdAlternativeColorOn {
		t.Fatalf("command = %q, want %q", got, CmdAlternativeColorOn)
	}
	if st := f.access.PairingStatusFor(u.ID); st.State != PairingWaiting {
		t.Fatalf("state = %q, want waiting", st.State)
	}

	// A card read now assigns the card to the user.
	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:dd:ee:ff:00:00"}],"id":55,"timestamp":0}`)

	// Controller is told to ignore (not open/deny).
	if got := waitFor(t, f.door); got != DoorIgnore {
		t.Fatalf("doorControl = %q, want %q", got, DoorIgnore)
	}
	// Color is turned back off.
	if got := waitFor(t, f.cmd); got != CmdAlternativeColorOff {
		t.Fatalf("command = %q, want %q", got, CmdAlternativeColorOff)
	}

	waitForCondition(t, func() bool {
		return f.access.PairingStatusFor(u.ID).State == PairingPaired
	})
	cards, _ := f.store.CardsByUser(u.ID)
	wantHash := hashCardUID("AA:BB:CC:DD:EE:FF:00:00")
	if len(cards) != 1 || cards[0].CardUID != wantHash || cards[0].CardUIDPrefix != "AA" {
		t.Fatalf("card not stored as a hash with a safe prefix: %+v", cards)
	}
	if cards[0].Label != "" {
		t.Errorf("paired card should have empty label, got %q", cards[0].Label)
	}
}

// As with access decisions, a slow disk must not delay the answer.
func TestPairingAnswerIsSentBeforeSavingCard(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)

	// This runs while the answer is being published.
	cardsBefore := -1
	if err := f.broker.Subscribe(f.topics.DoorControl(), func(string, []byte) {
		cards, _ := f.store.CardsByUser(u.ID)
		cardsBefore = len(cards)
	}); err != nil {
		t.Fatalf("subscribe door: %v", err)
	}

	f.access.StartPairing(u.ID)
	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:04"}],"id":1,"timestamp":0}`)
	if got := waitFor(t, f.door); got != DoorIgnore {
		t.Fatalf("doorControl = %q, want %q", got, DoorIgnore)
	}
	if cardsBefore != 0 {
		t.Errorf("%d cards saved before the answer, want 0", cardsBefore)
	}
	if cards, err := f.store.CardsByUser(u.ID); err != nil || len(cards) != 1 {
		t.Errorf("cards after pairing = %+v, %v; want one", cards, err)
	}
}

func TestPairingBusyRejectsSecondUser(t *testing.T) {
	f := newAccessFixture(t)
	u1 := seedUser(t, f.store, "a@example.com", "pw", false)
	u2 := seedUser(t, f.store, "b@example.com", "pw", false)

	f.access.StartPairing(u1.ID)
	waitFor(t, f.cmd) // consume alternativeColorOn

	f.access.StartPairing(u2.ID)
	if st := f.access.PairingStatusFor(u2.ID); st.State != PairingBusy {
		t.Fatalf("second user state = %q, want busy", st.State)
	}
	// First user's session is unaffected.
	if st := f.access.PairingStatusFor(u1.ID); st.State != PairingWaiting {
		t.Fatalf("first user state = %q, want waiting", st.State)
	}
}

func TestPairingStartedTwiceKeepsWaiting(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)

	f.access.StartPairing(u.ID)
	waitFor(t, f.cmd) // consume alternativeColorOn

	// Neither the user nor an administrator pairing for them is another user.
	f.access.StartPairing(u.ID)
	f.access.StartAdminPairing(u.ID)
	if st := f.access.PairingStatusFor(u.ID); st.State != PairingWaiting {
		t.Fatalf("state after starting again = %q, want waiting", st.State)
	}

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:dd:ee:ff:00:00"}],"id":56,"timestamp":0}`)
	waitForCondition(t, func() bool {
		return f.access.PairingStatusFor(u.ID).State == PairingPaired
	})
}

func TestPairingDuplicateCard(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	seedCard(t, f.store, u.ID, "aa:bb:cc:dd", "existing")

	f.access.StartPairing(u.ID)
	waitFor(t, f.cmd) // alternativeColorOn

	// Swipe the already-registered card with different casing, but the same
	// colon-separated formatting.
	f.sendCardRead(t, `{"cards":[{"cardID":"AA:BB:CC:DD"}],"id":8,"timestamp":0}`)
	if got := waitFor(t, f.door); got != DoorIgnore {
		t.Fatalf("doorControl = %q, want %q", got, DoorIgnore)
	}
	waitFor(t, f.cmd) // alternativeColorOff

	waitForCondition(t, func() bool {
		return f.access.PairingStatusFor(u.ID).State == PairingDuplicate
	})
	// No second card created.
	if cards, _ := f.store.CardsByUser(u.ID); len(cards) != 1 {
		t.Errorf("duplicate pairing should not create a card, have %d", len(cards))
	}
}

func TestPairingTimeout(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	f.access.timeout = 50 * time.Millisecond

	f.access.StartPairing(u.ID)
	if got := waitFor(t, f.cmd); got != CmdAlternativeColorOn {
		t.Fatalf("command = %q", got)
	}
	// No card read; wait for the timeout to fire alternativeColorOff.
	if got := waitFor(t, f.cmd); got != CmdAlternativeColorOff {
		t.Fatalf("command = %q, want %q", got, CmdAlternativeColorOff)
	}
	waitForCondition(t, func() bool {
		return f.access.PairingStatusFor(u.ID).State == PairingTimeout
	})
}

// The policy is checked when pairing starts and again when the card is scanned,
// since an administrator may change it in between.
func TestPairingFollowsCardPolicy(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)

	f.access.StartPairing(u.ID)
	waitFor(t, f.cmd) // alternativeColorOn
	blocked := defaultCardPolicy()
	blocked.Users.Pair = false
	setCardPolicy(t, f.store, blocked)
	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:01"}],"id":1,"timestamp":0}`)
	if got := waitFor(t, f.door); got != DoorIgnore {
		t.Fatalf("doorControl = %q, want %q", got, DoorIgnore)
	}
	waitFor(t, f.cmd) // alternativeColorOff
	if st := f.access.PairingStatusFor(u.ID); st.State != PairingDenied {
		t.Fatalf("state after the policy changed = %q, want denied", st.State)
	}

	// A denied start leaves the reader alone, so an admin can pair right after.
	f.access.StartPairing(u.ID)
	if st := f.access.PairingStatusFor(u.ID); st.State != PairingDenied {
		t.Fatalf("own pairing state = %q, want denied", st.State)
	}
	f.access.StartAdminPairing(u.ID)
	if got := waitFor(t, f.cmd); got != CmdAlternativeColorOn {
		t.Fatalf("command = %q, want %q", got, CmdAlternativeColorOn)
	}
	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:01"}],"id":2,"timestamp":0}`)
	waitForCondition(t, func() bool {
		return f.access.PairingStatusFor(u.ID).State == PairingPaired
	})
}

// waitForCondition polls fn until it returns true or a short deadline passes.
func waitForCondition(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met within deadline")
}
