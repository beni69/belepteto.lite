package main

import (
	"fmt"
	"net/http"
	"net/url"
	"time"
)

type apiEntry struct {
	ID          uint      `json:"id"`
	UserID      *uint     `json:"user_id"`
	Email       *string   `json:"email"`
	Method      string    `json:"method"`
	UIDPrefix   *string   `json:"uid_prefix"`
	Source      string    `json:"source"`
	APIClientID *uint     `json:"api_client_id"`
	APIClient   *string   `json:"api_client"`
	CreatedAt   time.Time `json:"created_at"`
}

type apiCardRead struct {
	ID        uint      `json:"id"`
	UserID    *uint     `json:"user_id"`
	Email     *string   `json:"email"`
	UIDPrefix string    `json:"uid_prefix"`
	Result    string    `json:"result"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

func presentEntry(row EntryView) apiEntry {
	view := apiEntry{
		ID:          row.ID,
		UserID:      row.UserID,
		Method:      "card",
		UIDPrefix:   row.CardUIDPrefix,
		Source:      row.Source,
		APIClientID: row.APIClientID,
		APIClient:   row.APIClient,
		CreatedAt:   row.CreatedAt.UTC(),
	}
	if row.UserID != nil {
		view.Email = &row.Email
	}
	switch {
	case row.Source == EntryManual:
		view.Method = "button"
	case row.CardUIDPrefix == nil:
		view.Method = "remote"
	}
	return view
}

func presentCardRead(row CardReadView) apiCardRead {
	view := apiCardRead{
		ID:        row.ID,
		UserID:    row.UserID,
		UIDPrefix: row.CardUIDPrefix,
		Result:    "denied",
		Source:    row.Source,
		CreatedAt: row.CreatedAt.UTC(),
	}
	if row.UserID != nil {
		view.Email = &row.Email
	}
	if row.Accepted {
		view.Result = "accepted"
	}
	return view
}

// apiLogFilter reads the log filters, or answers with the error. extra names the
// other query parameters that the endpoint accepts.
func apiLogFilter(w http.ResponseWriter, r *http.Request, extra ...string) (logFilter, url.Values, bool) {
	query, ok := apiQuery(w, r, append(extra, "user_id", "from", "until")...)
	if !ok {
		return logFilter{}, nil, false
	}
	var filter logFilter
	if query.Has("user_id") {
		id, err := parseID(query.Get("user_id"))
		if err != nil {
			writeInvalidRequest(w, "user_id must be a positive whole number")
			return logFilter{}, nil, false
		}
		filter.UserID = id
	}
	if query.Has("result") {
		if filter.Result, ok = apiChoice(w, query, "result", []string{"accepted", "denied"}); !ok {
			return logFilter{}, nil, false
		}
	}
	for _, bound := range []struct {
		name   string
		target *time.Time
	}{{"from", &filter.From}, {"until", &filter.Until}} {
		if !query.Has(bound.name) {
			continue
		}
		at, err := time.Parse(time.RFC3339, query.Get(bound.name))
		if err != nil || at.IsZero() {
			writeInvalidRequest(w, fmt.Sprintf("%s must be an RFC 3339 time with a time zone, for example 2026-03-03T12:00:00Z; write + as %%2B", bound.name))
			return logFilter{}, nil, false
		}
		*bound.target = at.UTC()
	}
	if !filter.validRange() {
		writeInvalidRequest(w, "until must be later than from")
		return logFilter{}, nil, false
	}
	return filter, query, true
}

func (s *server) handleAPIEntryLog(w http.ResponseWriter, r *http.Request) {
	filter, query, ok := apiLogFilter(w, r, "page", "per_page")
	if ok {
		serveAPILog(s, w, r, filter, query, s.store.ListEntries, presentEntry)
	}
}

func (s *server) handleAPICardReadLog(w http.ResponseWriter, r *http.Request) {
	filter, query, ok := apiLogFilter(w, r, "result", "page", "per_page")
	if ok {
		serveAPILog(s, w, r, filter, query, s.store.ListCardReads, presentCardRead)
	}
}

func serveAPILog[Row, T any](s *server, w http.ResponseWriter, r *http.Request, filter logFilter, query url.Values, list func(logFilter, int, int) ([]Row, int64, error), present func(Row) T) {
	page, ok := apiPageFrom(w, query)
	if !ok {
		return
	}
	rows, total, err := list(filter, page.size, page.offset())
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeAPIPage(w, rows, total, page, present)
}

func (s *server) handleAPIEntryExport(w http.ResponseWriter, r *http.Request) {
	if filter, _, ok := apiLogFilter(w, r); ok {
		if err := s.exportEntries(w, filter); err != nil {
			s.apiFail(w, r, err)
		}
	}
}

func (s *server) handleAPICardReadExport(w http.ResponseWriter, r *http.Request) {
	if filter, _, ok := apiLogFilter(w, r, "result"); ok {
		if err := s.exportCardReads(w, filter); err != nil {
			s.apiFail(w, r, err)
		}
	}
}
