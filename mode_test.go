package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func simpleModeTestServer(t *testing.T) (*httptest.Server, *Store, testServices) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tmpl, err := LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	store := newTestStore(t)
	svc := newTestServices(t, store)
	srv := httptest.NewServer(newRouter(logger, tmpl, store, svc.access, svc.dbsync, "token", nil, false, nil))
	t.Cleanup(srv.Close)
	return srv, store, svc
}

func getBody(t *testing.T, client *http.Client, target string) string {
	t.Helper()
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d: %s", target, resp.StatusCode, body)
	}
	return string(body)
}

func resolveMode(t *testing.T, store *Store, requested bool) bool {
	t.Helper()
	advanced, err := store.ResolveAdvancedMode(requested)
	if err != nil {
		t.Fatalf("ResolveAdvancedMode(%v): %v", requested, err)
	}
	return advanced
}

func TestParseAdvancedMode(t *testing.T) {
	for value, want := range map[string]bool{"": false, " ": false, "false": false, "0": false, "true": true, "1": true, " true ": true} {
		got, err := parseAdvancedMode(value)
		if err != nil || got != want {
			t.Errorf("parseAdvancedMode(%q) = %v, %v; want %v", value, got, err, want)
		}
	}
	if _, err := parseAdvancedMode("yes please"); err == nil {
		t.Error("invalid value should be rejected")
	}
}

func TestAdvancedModeIsPermanentAcrossRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mode.db")
	// Each start opens the database again, as a restarted process would.
	for i, step := range []struct{ requested, want bool }{
		{false, false},
		{false, false},
		{true, true},
		{true, true},
		{false, true},
	} {
		store, err := OpenStore(path)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if got := resolveMode(t, store, step.requested); got != step.want {
			t.Errorf("start %d: requested %v, advanced = %v, want %v", i, step.requested, got, step.want)
		}
		db, err := store.db.DB()
		if err != nil {
			t.Fatalf("get sql DB: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close database: %v", err)
		}
	}
}

func TestExistingScheduledUsersKeepAdvancedMode(t *testing.T) {
	store := newTestStore(t)
	user := seedUser(t, store, "scheduled@example.com", "pw", false)
	if resolveMode(t, store, false) {
		t.Fatal("always-allowed users alone should not enable advanced mode")
	}

	// Inactive users count too: simple mode could reactivate them.
	if err := store.SetUserPermanentAccess(user.ID, false); err != nil {
		t.Fatalf("SetUserPermanentAccess: %v", err)
	}
	if err := store.SetUserActive(user.ID, false); err != nil {
		t.Fatalf("SetUserActive: %v", err)
	}
	if !resolveMode(t, store, false) {
		t.Fatal("a scheduled-only user should enable advanced mode")
	}

	if err := store.SetUserPermanentAccess(user.ID, true); err != nil {
		t.Fatalf("SetUserPermanentAccess: %v", err)
	}
	if !resolveMode(t, store, false) {
		t.Fatal("the automatic switch should be permanent")
	}
}

func TestSimpleModeUsersAreAlwaysAllowed(t *testing.T) {
	srv, store, _ := simpleModeTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	admin := login(t, srv, "admin@example.com", "pw")

	// Without the switch in the form, the field is absent. An explicit "off"
	// must not restrict the user either.
	for email, extra := range map[string]url.Values{
		"plain@example.com":  {},
		"forged@example.com": {"permanent_access": {"off"}},
	} {
		form := url.Values{"email": {email}, "password": {"pw"}}
		for k, v := range extra {
			form[k] = v
		}
		resp, err := admin.PostForm(srv.URL+"/htmx/admin/users", form)
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		resp.Body.Close()
		user, err := store.UserByEmail(email)
		if err != nil {
			t.Fatalf("UserByEmail(%s): %v", email, err)
		}
		if !user.PermanentAccess {
			t.Errorf("%s should be always allowed", email)
		}
		seedCard(t, store, user.ID, "AA:BB:"+email[:1], "")
	}

	cards, err := store.ControllerCards()
	if err != nil {
		t.Fatalf("ControllerCards: %v", err)
	}
	if len(cards) != 2 {
		t.Errorf("controller cards = %d, want 2", len(cards))
	}
}

func TestSimpleModeHidesTimeLimitedAccess(t *testing.T) {
	srv, store, _ := simpleModeTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	user := seedUser(t, store, "user@example.com", "pw", false)
	admin := login(t, srv, "admin@example.com", "pw")

	for _, page := range []string{"/login", "/", "/admin"} {
		if !strings.Contains(getBody(t, admin, srv.URL+page), "dev · Simple mode</small>") {
			t.Errorf("%s does not show the app mode next to the version", page)
		}
	}

	pages := getBody(t, admin, srv.URL+"/admin") + getBody(t, admin, srv.URL+"/htmx/admin/users")
	for _, hidden := range []string{
		"permanent_access", `name="access"`, "Temporary entry times", "recurring", "access-grant",
		"Always allowed", "scheduled-access", "permanent-access", "Only during listed times",
	} {
		if strings.Contains(pages, hidden) {
			t.Errorf("simple mode admin UI contains %q", hidden)
		}
	}
	for _, shown := range []string{"Register a user", "user@example.com", "Pair card", "Deactivate", "Entry log", "Card reads"} {
		if !strings.Contains(pages, shown) {
			t.Errorf("simple mode admin UI is missing %q", shown)
		}
	}

	id := stringID(user.ID)
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/htmx/admin/users/" + id + "/scheduled-access"},
		{http.MethodPost, "/htmx/admin/users/" + id + "/permanent-access"},
		{http.MethodGet, "/htmx/admin/access-grant-users"},
		{http.MethodGet, "/htmx/admin/access-grants"},
		{http.MethodPost, "/htmx/admin/access-grants"},
		{http.MethodGet, "/htmx/admin/recurring-schedules"},
		{http.MethodPost, "/htmx/admin/recurring-schedules"},
		{http.MethodPut, "/api/v1/access-grant-sets"},
		{http.MethodGet, "/api/v1/access-grant-sets"},
	} {
		req, err := http.NewRequest(route.method, srv.URL+route.path, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer token")
		resp, err := admin.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", route.method, route.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", route.method, route.path, resp.StatusCode)
		}
	}

	reloaded, err := store.UserByID(user.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if !reloaded.PermanentAccess {
		t.Error("user lost always-allowed access in simple mode")
	}
}

func TestSimpleModeRevokesOnController(t *testing.T) {
	srv, store, svc := simpleModeTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	user := seedUser(t, store, "user@example.com", "pw", false)
	seedCard(t, store, user.ID, "AA:BB:CC:DD", "")
	admin := login(t, srv, "admin@example.com", "pw")
	commands := subscribeDBControl(t, svc)

	resp, err := admin.Post(srv.URL+"/htmx/admin/users/"+stringID(user.ID)+"/deactivate", "", nil)
	if err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	row, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := collect(t, commands, 1); !slices.Equal(got, []string{DBDelete("AA:BB:CC:DD")}) {
		t.Errorf("controller commands = %v", got)
	}
	if strings.Contains(string(row), "Always allowed") {
		t.Error("refreshed row shows the access policy in simple mode")
	}
}
