package main

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const entryCard = "aa:bb:cc:dd:00:00:00:00"

func (f *accessFixture) sendEntry(t *testing.T, json string) {
	t.Helper()
	if err := f.broker.PublishString(f.topics.Entries(), json, QoSExactlyOnce); err != nil {
		t.Fatalf("publish entries: %v", err)
	}
}

func TestReportedEntriesAreLogged(t *testing.T) {
	const owner = "u@example.com"
	happened := time.Date(2026, 3, 1, 12, 0, 0, 500_000_000, time.UTC)

	tests := []struct {
		name, payload           string
		source, email           string
		wantRead, wantEntry     bool
		wantAccepted, wantNoUID bool
	}{
		{name: "offline accepted", payload: `{"type":"offline","card":"aa:bb:cc:dd:00:00:00:00","accepted":true,"timestamp":1772366400.5}`,
			source: EntryOffline, email: owner, wantRead: true, wantAccepted: true, wantEntry: true},
		{name: "timeout accepted", payload: `{"type":"timeout","card":"aa:bb:cc:dd:00:00:00:00","accepted":true,"timestamp":1772366400.5}`,
			source: EntryTimeout, email: owner, wantRead: true, wantAccepted: true, wantEntry: true},
		{name: "offline rejected", payload: `{"type":"offline","card":"aa:bb:cc:dd:00:00:00:00","accepted":false,"timestamp":1772366400.5}`,
			source: EntryOffline, email: owner, wantRead: true},
		{name: "timeout rejected", payload: `{"type":"timeout","card":"11:22:33:44:00:00:00:00","accepted":false,"timestamp":1772366400.5}`,
			source: EntryTimeout, wantRead: true},
		{name: "accepted card unpaired since", payload: `{"type":"offline","card":"11:22:33:44:00:00:00:00","accepted":true,"timestamp":1772366400.5}`,
			source: EntryOffline, wantRead: true, wantAccepted: true, wantEntry: true},
		// The card of a manual opening is undefined, so even a paired one must
		// not attribute the opening to its owner.
		{name: "manual", payload: `{"type":"manual","card":"aa:bb:cc:dd:00:00:00:00","accepted":true,"timestamp":1772366400.5}`,
			source: EntryManual, wantEntry: true, wantNoUID: true},
		// The firmware sends accepted as a string and a zero card for the button.
		{name: "firmware offline accepted", payload: `{"type":"offline","card":"AA:BB:CC:DD:00:00:00:00","accepted":"true","timestamp":1772366400.500000}`,
			source: EntryOffline, email: owner, wantRead: true, wantAccepted: true, wantEntry: true},
		{name: "firmware timeout rejected", payload: `{"type":"timeout","card":"AA:BB:CC:DD:00:00:00:00","accepted":"false","timestamp":1772366400.500000}`,
			source: EntryTimeout, email: owner, wantRead: true},
		{name: "firmware manual", payload: `{"type":"manual","card":"00:00:00:00:00:00:00:00","accepted":"true","timestamp":1772366400.500000}`,
			source: EntryManual, wantEntry: true, wantNoUID: true},
		{name: "manual with a card of another type", payload: `{"type":"manual","card":123,"accepted":true,"timestamp":1772366400.5}`,
			source: EntryManual, wantEntry: true, wantNoUID: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newAccessFixture(t)
			seedCard(t, f.store, seedUser(t, f.store, owner, "pw", false).ID, entryCard, "")
			f.sendEntry(t, tt.payload)

			waitForCondition(t, func() bool {
				_, reads, _ := f.store.ListCardReads(logFilter{}, 10, 0)
				_, entries, _ := f.store.ListEntries(logFilter{}, 10, 0)
				return (reads == 1) == tt.wantRead && (entries == 1) == tt.wantEntry
			})
			reads, _, err := f.store.ListCardReads(logFilter{}, 10, 0)
			if err != nil {
				t.Fatalf("list card reads: %v", err)
			}
			for _, read := range reads {
				if read.Source != tt.source || read.Email != tt.email || read.Accepted != tt.wantAccepted || !read.CreatedAt.Equal(happened) {
					t.Errorf("card read = %+v", read)
				}
			}
			entries, _, err := f.store.ListEntries(logFilter{}, 10, 0)
			if err != nil {
				t.Fatalf("list entries: %v", err)
			}
			for _, entry := range entries {
				if entry.Source != tt.source || entry.Email != tt.email || (entry.CardUIDPrefix == nil) != tt.wantNoUID || !entry.CreatedAt.Equal(happened) {
					t.Errorf("entry = %+v", entry)
				}
			}
			if len(f.door) != 0 {
				t.Error("a reported event must not send a door command")
			}
		})
	}
}

func TestReportedEntryWithoutUsableTimestampUsesReceiveTime(t *testing.T) {
	future := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	for _, timestamp := range []string{"0", "-1", "37.2", "1772366400500", "1e300", future} {
		t.Run(timestamp, func(t *testing.T) {
			f := newAccessFixture(t)
			before := time.Now().UTC()
			f.sendEntry(t, `{"type":"manual","accepted":true,"timestamp":`+timestamp+`}`)
			waitForCondition(t, func() bool {
				entries, _, _ := f.store.ListEntries(logFilter{}, 10, 0)
				return len(entries) == 1 && !entries[0].CreatedAt.Before(before) && !entries[0].CreatedAt.After(time.Now())
			})
		})
	}
}

func TestRepeatedReportIsLoggedOnce(t *testing.T) {
	f := newAccessFixture(t)
	for range 2 {
		for _, payload := range []string{
			`{"type":"offline","card":"aa:bb","accepted":true,"timestamp":1772366400.5}`,
			`{"type":"offline","card":"cc:dd","accepted":true,"timestamp":1772366400.5}`,
			`{"type":"offline","card":"aa:bb","accepted":true,"timestamp":1772366401.5}`,
			`{"type":"manual","accepted":true,"timestamp":1772366400.5}`,
			// Without a time of their own, these may be different openings.
			`{"type":"manual","accepted":true,"timestamp":0}`,
		} {
			f.sendEntry(t, payload)
		}
	}
	f.access.Close()

	_, entries, err := f.store.ListEntries(logFilter{}, 10, 0)
	_, reads, readErr := f.store.ListCardReads(logFilter{}, 10, 0)
	if err != nil || readErr != nil || entries != 6 || reads != 3 {
		t.Errorf("entries = %d (%v), card reads = %d (%v); want 6 and 3", entries, err, reads, readErr)
	}
}

func TestCloseSavesQueuedReports(t *testing.T) {
	f := newAccessFixture(t)
	const count = eventBatchSize*2 + 10
	for range count {
		f.sendEntry(t, `{"type":"manual","accepted":true,"timestamp":0}`)
	}
	f.access.Close()
	f.sendEntry(t, `{"type":"manual","accepted":true,"timestamp":0}`) // still running when the broker closed

	if _, entries, err := f.store.ListEntries(logFilter{}, 10, 0); err != nil || entries != count+1 {
		t.Errorf("entries = %d (%v), want %d", entries, err, count+1)
	}
}

// A failed save must not leave half of an event behind, lose it, or hold up
// card reads.
func TestReportedEntryIsRetriedAsAWhole(t *testing.T) {
	f := newAccessFixture(t)
	exec := func(statement string) {
		t.Helper()
		if err := f.store.db.Exec(statement).Error; err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec("CREATE TRIGGER fail BEFORE INSERT ON entries BEGIN SELECT RAISE(ABORT, 'test'); END")
	f.sendEntry(t, `{"type":"offline","card":"aa:bb","accepted":true,"timestamp":1772366400}`)

	f.sendCardRead(t, `{"cards":[{"cardID":"11:22"}],"id":7,"timestamp":0}`)
	if got := waitFor(t, f.door); got != "deny 7" {
		t.Fatalf("doorControl = %q, want %q", got, "deny 7")
	}
	time.Sleep(200 * time.Millisecond) // let the first attempt fail
	if _, reads, err := f.store.ListCardReads(logFilter{}, 10, 0); err != nil || reads != 1 {
		t.Fatalf("card reads = %d (%v), want only the server's own", reads, err)
	}

	exec("DROP TRIGGER fail")
	f.access.Close() // skips the rest of the retry delay
	_, entries, err := f.store.ListEntries(logFilter{}, 10, 0)
	_, reads, readErr := f.store.ListCardReads(logFilter{}, 10, 0)
	if err != nil || readErr != nil || entries != 1 || reads != 2 {
		t.Errorf("entries = %d (%v), card reads = %d (%v); want 1 and 2", entries, err, reads, readErr)
	}
}

func TestInvalidReportedEntriesAreSkipped(t *testing.T) {
	f := newAccessFixture(t)
	for _, payload := range []string{
		``,
		`not json`,
		`{"type":"remote","card":"aa:bb","accepted":true,"timestamp":0}`,
		`{"card":"aa:bb","accepted":true,"timestamp":0}`,
		`{"type":"offline","accepted":true,"timestamp":0}`,
		`{"type":"offline","card":123,"accepted":true,"timestamp":0}`,
		`{"type":"offline","card":"aa:bb","timestamp":0}`,
		`{"type":"offline","card":"aa:bb","accepted":"maybe","timestamp":0}`,
	} {
		f.sendEntry(t, payload)
	}
	f.sendEntry(t, `{"type":"offline","card":"aa:bb","accepted":true,"timestamp":1772366400}`)

	waitForCondition(t, func() bool {
		_, entries, _ := f.store.ListEntries(logFilter{}, 10, 0)
		return entries > 0
	})
	_, entries, err := f.store.ListEntries(logFilter{}, 10, 0)
	_, reads, readErr := f.store.ListCardReads(logFilter{}, 10, 0)
	if err != nil || readErr != nil || entries != 1 || reads != 1 {
		t.Errorf("entries = %d (%v), card reads = %d (%v); want only the valid message", entries, err, reads, readErr)
	}
}

func TestLogsShowEventSource(t *testing.T) {
	f := newLogFixture(t)
	at := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	uid := "AA:11:22:33"
	clientID, client := uint(3), "Door app"
	for _, entry := range []*Entry{
		{Source: EntryManual, CreatedAt: at},
		{UserID: &f.bob.ID, APIClientID: &clientID, APIClient: &client, CreatedAt: at.Add(2 * time.Second)},
		{UserID: &f.alice.ID, CardUID: &uid, Source: EntryOffline, CreatedAt: at.Add(time.Second)},
	} {
		if err := f.store.CreateEntry(entry); err != nil {
			t.Fatalf("create entry: %v", err)
		}
	}
	if err := f.store.CreateCardRead(&CardRead{CardUID: uid, Source: EntryTimeout, CreatedAt: at}); err != nil {
		t.Fatalf("create card read: %v", err)
	}

	const since = "?from=2026-08-01T00:00&tz=UTC"
	for path, wants := range map[string][]string{
		entryLogPath:    {"<dd>Manual</dd>", "<i>button</i>", "<dd>Offline</dd>", "<i>remote, via Door app (#3)</i>"},
		cardReadLogPath: {"<dd>Timeout</dd>"},
	} {
		body := getBody(t, f.client, f.srv.URL+path+since)
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s is missing %q", path, want)
			}
		}
	}
	if got := joinRecords(f.export(t, entryExportPath+since)[1:]); got !=
		"2026-08-01T00:00:02Z,bob@example.com,,server,Door app,3\n2026-08-01T00:00:01Z,alice@example.com,AA,offline,,\n2026-08-01T00:00:00Z,,,manual,," {
		t.Errorf("entry export = %q", got)
	}
	if got := joinRecords(f.export(t, cardReadExportPath+since)[1:]); got != "2026-08-01T00:00:00Z,,AA,denied,timeout" {
		t.Errorf("card-read export = %q", got)
	}
}

// Databases created before reported events were logged require a user for every
// entry and have no source column.
func TestOpenStoreUpgradesEntryLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	open := func() *Store {
		store, err := OpenStore(path)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		return store
	}
	closeStore := func(store *Store) {
		db, err := store.db.DB()
		if err != nil {
			t.Fatalf("get sql DB: %v", err)
		}
		_ = db.Close()
	}

	store := open()
	user := seedUser(t, store, "u@example.com", "pw", false)
	for _, statement := range []string{
		"DROP TABLE entries",
		"CREATE TABLE `entries` (`id` integer PRIMARY KEY AUTOINCREMENT,`user_id` integer NOT NULL,`card_uid` text,`card_uid_prefix` text,`created_at` datetime)",
		"CREATE INDEX `idx_entries_user_id` ON `entries`(`user_id`)",
		"CREATE INDEX `idx_entries_card_uid` ON `entries`(`card_uid`)",
		"CREATE INDEX `idx_entries_created_at` ON `entries`(`created_at`)",
		"ALTER TABLE card_reads DROP COLUMN source",
		"INSERT INTO entries (id, user_id, card_uid, card_uid_prefix, created_at) VALUES (7, 1, 'hash', 'AA', '2026-03-01 12:00:00+00:00')",
		"INSERT INTO card_reads (card_uid, card_uid_prefix, accepted, created_at) VALUES ('hash', 'AA', 1, '2026-03-01 12:00:00+00:00')",
	} {
		if err := store.db.Exec(statement).Error; err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	closeStore(store)

	for range 2 { // the second start must leave the upgraded table alone
		store = open()
		entries, _, err := store.ListEntries(logFilter{}, 10, 0)
		if err != nil || len(entries) == 0 {
			t.Fatalf("list entries: %v, %v", entries, err)
		}
		old := entries[len(entries)-1]
		if old.ID != 7 || old.Email != user.Email || old.Source != SourceServer || old.CardUIDPrefix == nil || *old.CardUIDPrefix != "AA" {
			t.Errorf("old entry = %+v", old)
		}
		reads, _, err := store.ListCardReads(logFilter{}, 10, 0)
		if err != nil || len(reads) != 1 || reads[0].Source != SourceServer {
			t.Errorf("old card reads = %+v, %v", reads, err)
		}
		for _, index := range []string{"UserID", "CardUID", "CreatedAt"} {
			if !store.db.Migrator().HasIndex(&Entry{}, index) {
				t.Errorf("index on %s is missing", index)
			}
		}
		if err := store.CreateEntry(&Entry{Source: EntryManual, CreatedAt: time.Now().UTC()}); err != nil {
			t.Errorf("create entry without a user: %v", err)
		}
		closeStore(store)
	}
}
