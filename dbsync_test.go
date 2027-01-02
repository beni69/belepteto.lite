package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

// dbSyncFixture wires a store, broker, and started DBSync, and captures every
// message published to the controller's dbControl topic.
type dbSyncFixture struct {
	store  *Store
	broker *Broker
	topics ControllerTopics
	dbsync *DBSync
	ctl    chan string
}

func newDBSyncFixture(t *testing.T) *dbSyncFixture {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := newTestStore(t)
	broker := newTestBroker(t)
	topics := NewControllerTopics("TEST")
	f := &dbSyncFixture{
		store:  store,
		broker: broker,
		topics: topics,
		ctl:    make(chan string, 64),
	}
	if err := broker.Subscribe(topics.DBControl(), func(_ string, p []byte) { f.ctl <- string(p) }); err != nil {
		t.Fatalf("subscribe dbControl: %v", err)
	}
	f.dbsync = NewDBSync(store, broker, topics, logger, NewMetrics("TEST", logger))
	if err := f.dbsync.Start(); err != nil {
		t.Fatalf("dbsync.Start: %v", err)
	}
	t.Cleanup(f.dbsync.Close)

	if got := waitFor(t, f.ctl); got != DBGet {
		t.Fatalf("startup dbControl = %q, want %q", got, DBGet)
	}
	return f
}

func (f *dbSyncFixture) push(t *testing.T, id uint64, index, count int, db ...string) {
	t.Helper()
	if db == nil {
		db = []string{}
	}
	payload := fmt.Sprintf(`{"id":%d,"segmentIndex":%d,"segmentCount":%d,"db":%s,"timestamp":0}`,
		id, index, count, jsonStrings(db))
	if err := f.broker.PublishString(f.topics.DBPush(), payload, QoSAtMostOnce); err != nil {
		t.Fatalf("publish dbPush: %v", err)
	}
}

func jsonStrings(ss []string) string {
	out := "["
	for i, s := range ss {
		if i > 0 {
			out += ","
		}
		out += fmt.Sprintf("%q", s)
	}
	return out + "]"
}

// collect reads n messages, then makes sure nothing else arrives.
func collect(t *testing.T, ch chan string, n int) []string {
	t.Helper()
	got := make([]string, 0, n)
	for i := 0; i < n; i++ {
		got = append(got, waitFor(t, ch))
	}
	expectNothing(t, ch)
	sort.Strings(got)
	return got
}

func expectNothing(t *testing.T, ch chan string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("unexpected published message %q", v)
	case <-time.After(300 * time.Millisecond):
	}
}

// waitForMessage skips unrelated messages (e.g. the startup `get`) until want
// arrives.
func waitForMessage(t *testing.T, ch chan string, want string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case v := <-ch:
			if v == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q", want)
		}
	}
}

func clearPlainUID(t *testing.T, store *Store, cardID uint) {
	t.Helper()
	if err := store.db.Model(&Card{}).Where("id = ?", cardID).Update("card_uid_plain", nil).Error; err != nil {
		t.Fatalf("clear plain UID: %v", err)
	}
}

func TestCreateCardStoresNormalizedPlainUID(t *testing.T) {
	store := newTestStore(t)
	u := seedUser(t, store, "u@example.com", "pw", false)
	card := seedCard(t, store, u.ID, "aa:bb:cc:dd:00:00:00:00", "")

	cards, err := store.CardsByUser(u.ID)
	if err != nil || len(cards) != 1 {
		t.Fatalf("CardsByUser = %+v, %v", cards, err)
	}
	if cards[0].CardUIDPlain == nil || *cards[0].CardUIDPlain != "AA:BB:CC:DD:00:00:00:00" {
		t.Fatalf("plain UID = %v, want uppercase UID", cards[0].CardUIDPlain)
	}
	if cards[0].CardUID != hashCardUID("AA:BB:CC:DD:00:00:00:00") || card.CardUID != cards[0].CardUID {
		t.Fatalf("hash = %q, want hash of normalized UID", cards[0].CardUID)
	}
}

func TestBackfillCardPlainUIDOnlyFillsMissing(t *testing.T) {
	store := newTestStore(t)
	u := seedUser(t, store, "u@example.com", "pw", false)
	card := seedCard(t, store, u.ID, "AA:BB:CC:DD:00:00:00:00", "")
	clearPlainUID(t, store, card.ID)

	filled, err := store.BackfillCardPlainUID("aa:bb:cc:dd:00:00:00:00")
	if err != nil || !filled {
		t.Fatalf("first backfill = %v, %v; want true", filled, err)
	}
	filled, err = store.BackfillCardPlainUID("aa:bb:cc:dd:00:00:00:00")
	if err != nil || filled {
		t.Fatalf("second backfill = %v, %v; want false", filled, err)
	}
	filled, err = store.BackfillCardPlainUID("11:22:33:44:00:00:00:00")
	if err != nil || filled {
		t.Fatalf("unknown card backfill = %v, %v; want false", filled, err)
	}

	uids, err := store.UserCardPlainUIDs(u.ID)
	if err != nil || len(uids) != 1 || uids[0] != "AA:BB:CC:DD:00:00:00:00" {
		t.Fatalf("UserCardPlainUIDs = %v, %v", uids, err)
	}
}

func TestControllerCardsOnlyPermanentlyAllowed(t *testing.T) {
	store := newTestStore(t)
	always := seedUser(t, store, "always@example.com", "pw", false)
	scheduled := seedUser(t, store, "scheduled@example.com", "pw", false)
	inactive := seedUser(t, store, "inactive@example.com", "pw", false)

	keep := seedCard(t, store, always.ID, "01:00:00:00:00:00:00:00", "")
	disabled := seedCard(t, store, always.ID, "02:00:00:00:00:00:00:00", "")
	seedCard(t, store, scheduled.ID, "03:00:00:00:00:00:00:00", "")
	seedCard(t, store, inactive.ID, "04:00:00:00:00:00:00:00", "")

	if err := store.db.Model(&Card{}).Where("id = ?", disabled.ID).Update("active", false).Error; err != nil {
		t.Fatalf("disable card: %v", err)
	}
	if err := store.SetUserPermanentAccess(scheduled.ID, false); err != nil {
		t.Fatalf("SetUserPermanentAccess: %v", err)
	}
	if err := store.SetUserActive(inactive.ID, false); err != nil {
		t.Fatalf("SetUserActive: %v", err)
	}

	cards, err := store.ControllerCards()
	if err != nil {
		t.Fatalf("ControllerCards: %v", err)
	}
	if len(cards) != 1 || cards[0].Hash != keep.CardUID || cards[0].UID == nil ||
		*cards[0].UID != "01:00:00:00:00:00:00:00" {
		t.Fatalf("ControllerCards = %+v, want only the active always-allowed card", cards)
	}
}

func TestDBSyncReconcilesSegmentedDump(t *testing.T) {
	f := newDBSyncFixture(t)
	always := seedUser(t, f.store, "always@example.com", "pw", false)
	scheduled := seedUser(t, f.store, "scheduled@example.com", "pw", false)
	if err := f.store.SetUserPermanentAccess(scheduled.ID, false); err != nil {
		t.Fatalf("SetUserPermanentAccess: %v", err)
	}

	seedCard(t, f.store, always.ID, "AA:00:00:00:00:00:00:00", "already on controller")
	seedCard(t, f.store, always.ID, "BB:00:00:00:00:00:00:00", "missing on controller")
	legacyPresent := seedCard(t, f.store, always.ID, "CC:00:00:00:00:00:00:00", "legacy, on controller")
	legacyMissing := seedCard(t, f.store, always.ID, "DD:00:00:00:00:00:00:00", "legacy, not on controller")
	clearPlainUID(t, f.store, legacyPresent.ID)
	clearPlainUID(t, f.store, legacyMissing.ID)
	seedCard(t, f.store, scheduled.ID, "EE:00:00:00:00:00:00:00", "time-limited")

	// Out of order, with a duplicate segment, and lowercase UIDs from the
	// controller that still match by hash.
	f.push(t, 99, 1, 2, "ee:00:00:00:00:00:00:00", "cc:00:00:00:00:00:00:00")
	f.push(t, 99, 1, 2, "ee:00:00:00:00:00:00:00", "cc:00:00:00:00:00:00:00")
	f.push(t, 99, 0, 2, "aa:00:00:00:00:00:00:00", "12:34:56:78:00:00:00:00")

	got := collect(t, f.ctl, 3)
	want := []string{
		"add BB:00:00:00:00:00:00:00",
		"delete 12:34:56:78:00:00:00:00",
		"delete ee:00:00:00:00:00:00:00",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("dbControl = %q, want %q", got, want)
	}
}

func TestDBSyncIgnoresIncompleteAndInvalidDumps(t *testing.T) {
	f := newDBSyncFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	seedCard(t, f.store, u.ID, "AA:00:00:00:00:00:00:00", "")

	f.push(t, 1, 0, 2, "12:34:56:78:00:00:00:00") // second segment never arrives
	f.push(t, 2, 3, 2)                            // index out of range
	f.push(t, 3, 0, 0)                            // no segments
	if err := f.broker.PublishString(f.topics.DBPush(), "not json", QoSAtMostOnce); err != nil {
		t.Fatalf("publish: %v", err)
	}
	expectNothing(t, f.ctl)

	// An empty single-segment dump means the controller has nothing: add all.
	f.push(t, 4, 0, 1)
	if got := collect(t, f.ctl, 1); got[0] != "add AA:00:00:00:00:00:00:00" {
		t.Fatalf("dbControl = %q", got)
	}
}

func TestNextDailyRun(t *testing.T) {
	budapest, err := time.LoadLocation("Europe/Budapest")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	cases := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"before today", time.Date(2026, 12, 17, 3, 59, 0, 0, budapest), time.Date(2026, 12, 17, 4, 0, 0, 0, budapest)},
		{"exactly now", time.Date(2026, 12, 17, 4, 0, 0, 0, budapest), time.Date(2026, 12, 18, 4, 0, 0, 0, budapest)},
		{"after today", time.Date(2026, 12, 17, 13, 0, 0, 0, budapest), time.Date(2026, 12, 18, 4, 0, 0, 0, budapest)},
		{"month end", time.Date(2026, 12, 31, 23, 0, 0, 0, budapest), time.Date(2027, 1, 1, 4, 0, 0, 0, budapest)},
		{"spring forward", time.Date(2026, 3, 28, 5, 0, 0, 0, budapest), time.Date(2026, 3, 29, 4, 0, 0, 0, budapest)},
	}
	for _, tc := range cases {
		got := nextDailyRun(tc.now, 4, 0)
		if !got.Equal(tc.want) {
			t.Errorf("%s: nextDailyRun(%v) = %v, want %v", tc.name, tc.now, got, tc.want)
		}
	}
	// The DST night is one hour shorter.
	spring := nextDailyRun(cases[4].now, 4, 0).Sub(cases[4].now)
	if spring != 22*time.Hour {
		t.Errorf("spring-forward wait = %v, want 22h", spring)
	}
}

func TestCardReadBackfillsPlainUID(t *testing.T) {
	f := newAccessFixture(t)
	u := seedUser(t, f.store, "u@example.com", "pw", false)
	card := seedCard(t, f.store, u.ID, "AA:BB:CC:DD:00:00:00:00", "")
	clearPlainUID(t, f.store, card.ID)

	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:dd:00:00:00:00"}],"id":5,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "open 5" {
		t.Fatalf("doorControl = %q", got)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		uids, err := f.store.UserCardPlainUIDs(u.ID)
		if err != nil {
			t.Fatalf("UserCardPlainUIDs: %v", err)
		}
		if len(uids) == 1 && uids[0] == "AA:BB:CC:DD:00:00:00:00" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("plain UID not backfilled, got %v", uids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func subscribeDBControl(t *testing.T, svc testServices) chan string {
	t.Helper()
	ch := make(chan string, 16)
	if err := svc.broker.Subscribe(svc.topics.DBControl(), func(_ string, p []byte) { ch <- string(p) }); err != nil {
		t.Fatalf("subscribe dbControl: %v", err)
	}
	return ch
}

func TestUnpairOwnCardRevokesOnController(t *testing.T) {
	srv, store, svc := authTestServerWithServices(t)
	ctl := subscribeDBControl(t, svc)
	u := seedUser(t, store, "u@example.com", "pw", false)
	card := seedCard(t, store, u.ID, "aa:bb:cc:01:00:00:00:00", "")
	client := login(t, srv, "u@example.com", "pw")

	req, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/htmx/cards/%d", srv.URL, card.ID), nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}
	waitForMessage(t, ctl, "delete AA:BB:CC:01:00:00:00:00")
}

func TestAdminUnpairRevokesOnController(t *testing.T) {
	srv, store, svc := authTestServerWithServices(t)
	ctl := subscribeDBControl(t, svc)
	seedUser(t, store, "admin@example.com", "pw", true)
	owner := seedUser(t, store, "owner@example.com", "pw", false)
	card := seedCard(t, store, owner.ID, "aa:bb:cc:02:00:00:00:00", "")
	admin := login(t, srv, "admin@example.com", "pw")

	req, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d", srv.URL, owner.ID, card.ID), nil)
	resp, err := admin.Do(req)
	if err != nil {
		t.Fatalf("unpair: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unpair status = %d", resp.StatusCode)
	}
	waitForMessage(t, ctl, "delete AA:BB:CC:02:00:00:00:00")
}

func TestSuspendingCardRevokesOnController(t *testing.T) {
	for _, by := range []string{"owner", "admin"} {
		t.Run(by, func(t *testing.T) {
			srv, store, svc := authTestServerWithServices(t)
			ctl := subscribeDBControl(t, svc)
			seedUser(t, store, "admin@example.com", "pw", true)
			owner := seedUser(t, store, "owner@example.com", "pw", false)
			card := seedCard(t, store, owner.ID, "aa:bb:cc:05:00:00:00:00", "")

			client := login(t, srv, by+"@example.com", "pw")
			cardURL := fmt.Sprintf("%s/htmx/cards/%d", srv.URL, card.ID)
			if by == "admin" {
				cardURL = fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d", srv.URL, owner.ID, card.ID)
			}
			post := func(action string) {
				t.Helper()
				resp, err := client.Post(cardURL+"/"+action, "", nil)
				if err != nil {
					t.Fatalf("%s: %v", action, err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("%s status = %d", action, resp.StatusCode)
				}
			}

			post("suspend")
			waitForMessage(t, ctl, "delete AA:BB:CC:05:00:00:00:00")
			if cards, err := store.ControllerCards(); err != nil || len(cards) != 0 {
				t.Fatalf("controller cards after suspension = %+v, err = %v", cards, err)
			}

			post("reactivate")
			expectNothing(t, ctl)
			if cards, err := store.ControllerCards(); err != nil || len(cards) != 1 {
				t.Fatalf("controller cards after reactivation = %+v, err = %v", cards, err)
			}
		})
	}
}

func TestLosingPermanentAccessRevokesOnController(t *testing.T) {
	for _, action := range []string{"deactivate", "scheduled-access"} {
		t.Run(action, func(t *testing.T) {
			srv, store, svc := authTestServerWithServices(t)
			ctl := subscribeDBControl(t, svc)
			seedUser(t, store, "admin@example.com", "pw", true)
			target := seedUser(t, store, "target@example.com", "pw", false)
			seedCard(t, store, target.ID, "aa:bb:cc:03:00:00:00:00", "")
			seedCard(t, store, target.ID, "aa:bb:cc:04:00:00:00:00", "")
			admin := login(t, srv, "admin@example.com", "pw")

			resp, err := admin.Post(fmt.Sprintf("%s/htmx/admin/users/%d/%s", srv.URL, target.ID, action), "", nil)
			if err != nil {
				t.Fatalf("post %s: %v", action, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s status = %d", action, resp.StatusCode)
			}
			waitForMessage(t, ctl, "delete AA:BB:CC:03:00:00:00:00")
			waitForMessage(t, ctl, "delete AA:BB:CC:04:00:00:00:00")
		})
	}
}

func TestFilterMatchesTopic(t *testing.T) {
	const topic = "controller/1619/dbControl"
	cases := []struct {
		filter string
		want   bool
	}{
		{"controller/1619/dbControl", true},
		{"controller/1619/+", true},
		{"controller/+/dbControl", true},
		{"controller/1619/#", true},
		{"controller/#", true},
		{"#", true},
		{"$share/group/controller/1619/dbControl", true},
		{"controller/1619/dbcontrol", false},
		{"controller/1619/doorControl", false},
		{"controller/1619", false},
		{"controller/1619/dbControl/extra", false},
		{"controller/+", false},
		{"controller/1620/#", false},
	}
	for _, tc := range cases {
		if got := filterMatchesTopic(tc.filter, topic); got != tc.want {
			t.Errorf("filterMatchesTopic(%q) = %v, want %v", tc.filter, got, tc.want)
		}
	}
	if filterMatchesTopic("#", "$SYS/info") {
		t.Error("# must not match $-prefixed topics")
	}
}

func connectTestClient(t *testing.T, addr, id string) paho.Client {
	t.Helper()
	opts := paho.NewClientOptions().
		AddBroker("tcp://" + addr).
		SetClientID(id).
		SetConnectTimeout(3 * time.Second)
	client := paho.NewClient(opts)
	if tok := client.Connect(); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
		t.Fatalf("connect %s: %v", id, tok.Error())
	}
	t.Cleanup(func() { client.Disconnect(100) })
	return client
}

func subscribeClient(t *testing.T, client paho.Client, filter string, handler paho.MessageHandler) {
	t.Helper()
	if tok := client.Subscribe(filter, QoSAtLeastOnce, handler); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
		t.Fatalf("subscribe %s: %v", filter, tok.Error())
	}
}

func TestControllerSubscribeTriggersReconcile(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	broker, err := NewBroker(logger, addr)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	if err := broker.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = broker.Close() })

	topics := NewControllerTopics("TEST")
	// Inline subscriptions see every command but don't count as the controller.
	sent := make(chan string, 16)
	if err := broker.Subscribe(topics.DBControl(), func(_ string, p []byte) { sent <- string(p) }); err != nil {
		t.Fatalf("subscribe dbControl: %v", err)
	}
	dbsync := NewDBSync(newTestStore(t), broker, topics, logger, NewMetrics("TEST", logger))
	dbsync.subscribeDelay = 100 * time.Millisecond
	if err := dbsync.Start(); err != nil {
		t.Fatalf("dbsync.Start: %v", err)
	}
	t.Cleanup(dbsync.Close)
	if got := waitFor(t, sent); got != DBGet {
		t.Fatalf("startup dbControl = %q", got)
	}

	controller := connectTestClient(t, addr, "test-controller")

	// Other topics don't trigger a reconcile.
	subscribeClient(t, controller, topics.DoorControl(), func(paho.Client, paho.Message) {})
	expectNothing(t, sent)

	// Subscribing to dbControl does, and the controller receives the `get`.
	received := make(chan string, 16)
	subscribeClient(t, controller, topics.DBControl(), func(_ paho.Client, m paho.Message) {
		received <- string(m.Payload())
	})
	if got := waitFor(t, sent); got != DBGet {
		t.Fatalf("dbControl after subscribe = %q, want %q", got, DBGet)
	}
	if got := waitFor(t, received); got != DBGet {
		t.Fatalf("controller received %q, want %q", got, DBGet)
	}
	expectNothing(t, sent)

	// A burst of matching subscriptions, including wildcards from a second
	// client, folds into one `get`.
	other := connectTestClient(t, addr, "test-controller-2")
	subscribeClient(t, other, "controller/TEST/#", func(paho.Client, paho.Message) {})
	subscribeClient(t, other, "controller/+/dbControl", func(paho.Client, paho.Message) {})
	if got := waitFor(t, sent); got != DBGet {
		t.Fatalf("dbControl after wildcard subscribe = %q, want %q", got, DBGet)
	}
	expectNothing(t, sent)
}
