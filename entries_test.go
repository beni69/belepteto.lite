package main

import (
	"path/filepath"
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

func TestReportedEntryWithoutTimestampUsesReceiveTime(t *testing.T) {
	f := newAccessFixture(t)
	before := time.Now().UTC()
	f.sendEntry(t, `{"type":"manual","accepted":true,"timestamp":0}`)
	waitForCondition(t, func() bool {
		entries, _, _ := f.store.ListEntries(logFilter{}, 10, 0)
		return len(entries) == 1 && !entries[0].CreatedAt.Before(before) && !entries[0].CreatedAt.After(time.Now())
	})
}

func TestInvalidReportedEntriesAreSkipped(t *testing.T) {
	f := newAccessFixture(t)
	for _, payload := range []string{
		``,
		`not json`,
		`{"type":"remote","card":"aa:bb","accepted":true,"timestamp":0}`,
		`{"card":"aa:bb","accepted":true,"timestamp":0}`,
		`{"type":"offline","accepted":true,"timestamp":0}`,
		`{"type":"manual","accepted":true,"timestamp":-1}`,
		`{"type":"manual","accepted":true,"timestamp":1e300}`,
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
	for _, entry := range []*Entry{
		{Source: EntryManual, CreatedAt: at},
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
		entryLogPath:    {"<dd>Manual</dd>", "<i>button</i>", "<dd>Offline</dd>"},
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
		"2026-08-01T00:00:01Z,alice@example.com,AA,offline\n2026-08-01T00:00:00Z,,,manual" {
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
