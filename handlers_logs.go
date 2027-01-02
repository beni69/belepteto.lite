package main

import (
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	logPageSize        = 20
	logExportBatchSize = 500
)

// parsePage returns a 1-based page number from the query string, defaulting to 1.
func parsePage(r *http.Request) int {
	p, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || p < 1 {
		return 1
	}
	return p
}

// logFilterFromRequest reads the log filters from the query string. It also
// returns them as a canonical query, which the pager and the export link carry
// so that both keep the active filters. Invalid values are errors rather than
// ignored, because dropping one would silently widen an audit export. The error
// text is meant for the admin.
func logFilterFromRequest(r *http.Request, withResult bool) (logFilter, url.Values, error) {
	in := r.URL.Query()
	filter := logFilter{}
	query := url.Values{}

	if value := in.Get("user_id"); value != "" {
		id, err := strconv.ParseUint(value, 10, 63)
		if err != nil || id == 0 {
			return logFilter{}, nil, errors.New("Choose a valid person.")
		}
		filter.UserID = uint(id)
		query.Set("user_id", value)
	}

	if withResult {
		switch value := in.Get("result"); value {
		case "":
		case "accepted", "denied":
			filter.Result = value
			query.Set("result", value)
		default:
			return logFilter{}, nil, errors.New("Choose a valid result.")
		}
	}

	from, until := in.Get("from"), in.Get("until")
	if from == "" && until == "" {
		return filter, query, nil
	}

	// The page shows log times in the browser's time zone and sends that zone
	// along. Without one, times are in the server's zone.
	location := time.Local
	if zone := in.Get("tz"); zone != "" {
		var err error
		if location, err = time.LoadLocation(zone); err != nil {
			return logFilter{}, nil, errors.New("Unknown time zone.")
		}
		query.Set("tz", zone)
	}
	for _, bound := range []struct {
		name, value string
		target      *time.Time
	}{{"from", from, &filter.From}, {"until", until, &filter.Until}} {
		if bound.value == "" {
			continue
		}
		parsed, err := parseLogTime(bound.value, location)
		if err != nil {
			return logFilter{}, nil, errors.New("Enter a valid date and time.")
		}
		*bound.target = parsed
		query.Set(bound.name, bound.value)
	}
	if !filter.validRange() {
		return logFilter{}, nil, errors.New("The end time must be later than the start time.")
	}
	return filter, query, nil
}

// parseLogTime parses a datetime-local value, which has seconds only if they
// are not zero.
func parseLogTime(value string, location *time.Location) (time.Time, error) {
	parsed, err := time.ParseInLocation("2006-01-02T15:04", value, location)
	if err != nil {
		parsed, err = time.ParseInLocation("2006-01-02T15:04:05", value, location)
	}
	return parsed.UTC(), err
}

// logData holds the fields shared by both log fragments and their pager.
func logData(baseURL, exportURL, targetID string, page int, total int64, filter logFilter, query url.Values) map[string]any {
	totalPages := int((total + int64(logPageSize) - 1) / int64(logPageSize))
	if totalPages < 1 {
		totalPages = 1
	}
	prefix := ""
	if len(query) > 0 {
		prefix = query.Encode() + "&"
		exportURL += "?" + query.Encode()
	}
	return map[string]any{
		"BaseURL":    baseURL,
		"ExportURL":  exportURL,
		"TargetID":   targetID,
		"Filtered":   filter.active(),
		"Total":      total,
		"Page":       page,
		"TotalPages": totalPages,
		"HasPrev":    page > 1,
		"HasNext":    page < totalPages,
		"PrevQuery":  fmt.Sprintf("%spage=%d", prefix, page-1),
		"NextQuery":  fmt.Sprintf("%spage=%d", prefix, page+1),
	}
}

func (s *server) handleAdminEntryLog(w http.ResponseWriter, r *http.Request) {
	filter, query, err := logFilterFromRequest(r, false)
	if err != nil {
		s.renderLog(w, "entry-log", map[string]any{"Error": err.Error()})
		return
	}
	page := parsePage(r)
	rows, total, err := s.store.ListEntries(filter, logPageSize, (page-1)*logPageSize)
	if err != nil {
		s.logger.Error("list entries", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data := logData("/htmx/admin/logs/entries", "/admin/logs/entries.csv", "entry-log", page, total, filter, query)
	data["Rows"] = rows
	s.renderLog(w, "entry-log", data)
}

func (s *server) handleAdminCardReadLog(w http.ResponseWriter, r *http.Request) {
	filter, query, err := logFilterFromRequest(r, true)
	if err != nil {
		s.renderLog(w, "cardread-log", map[string]any{"Error": err.Error()})
		return
	}
	page := parsePage(r)
	rows, total, err := s.store.ListCardReads(filter, logPageSize, (page-1)*logPageSize)
	if err != nil {
		s.logger.Error("list card reads", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data := logData("/htmx/admin/logs/cardreads", "/admin/logs/cardreads.csv", "cardread-log", page, total, filter, query)
	data["Rows"] = rows
	s.renderLog(w, "cardread-log", data)
}

func (s *server) renderLog(w http.ResponseWriter, fragment string, data map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	if err := s.tmpl.Fragment(w, fragment, data); err != nil {
		s.logger.Error("render log", "fragment", fragment, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *server) handleAdminEntryExport(w http.ResponseWriter, r *http.Request) {
	filter, _, err := logFilterFromRequest(r, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.exportEntries(w, filter); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *server) exportEntries(w http.ResponseWriter, filter logFilter) error {
	header := []string{"timestamp_utc", "user", "card_uid_prefix", "source", "api_client", "api_client_id"}
	return s.exportLog(w, "entry-log.csv", header, func(beforeID uint) ([][]string, uint, error) {
		rows, err := s.store.EntriesBefore(filter, beforeID, logExportBatchSize)
		records := make([][]string, 0, len(rows))
		for _, row := range rows {
			prefix := ""
			if row.CardUIDPrefix != nil {
				prefix = *row.CardUIDPrefix
			}
			client, clientID := "", ""
			if row.APIClient != nil {
				client = *row.APIClient
			}
			if row.APIClientID != nil {
				clientID = strconv.FormatUint(uint64(*row.APIClientID), 10)
			}
			records = append(records, []string{csvTime(row.CreatedAt), csvText(row.Email), csvText(prefix), row.Source, csvText(client), clientID})
			beforeID = row.ID
		}
		return records, beforeID, err
	})
}

func (s *server) handleAdminCardReadExport(w http.ResponseWriter, r *http.Request) {
	filter, _, err := logFilterFromRequest(r, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.exportCardReads(w, filter); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *server) exportCardReads(w http.ResponseWriter, filter logFilter) error {
	header := []string{"timestamp_utc", "user", "card_uid_prefix", "result", "source"}
	return s.exportLog(w, "card-reads.csv", header, func(beforeID uint) ([][]string, uint, error) {
		rows, err := s.store.CardReadsBefore(filter, beforeID, logExportBatchSize)
		records := make([][]string, 0, len(rows))
		for _, row := range rows {
			result := "denied"
			if row.Accepted {
				result = "accepted"
			}
			records = append(records, []string{csvTime(row.CreatedAt), csvText(row.Email), csvText(row.CardUIDPrefix), result, row.Source})
			beforeID = row.ID
		}
		return records, beforeID, err
	})
}

// exportLog writes a CSV download batch by batch. nextBatch returns the records
// after the given row ID and the ID to continue from. An error means that nothing
// was written yet, so the caller can still answer with one.
func (s *server) exportLog(w http.ResponseWriter, filename string, header []string, nextBatch func(beforeID uint) ([][]string, uint, error)) error {
	records, lastID, err := nextBatch(0)
	if err != nil {
		s.logger.Error("export log", "file", filename, "err", err)
		return err
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Cache-Control", "no-store")

	out := csv.NewWriter(w)
	_ = out.Write(header)
	for {
		// WriteAll flushes and reports any earlier write error too.
		if err := out.WriteAll(records); err != nil {
			s.logger.Warn("log export interrupted", "file", filename, "err", err)
			return nil
		}
		if len(records) < logExportBatchSize {
			return nil
		}
		if records, lastID, err = nextBatch(lastID); err != nil {
			s.logger.Error("export log", "file", filename, "err", err)
			// The response has started, so break the connection: the download
			// must fail visibly instead of passing for a complete export.
			panic(http.ErrAbortHandler)
		}
	}
}

func csvTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// csvText keeps spreadsheet programs from running a value as a formula. Emails
// and card UIDs both originate outside the server.
func csvText(value string) string {
	if value != "" && strings.ContainsRune("=+-@\t\r", rune(value[0])) {
		return "'" + value
	}
	return value
}
