package main

import (
	"encoding/csv"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	entryLogPath       = "/htmx/admin/logs/entries"
	entryExportPath    = "/admin/logs/entries.csv"
	cardReadLogPath    = "/htmx/admin/logs/cardreads"
	cardReadExportPath = "/admin/logs/cardreads.csv"
)

// logFixture has one entry and one accepted read per user on each of three
// days at 12:00 UTC, plus a denied read of an unknown card on the last day.
type logFixture struct {
	srv        *httptest.Server
	store      *Store
	client     *http.Client
	alice, bob *User
}

func newLogFixture(t *testing.T) *logFixture {
	t.Helper()
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	f := &logFixture{
		srv:   srv,
		store: store,
		alice: seedUser(t, store, "alice@example.com", "pw", false),
		bob:   seedUser(t, store, "bob@example.com", "pw", false),
	}
	for day := 1; day <= 3; day++ {
		at := time.Date(2026, 3, day, 12, 0, 0, 0, time.UTC)
		f.addEntry(t, f.alice, "AA:11:22:33", at)
		f.addEntry(t, f.bob, "", at.Add(time.Minute))
		f.addRead(t, f.alice, "AA:11:22:33", true, at)
		f.addRead(t, f.bob, "BB:11:22:33", false, at.Add(time.Minute))
	}
	f.addRead(t, nil, "CC:11:22:33", false, time.Date(2026, 3, 3, 13, 0, 0, 0, time.UTC))
	f.client = login(t, srv, "admin@example.com", "pw")
	return f
}

func (f *logFixture) addEntry(t *testing.T, user *User, uid string, at time.Time) {
	t.Helper()
	entry := &Entry{UserID: &user.ID, CreatedAt: at}
	if uid != "" {
		entry.CardUID = &uid
	}
	if err := f.store.CreateEntry(entry); err != nil {
		t.Fatalf("create entry: %v", err)
	}
}

func (f *logFixture) addRead(t *testing.T, user *User, uid string, accepted bool, at time.Time) {
	t.Helper()
	read := &CardRead{CardUID: uid, Accepted: accepted, CreatedAt: at}
	if user != nil {
		read.UserID = &user.ID
	}
	if err := f.store.CreateCardRead(read); err != nil {
		t.Fatalf("create card read: %v", err)
	}
}

func (f *logFixture) export(t *testing.T, target string) [][]string {
	t.Helper()
	records, err := csv.NewReader(strings.NewReader(getBody(t, f.client, f.srv.URL+target))).ReadAll()
	if err != nil {
		t.Fatalf("parse CSV from %s: %v", target, err)
	}
	return records
}

func joinRecords(records [][]string) string {
	lines := make([]string, len(records))
	for i, record := range records {
		lines[i] = strings.Join(record, ",")
	}
	return strings.Join(lines, "\n")
}

var (
	rowTimePattern    = regexp.MustCompile(`<time datetime="([^"]+)"`)
	nextPagePattern   = regexp.MustCompile(`aria-label="Next page" hx-get="([^"]+)"`)
	exportLinkPattern = regexp.MustCompile(`<a href="([^"]+)"`)
)

func rowTimes(body string) []string {
	var times []string
	for _, match := range rowTimePattern.FindAllStringSubmatch(body, -1) {
		times = append(times, html.UnescapeString(match[1]))
	}
	return times
}

func TestLogFiltersApplyToPageAndExport(t *testing.T) {
	f := newLogFixture(t)
	alice := url.Values{"user_id": {stringID(f.alice.ID)}}
	bob := url.Values{"user_id": {stringID(f.bob.ID)}}

	tests := []struct {
		name         string
		page, export string
		query        url.Values
		want         []string // timestamps, newest first
	}{
		{"entries unfiltered", entryLogPath, entryExportPath, nil, []string{
			"2026-03-03T12:01:00Z", "2026-03-03T12:00:00Z", "2026-03-02T12:01:00Z",
			"2026-03-02T12:00:00Z", "2026-03-01T12:01:00Z", "2026-03-01T12:00:00Z"}},
		{"entries by user", entryLogPath, entryExportPath, alice, []string{
			"2026-03-03T12:00:00Z", "2026-03-02T12:00:00Z", "2026-03-01T12:00:00Z"}},
		{"range includes start and excludes end", entryLogPath, entryExportPath, url.Values{
			"from": {"2026-03-01T12:01"}, "until": {"2026-03-02T12:01"}, "tz": {"UTC"},
		}, []string{"2026-03-02T12:00:00Z", "2026-03-01T12:01:00Z"}},
		{"range uses the given time zone", entryLogPath, entryExportPath, url.Values{
			"from": {"2026-03-03T13:01"}, "tz": {"Europe/Budapest"},
		}, []string{"2026-03-03T12:01:00Z"}},
		{"only an end time with seconds", entryLogPath, entryExportPath, url.Values{
			"until": {"2026-03-01T12:00:30"}, "tz": {"UTC"},
		}, []string{"2026-03-01T12:00:00Z"}},
		{"entries by user and range", entryLogPath, entryExportPath, url.Values{
			"user_id": bob["user_id"], "from": {"2026-03-02T00:00"}, "until": {"2026-03-03T00:00"}, "tz": {"UTC"},
		}, []string{"2026-03-02T12:01:00Z"}},
		{"accepted reads", cardReadLogPath, cardReadExportPath, url.Values{"result": {"accepted"}}, []string{
			"2026-03-03T12:00:00Z", "2026-03-02T12:00:00Z", "2026-03-01T12:00:00Z"}},
		{"denied reads", cardReadLogPath, cardReadExportPath, url.Values{"result": {"denied"}}, []string{
			"2026-03-03T13:00:00Z", "2026-03-03T12:01:00Z", "2026-03-02T12:01:00Z", "2026-03-01T12:01:00Z"}},
		{"reads by user, result, and range", cardReadLogPath, cardReadExportPath, url.Values{
			"user_id": bob["user_id"], "result": {"denied"}, "from": {"2026-03-02T00:00"}, "tz": {"UTC"},
		}, []string{"2026-03-03T12:01:00Z", "2026-03-02T12:01:00Z"}},
		{"no matches", cardReadLogPath, cardReadExportPath, url.Values{
			"user_id": alice["user_id"], "result": {"denied"},
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := getBody(t, f.client, f.srv.URL+tt.page+"?"+tt.query.Encode())
			if got := rowTimes(body); strings.Join(got, " ") != strings.Join(tt.want, " ") {
				t.Errorf("page rows = %v, want %v", got, tt.want)
			}

			records := f.export(t, tt.export+"?"+tt.query.Encode())
			var exported []string
			for _, record := range records[1:] {
				exported = append(exported, record[0])
			}
			if strings.Join(exported, " ") != strings.Join(tt.want, " ") {
				t.Errorf("exported rows = %v, want %v", exported, tt.want)
			}

			if len(tt.want) == 0 {
				if !strings.Contains(body, "match these filters") {
					t.Error("empty filtered log should say that nothing matches the filters")
				}
				return
			}
			// The page's own export link must select the same rows.
			link := exportLinkPattern.FindStringSubmatch(body)
			if link == nil {
				t.Fatal("page has no export link")
			}
			if got := f.export(t, html.UnescapeString(link[1])); joinRecords(got) != joinRecords(records) {
				t.Errorf("export link %q returned different rows", link[1])
			}
		})
	}
}

func TestEmptyLogs(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	client := login(t, srv, "admin@example.com", "pw")

	for path, want := range map[string]string{
		entryLogPath:    "No entries yet.",
		cardReadLogPath: "No card reads yet.",
	} {
		if body := getBody(t, client, srv.URL+path); !strings.Contains(body, want) {
			t.Errorf("%s: missing %q", path, want)
		}
	}
	for path, want := range map[string]string{
		entryExportPath:    "timestamp_utc,user,card_uid_prefix,source,api_client,api_client_id\n",
		cardReadExportPath: "timestamp_utc,user,card_uid_prefix,result,source\n",
	} {
		if body := getBody(t, client, srv.URL+path); body != want {
			t.Errorf("%s = %q, want only the header %q", path, body, want)
		}
	}
}

func TestLogPagingKeepsFilters(t *testing.T) {
	f := newLogFixture(t)
	base := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	for i := range 45 {
		at := base.Add(time.Duration(i) * time.Minute)
		f.addEntry(t, f.alice, "AA:11:22:33", at)
		f.addEntry(t, f.bob, "", at)
		f.addRead(t, f.alice, "AA:11:22:33", false, at)
		f.addRead(t, f.alice, "AA:11:22:33", true, at)
	}

	filters := url.Values{
		"user_id": {stringID(f.alice.ID)},
		"from":    {"2026-04-01T10:00"},
		"tz":      {"Europe/Budapest"},
	}
	for _, path := range []string{entryLogPath, cardReadLogPath} {
		if path == cardReadLogPath {
			filters.Set("result", "denied")
		}
		target := path + "?" + filters.Encode()
		seen := map[string]bool{}
		for page := 1; page <= 3; page++ {
			body := getBody(t, f.client, f.srv.URL+target)
			if !strings.Contains(body, fmt.Sprintf("Page %d of 3", page)) {
				t.Fatalf("%s: expected page %d of 3", target, page)
			}
			for _, at := range rowTimes(body) {
				seen[at] = true
			}
			next := nextPagePattern.FindStringSubmatch(body)
			if (next != nil) != (page < 3) {
				t.Fatalf("%s: next page link = %v", target, next)
			}
			if next != nil {
				target = html.UnescapeString(next[1])
			}
		}
		if len(seen) != 45 {
			t.Errorf("%s: paged through %d distinct rows, want 45", path, len(seen))
		}
	}
}

func TestLogExportContent(t *testing.T) {
	f := newLogFixture(t)
	resp, err := f.client.Get(f.srv.URL + cardReadExportPath + "?from=2026-03-03T00:00&tz=UTC")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	want := "timestamp_utc,user,card_uid_prefix,result,source\n" +
		"2026-03-03T13:00:00Z,,CC,denied,server\n" +
		"2026-03-03T12:01:00Z,bob@example.com,BB,denied,server\n" +
		"2026-03-03T12:00:00Z,alice@example.com,AA,accepted,server\n"
	if string(body) != want {
		t.Errorf("card-read export:\n%s\nwant:\n%s", body, want)
	}
	for header, value := range map[string]string{
		"Content-Type":        "text/csv; charset=utf-8",
		"Content-Disposition": `attachment; filename="card-reads.csv"`,
		"Cache-Control":       "no-store",
	} {
		if got := resp.Header.Get(header); got != value {
			t.Errorf("%s = %q, want %q", header, got, value)
		}
	}

	// Remote opens have no card.
	want = "timestamp_utc,user,card_uid_prefix,source,api_client,api_client_id\n" +
		"2026-03-03T12:01:00Z,bob@example.com,,server,,\n" +
		"2026-03-03T12:00:00Z,alice@example.com,AA,server,,\n"
	if got := getBody(t, f.client, f.srv.URL+entryExportPath+"?from=2026-03-03T00:00&tz=UTC"); got != want {
		t.Errorf("entry export:\n%s\nwant:\n%s", got, want)
	}
}

func TestLogExportCoversAllBatches(t *testing.T) {
	f := newLogFixture(t)
	const extra = 2*logExportBatchSize - 3 // with the 3 fixture rows, exactly two full batches
	reads := make([]CardRead, extra)
	entries := make([]Entry, extra)
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := range extra {
		at := base.Add(time.Duration(i) * time.Second)
		reads[i] = CardRead{CardUID: "hash", CardUIDPrefix: "AA", UserID: &f.alice.ID, Accepted: true, CreatedAt: at}
		entries[i] = Entry{UserID: &f.alice.ID, CreatedAt: at}
	}
	if err := f.store.db.CreateInBatches(reads, 100).Error; err != nil {
		t.Fatalf("seed reads: %v", err)
	}
	if err := f.store.db.CreateInBatches(entries, 100).Error; err != nil {
		t.Fatalf("seed entries: %v", err)
	}

	for _, target := range []string{
		cardReadExportPath + "?result=accepted",
		entryExportPath + "?user_id=" + stringID(f.alice.ID),
	} {
		records := f.export(t, target)[1:]
		seen := map[string]bool{}
		for _, record := range records {
			seen[record[0]] = true
		}
		if len(records) != extra+3 || len(seen) != extra+3 {
			t.Errorf("%s: %d rows, %d distinct, want %d", target, len(records), len(seen), extra+3)
		}
	}
}

// Rows can be recorded out of time order. The export must still match the page,
// including across batches and for rows with equal timestamps.
func TestLogExportOrderMatchesPage(t *testing.T) {
	f := newLogFixture(t)
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	for _, minute := range []int{3, 1, 4, 1, 5, 2, 1} {
		at := base.Add(time.Duration(minute)*time.Minute + 500*time.Millisecond)
		f.addEntry(t, f.alice, "", at)
		f.addRead(t, f.alice, "AA:11:22:33", true, at)
	}

	entries, total, err := f.store.ListEntries(logFilter{}, 100, 0)
	if err != nil {
		t.Fatalf("list entries: %v", err)
	}
	reads, readTotal, err := f.store.ListCardReads(logFilter{}, 100, 0)
	if err != nil {
		t.Fatalf("list card reads: %v", err)
	}
	var want, got []uint
	for _, row := range entries {
		want = append(want, row.ID)
	}
	for last := uint(0); len(got) <= int(total); {
		rows, err := f.store.EntriesBefore(logFilter{}, last, 2)
		if err != nil {
			t.Fatalf("entries before %d: %v", last, err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			got = append(got, row.ID)
			last = row.ID
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("exported entries = %v, want %v", got, want)
	}

	want, got = nil, nil
	for _, row := range reads {
		want = append(want, row.ID)
	}
	for last := uint(0); len(got) <= int(readTotal); {
		rows, err := f.store.CardReadsBefore(logFilter{}, last, 2)
		if err != nil {
			t.Fatalf("card reads before %d: %v", last, err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			got = append(got, row.ID)
			last = row.ID
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("exported card reads = %v, want %v", got, want)
	}
}

func TestLogExportNeutralizesFormulas(t *testing.T) {
	f := newLogFixture(t)
	user := seedUser(t, f.store, "=cmd()@example.com", "pw", false)
	f.addRead(t, user, "@x:yy", true, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	records := f.export(t, cardReadExportPath+"?user_id="+stringID(user.ID))
	if got := joinRecords(records[1:]); got != "2026-06-01T00:00:00Z,'=cmd()@example.com,'@X,accepted,server" {
		t.Errorf("exported row = %q", got)
	}
}

func TestInvalidLogFiltersAreRejected(t *testing.T) {
	f := newLogFixture(t)
	for query, message := range map[string]string{
		"user_id=abc":                           "Choose a valid person.",
		"user_id=0":                             "Choose a valid person.",
		"result=maybe":                          "Choose a valid result.",
		"from=yesterday":                        "Enter a valid date and time.",
		"from=2026-03-01T00:00&tz=Nowhere/City": "Unknown time zone.",
		"from=2026-03-02T00:00&until=2026-03-02T00:00": "The end time must be later than the start time.",
		"from=2026-03-02T00:00&until=2026-03-01T00:00": "The end time must be later than the start time.",
	} {
		body := getBody(t, f.client, f.srv.URL+cardReadLogPath+"?"+query)
		if !strings.Contains(body, message) || len(rowTimes(body)) != 0 {
			t.Errorf("%s: expected only the error %q", query, message)
		}
		status, _ := send(t, f.client, http.MethodGet, f.srv.URL+cardReadExportPath+"?"+query, nil)
		if status != http.StatusBadRequest {
			t.Errorf("export %s: status = %d, want 400", query, status)
		}
	}
}

func TestAdminPageHasLogFilters(t *testing.T) {
	f := newLogFixture(t)
	if err := f.store.SetUserActive(f.bob.ID, false); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	body := getBody(t, f.client, f.srv.URL+"/admin")
	for _, want := range []string{
		`id="entry-log-filters"`,
		`id="cardread-log-filters"`,
		`<option value="` + stringID(f.bob.ID) + `">bob@example.com (deactivated)</option>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("admin page is missing %q", want)
		}
	}
}
