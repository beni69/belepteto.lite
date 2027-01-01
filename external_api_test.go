package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func externalAPITestServer(t *testing.T, token string) (*httptest.Server, *Store) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tmpl, err := LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	store := newTestStore(t)
	svc := newTestServices(t, store)
	srv := httptest.NewServer(newRouter(logger, tmpl, store, svc.access, svc.dbsync, token, nil, true, nil))
	t.Cleanup(srv.Close)
	return srv, store
}

func externalAPIRequest(t *testing.T, method, target, token string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, target, err)
	}
	return resp
}

func TestLoadConfigReadsExternalAPIAccessToken(t *testing.T) {
	t.Setenv("EXTERNAL_API_ACCESS_TOKEN", "configured-secret")
	if got := loadConfig().externalAPIAccessToken; got != "configured-secret" {
		t.Fatalf("external API token = %q, want configured value", got)
	}
}

func TestExternalAPIRequiresConfiguredBearerToken(t *testing.T) {
	srv, _ := externalAPITestServer(t, "correct-secret")
	for _, token := range []string{"", "wrong-secret"} {
		resp := externalAPIRequest(t, http.MethodGet, srv.URL+"/api/v1/access-grant-sets?source=x&scope_ref=y", token, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("token %q: status = %d, want 401", token, resp.StatusCode)
		}
	}

	disabled, _ := externalAPITestServer(t, "")
	resp := externalAPIRequest(t, http.MethodGet, disabled.URL+"/api/v1/access-grant-sets?source=x&scope_ref=y", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("disabled API status = %d, want 503", resp.StatusCode)
	}
}

func TestExternalAPIReconcilesVersionedAccessSnapshot(t *testing.T) {
	const token = "test-token"
	srv, store := externalAPITestServer(t, token)
	user := seedUser(t, store, "person@example.com", "pw", false)

	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	end := start.Add(time.Hour)
	req := ExternalAccessGrantSetRequest{
		Source:   "booking-system",
		ScopeRef: "opaque-scope-123",
		Revision: 1,
		Grants: []ExternalAccessGrant{{
			ExternalRef: "registration-1",
			Email:       " PERSON@Example.com ",
			ValidFrom:   start,
			ValidUntil:  end,
		}},
	}
	postSnapshot := func(request ExternalAccessGrantSetRequest) (*http.Response, ExternalAccessGrantSetResult) {
		t.Helper()
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		resp := externalAPIRequest(t, http.MethodPut, srv.URL+"/api/v1/access-grant-sets", token, strings.NewReader(string(body)))
		var result ExternalAccessGrantSetResult
		if resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
				resp.Body.Close()
				t.Fatalf("decode response: %v", err)
			}
		}
		return resp, result
	}

	resp, result := postSnapshot(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first snapshot status = %d, want 200", resp.StatusCode)
	}
	if !result.Applied || !result.RevisionAdvanced || result.GrantCount != 1 || len(result.UsersWithAlwaysAccess) != 1 || result.UsersWithAlwaysAccess[0] != user.Email {
		t.Fatalf("unexpected first result: %+v", result)
	}
	reloaded, err := store.UserByID(user.ID)
	if err != nil {
		t.Fatalf("reload user after external sync: %v", err)
	}
	if !reloaded.PermanentAccess {
		t.Fatal("external API must not change permanent access")
	}
	if exists, err := store.HasActiveAccessGrant(user.ID, time.Now().UTC()); err != nil || !exists {
		t.Fatalf("active grant = %v, err = %v; want true", exists, err)
	}

	// Replaying an identical revision is safe and reconciles without advancing
	// the revision.
	resp, result = postSnapshot(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !result.Applied || result.RevisionAdvanced {
		t.Fatalf("retry status/result = %d/%+v, want 200 and no revision advance", resp.StatusCode, result)
	}
	var storedGrant AccessGrant
	if err := store.db.Where("external_ref = ?", "registration-1").First(&storedGrant).Error; err != nil {
		t.Fatalf("load grant before drift test: %v", err)
	}
	if err := store.RevokeAccessGrant(storedGrant.ID, time.Now().UTC()); err != nil {
		t.Fatalf("simulate local drift: %v", err)
	}
	resp, result = postSnapshot(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !result.Applied || result.RevisionAdvanced {
		t.Fatalf("same-revision reconciliation status/result = %d/%+v", resp.StatusCode, result)
	}
	if exists, err := store.HasActiveAccessGrant(user.ID, time.Now().UTC()); err != nil || !exists {
		t.Fatalf("same-revision reconciliation restored grant = %v, err = %v", exists, err)
	}

	// A full, newer snapshot with no entries revokes the prior external grant.
	request := req
	request.Revision = 2
	request.Grants = []ExternalAccessGrant{}
	resp, result = postSnapshot(request)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !result.Applied || !result.RevisionAdvanced || result.GrantCount != 0 {
		t.Fatalf("empty snapshot status/result = %d/%+v", resp.StatusCode, result)
	}
	if exists, err := store.HasActiveAccessGrant(user.ID, time.Now().UTC()); err != nil || exists {
		t.Fatalf("grant after reconciliation = %v, err = %v; want false", exists, err)
	}

	// A delayed earlier update cannot restore the revoked entry.
	resp, _ = postSnapshot(req)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "stale_revision") {
		t.Fatalf("stale snapshot status/body = %d/%s", resp.StatusCode, body)
	}

	query := url.Values{"source": {req.Source}, "scope_ref": {req.ScopeRef}}
	resp = externalAPIRequest(t, http.MethodGet, srv.URL+"/api/v1/access-grant-sets?"+query.Encode(), token, nil)
	defer resp.Body.Close()
	var state ExternalAccessGrantSetState
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if resp.StatusCode != http.StatusOK || state.Revision != 2 || len(state.Grants) != 0 {
		t.Fatalf("unexpected state response: status=%d state=%+v", resp.StatusCode, state)
	}
}

func TestExternalAPIReconcilesRecurringAccessSchedules(t *testing.T) {
	const token = "test-token"
	srv, store := externalAPITestServer(t, token)
	user := seedUser(t, store, "recurring@example.com", "pw", false)
	checkAt := time.Now().UTC().Truncate(time.Hour)

	req := ExternalAccessGrantSetRequest{
		Source:   "booking-system",
		ScopeRef: "weekly-access-list",
		Revision: 1,
		Grants:   []ExternalAccessGrant{},
		RecurringSchedules: []ExternalRecurringAccessSchedule{{
			ExternalRef: "weekly-registration-1",
			Email:       user.Email,
			DaysOfWeek:  []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"},
			StartTime:   "00:00",
			EndTime:     "23:59",
			FromDate:    checkAt.AddDate(0, 0, -1).Format(recurringDateLayout),
			ToDate:      checkAt.AddDate(0, 0, 1).Format(recurringDateLayout),
			TimeZone:    "UTC",
		}},
	}
	postSnapshot := func(request ExternalAccessGrantSetRequest) (*http.Response, ExternalAccessGrantSetResult) {
		t.Helper()
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		resp := externalAPIRequest(t, http.MethodPut, srv.URL+"/api/v1/access-grant-sets", token, strings.NewReader(string(body)))
		var result ExternalAccessGrantSetResult
		if resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
				resp.Body.Close()
				t.Fatalf("decode response: %v", err)
			}
		}
		return resp, result
	}

	resp, result := postSnapshot(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || result.RecurringScheduleCount != 1 || !result.RevisionAdvanced {
		t.Fatalf("first recurring snapshot status/result = %d/%+v", resp.StatusCode, result)
	}
	if got, err := store.HasActiveAccessGrant(user.ID, checkAt); err != nil || !got {
		t.Fatalf("recurring access = %v, err = %v; want true", got, err)
	}

	// An exact retry is idempotent and can repair local revocation drift.
	resp, result = postSnapshot(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !result.Applied || result.RevisionAdvanced {
		t.Fatalf("retry status/result = %d/%+v", resp.StatusCode, result)
	}
	var stored RecurringAccessSchedule
	if err := store.db.Where("external_ref = ?", "weekly-registration-1").First(&stored).Error; err != nil {
		t.Fatalf("load recurring schedule: %v", err)
	}
	if err := store.RevokeRecurringAccessSchedule(stored.ID, checkAt); err != nil {
		t.Fatalf("simulate local schedule drift: %v", err)
	}
	resp, result = postSnapshot(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !result.Applied || result.RevisionAdvanced {
		t.Fatalf("same-revision reconciliation status/result = %d/%+v", resp.StatusCode, result)
	}
	if got, err := store.HasActiveAccessGrant(user.ID, checkAt); err != nil || !got {
		t.Fatalf("same-revision retry did not restore recurring access: %v, err = %v", got, err)
	}

	query := url.Values{"source": {req.Source}, "scope_ref": {req.ScopeRef}}
	resp = externalAPIRequest(t, http.MethodGet, srv.URL+"/api/v1/access-grant-sets?"+query.Encode(), token, nil)
	var state ExternalAccessGrantSetState
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		resp.Body.Close()
		t.Fatalf("decode recurring state: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || state.Revision != 1 || len(state.RecurringSchedules) != 1 {
		t.Fatalf("unexpected recurring state: status=%d state=%+v", resp.StatusCode, state)
	}
	if state.RecurringSchedules[0].ExternalRef != "weekly-registration-1" || state.RecurringSchedules[0].Email != user.Email || state.RecurringSchedules[0].TimeZone != "UTC" {
		t.Fatalf("unexpected recurring schedule state: %+v", state.RecurringSchedules[0])
	}

	// A newer revision updates the schedule identified by the same external_ref.
	update := req
	update.Revision = 2
	update.RecurringSchedules = append([]ExternalRecurringAccessSchedule(nil), req.RecurringSchedules...)
	update.RecurringSchedules[0].StartTime = "01:00"
	resp, result = postSnapshot(update)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !result.RevisionAdvanced || result.RecurringScheduleCount != 1 {
		t.Fatalf("updated recurring snapshot status/result = %d/%+v", resp.StatusCode, result)
	}
	if err := store.db.Where("external_ref = ?", "weekly-registration-1").First(&stored).Error; err != nil {
		t.Fatalf("reload updated recurring schedule: %v", err)
	}
	if stored.StartMinute != 60 {
		t.Fatalf("updated start minute = %d, want 60", stored.StartMinute)
	}

	// A newer complete snapshot with no schedules revokes the prior recurrence.
	request := req
	request.Revision = 3
	request.RecurringSchedules = []ExternalRecurringAccessSchedule{}
	resp, result = postSnapshot(request)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !result.RevisionAdvanced || result.RecurringScheduleCount != 0 {
		t.Fatalf("empty recurring snapshot status/result = %d/%+v", resp.StatusCode, result)
	}
	if got, err := store.HasActiveAccessGrant(user.ID, checkAt); err != nil || got {
		t.Fatalf("recurring access after removal = %v, err = %v; want false", got, err)
	}
	resp, _ = postSnapshot(req)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "stale_revision") {
		t.Fatalf("stale recurring snapshot status/body = %d/%s", resp.StatusCode, body)
	}
}

func TestExternalAPIRejectsInvalidRecurringScheduleWithoutPartialApply(t *testing.T) {
	srv, store := externalAPITestServer(t, "test-token")
	user := seedUser(t, store, "person@example.com", "pw", false)
	now := time.Now().UTC()
	req := ExternalAccessGrantSetRequest{
		Source:   "scheduler",
		ScopeRef: "invalid-schedule-scope",
		Revision: 1,
		Grants: []ExternalAccessGrant{{
			ExternalRef: "one-off",
			Email:       user.Email,
			ValidFrom:   now,
			ValidUntil:  now.Add(time.Hour),
		}},
		RecurringSchedules: []ExternalRecurringAccessSchedule{{
			ExternalRef: "bad-zone",
			Email:       user.Email,
			DaysOfWeek:  []string{"monday"},
			StartTime:   "09:00",
			EndTime:     "17:00",
			FromDate:    "2026-01-01",
			ToDate:      "2026-12-31",
			TimeZone:    "Not/A_Real_Zone",
		}},
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	resp := externalAPIRequest(t, http.MethodPut, srv.URL+"/api/v1/access-grant-sets", "test-token", strings.NewReader(string(body)))
	responseBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(responseBody), "invalid_snapshot") {
		t.Fatalf("status/body = %d/%s, want 400 invalid_snapshot", resp.StatusCode, responseBody)
	}
	var grantCount, scheduleCount, syncCount int64
	if err := store.db.Model(&AccessGrant{}).Count(&grantCount).Error; err != nil {
		t.Fatalf("count grants: %v", err)
	}
	if err := store.db.Model(&RecurringAccessSchedule{}).Count(&scheduleCount).Error; err != nil {
		t.Fatalf("count recurring schedules: %v", err)
	}
	if err := store.db.Model(&AccessGrantSync{}).Count(&syncCount).Error; err != nil {
		t.Fatalf("count sync records: %v", err)
	}
	if grantCount != 0 || scheduleCount != 0 || syncCount != 0 {
		t.Fatalf("invalid snapshot partially applied: grants=%d schedules=%d syncs=%d", grantCount, scheduleCount, syncCount)
	}
}

func TestExternalAPIDoesNotCreateUnknownUsersOrPartiallyApply(t *testing.T) {
	const token = "test-token"
	srv, store := externalAPITestServer(t, token)
	known := seedUser(t, store, "known@example.com", "pw", false)
	before, err := store.CountUsers()
	if err != nil {
		t.Fatalf("count users: %v", err)
	}

	req := ExternalAccessGrantSetRequest{
		Source:   "booking-system",
		ScopeRef: "scope-with-unknown-user",
		Revision: 1,
		Grants: []ExternalAccessGrant{
			{ExternalRef: "known", Email: known.Email, ValidFrom: time.Now().UTC(), ValidUntil: time.Now().UTC().Add(time.Hour)},
			{ExternalRef: "unknown", Email: "new@example.com", ValidFrom: time.Now().UTC(), ValidUntil: time.Now().UTC().Add(time.Hour)},
		},
	}
	body, _ := json.Marshal(req)
	resp := externalAPIRequest(t, http.MethodPut, srv.URL+"/api/v1/access-grant-sets", token, strings.NewReader(string(body)))
	responseBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(responseBody), "unknown_user") {
		t.Fatalf("status/body = %d/%s, want 422 unknown_user", resp.StatusCode, responseBody)
	}
	after, err := store.CountUsers()
	if err != nil || after != before {
		t.Fatalf("user count after snapshot = %d, err = %v; want %d", after, err, before)
	}
	if exists, err := store.HasActiveAccessGrant(known.ID, time.Now().UTC()); err != nil || exists {
		t.Fatalf("known user's partial grant = %v, err = %v; want false", exists, err)
	}
}

func TestExternalAPIRejectsInvalidJSONAndDuplicateReferences(t *testing.T) {
	srv, _ := externalAPITestServer(t, "test-token")
	for _, body := range []string{
		`{"source":"x","scope_ref":"y","revision":1,"grants":[],"unexpected":true}`,
		`{"source":"x","scope_ref":"y","revision":1,"grants":[{"external_ref":"same","email":"a@example.com","valid_from":"2026-01-01T00:00:00Z","valid_until":"2026-01-01T01:00:00Z"},{"external_ref":"same","email":"a@example.com","valid_from":"2026-01-01T00:00:00Z","valid_until":"2026-01-01T01:00:00Z"}]}`,
		`{"source":"x","scope_ref":"y","revision":1,"grants":[{"external_ref":"shared","email":"a@example.com","valid_from":"2026-01-01T00:00:00Z","valid_until":"2026-01-01T01:00:00Z"}],"recurring_schedules":[{"external_ref":"shared","email":"a@example.com","days_of_week":["monday"],"start_time":"09:00","end_time":"17:00","from_date":"2026-01-01","to_date":"2026-12-31","time_zone":"UTC"}]}`,
	} {
		resp := externalAPIRequest(t, http.MethodPut, srv.URL+"/api/v1/access-grant-sets", "test-token", strings.NewReader(body))
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, resp.StatusCode)
		}
	}
}
