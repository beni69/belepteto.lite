package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const externalTestToken = "external-secret"

// apiFixture is a running server with an administrator and a regular user, who
// each have a personal token.
type apiFixture struct {
	srv         *httptest.Server
	store       *Store
	svc         testServices
	spec        *apiSpec
	admin, user *User
	adminToken  string
	userToken   string
}

func newAPIFixture(t *testing.T, advanced bool, origins ...string) *apiFixture {
	t.Helper()
	tmpl, err := LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	store := newTestStore(t)
	svc := newTestServices(t, store)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := &apiFixture{
		srv:   httptest.NewServer(newRouter(logger, tmpl, store, svc.access, svc.dbsync, externalTestToken, nil, advanced, nil, origins...)),
		store: store,
		svc:   svc,
		spec:  loadAPISpec(t),
		admin: seedUser(t, store, "admin@example.com", "admin-pw", true),
		user:  seedUser(t, store, "user@example.com", "user-pw", false),
	}
	t.Cleanup(f.srv.Close)
	f.adminToken = f.newToken(t, f.admin)
	f.userToken = f.newToken(t, f.user)
	return f
}

func (f *apiFixture) newToken(t *testing.T, user *User) string {
	t.Helper()
	_, secret, err := f.store.CreateAPIToken(user.ID, "test", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	return secret
}

func (f *apiFixture) newClient(t *testing.T, scopes ...string) string {
	t.Helper()
	_, secret, err := f.store.CreateAPIClient("test", scopes, f.admin.ID, nil)
	if err != nil {
		t.Fatalf("CreateAPIClient: %v", err)
	}
	return secret
}

// request makes an API request, checks the response against the specification,
// and returns it with its body. A nil payload sends no body.
func (f *apiFixture) request(t *testing.T, method, path, token string, payload any) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	switch p := payload.(type) {
	case nil:
	case string:
		body = strings.NewReader(p)
	default:
		encoded, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("encode payload: %v", err)
		}
		body = bytes.NewReader(encoded)
	}
	resp := externalAPIRequest(t, method, f.srv.URL+apiBasePath+path, token, body)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	f.spec.checkResponse(t, method, path, resp, data)
	return resp, data
}

// call is request for a JSON response with the given status.
func (f *apiFixture) call(t *testing.T, method, path, token string, payload any, wantStatus int) map[string]any {
	t.Helper()
	resp, data := f.request(t, method, path, token, payload)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, resp.StatusCode, wantStatus, data)
	}
	if len(data) == 0 {
		return nil
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("%s %s: decode %s: %v", method, path, data, err)
	}
	return result
}

// fail expects an error response with the given status and code.
func (f *apiFixture) fail(t *testing.T, method, path, token string, payload any, wantStatus int, wantCode string) {
	t.Helper()
	resp, data := f.request(t, method, path, token, payload)
	var result struct{ Error string }
	_ = json.Unmarshal(data, &result)
	if resp.StatusCode != wantStatus || result.Error != wantCode {
		t.Errorf("%s %s = %d %q, want %d %q (%s)", method, path, resp.StatusCode, result.Error, wantStatus, wantCode, data)
	}
}

func (f *apiFixture) scanCard(t *testing.T, uid string) {
	t.Helper()
	payload := fmt.Sprintf(`{"cards":[{"cardID":%q}],"id":1,"timestamp":0}`, uid)
	if err := f.svc.broker.PublishString(f.svc.topics.CardRead(), payload, QoSAtLeastOnce); err != nil {
		t.Fatalf("publish card read: %v", err)
	}
}

func items(t *testing.T, list map[string]any) []map[string]any {
	t.Helper()
	raw, ok := list["items"].([]any)
	if !ok {
		t.Fatalf("no items in %v", list)
	}
	result := make([]map[string]any, len(raw))
	for i := range raw {
		result[i] = raw[i].(map[string]any)
	}
	return result
}

type object = map[string]any

func TestAPIPublicEndpoints(t *testing.T) {
	f := newAPIFixture(t, false)
	got := f.call(t, "GET", "/instance", "", nil, 200)
	if got["advanced_mode"] != false || got["sso_enabled"] != false || got["version"] != "dev" {
		t.Errorf("instance = %v", got)
	}
	resp, spec := f.request(t, "GET", "/openapi.yaml", "", nil)
	if resp.StatusCode != 200 || !bytes.Equal(spec, openAPISpec) {
		t.Errorf("specification = %d, %d bytes", resp.StatusCode, len(spec))
	}

	for _, c := range []struct {
		method, path, code, allow string
		status                    int
	}{
		{"GET", "/nope", "not_found", "", 404},
		{"DELETE", "/instance", "method_not_allowed", "GET", 405},
	} {
		resp := externalAPIRequest(t, c.method, f.srv.URL+apiBasePath+c.path, "", nil)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.status || !strings.Contains(string(body), c.code) || resp.Header.Get("Allow") != c.allow {
			t.Errorf("%s %s = %d %s, Allow %q", c.method, c.path, resp.StatusCode, body, resp.Header.Get("Allow"))
		}
	}
}

// TestAPIAuthorization tries every documented operation with every kind of
// credential that must be refused.
func TestAPIAuthorization(t *testing.T) {
	f := newAPIFixture(t, true)
	allScopes := f.newClient(t, apiScopes...)
	expiredSecret := func() string {
		_, secret, err := f.store.CreateAPIToken(f.admin.ID, "expired", time.Now().Add(-time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}()
	webSession := login(t, f.srv, "admin@example.com", "admin-pw")

	for name, operation := range f.spec.operations {
		method, path, _ := strings.Cut(name, " ")
		if path == "/access-grant-sets" || operation["security"] != nil {
			continue // public, or covered by the external API tests
		}
		path = strings.NewReplacer("{id}", "999", "{cardID}", "999").Replace(path)
		for _, secret := range []string{"", "nonsense", apiTokenPrefix + "nonsense", apiClientPrefix + "nonsense", externalTestToken, expiredSecret} {
			f.fail(t, method, path, secret, nil, 401, "unauthorized")
		}
		req, _ := http.NewRequest(method, f.srv.URL+apiBasePath+path, nil)
		resp, err := webSession.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Errorf("%s with a web session cookie = %d, want 401", name, resp.StatusCode)
		}

		scope, _ := operation["x-required-scope"].(string)
		own := slices.Contains(operation["tags"].([]any), any("Account"))
		if !own {
			f.fail(t, method, path, f.userToken, nil, 403, "admin_required")
		}
		if scope == "" {
			f.fail(t, method, path, allScopes, nil, 403, "user_required")
			continue
		}
		if operation["x-clients-only"] == true {
			f.fail(t, method, path, f.adminToken, nil, 403, "client_required")
		}
		others := slices.DeleteFunc(slices.Clone(apiScopes), func(s string) bool { return s == scope })
		f.fail(t, method, path, f.newClient(t, others...), nil, 403, "insufficient_scope")
		// With the documented scope, the request gets past authorization.
		if resp, body := f.request(t, method, path, f.newClient(t, scope), nil); resp.StatusCode == 401 || resp.StatusCode == 403 {
			t.Errorf("%s with %s = %d %s", name, scope, resp.StatusCode, body)
		}
	}

	// The new credentials do not open the access snapshots either.
	for _, secret := range []string{f.adminToken, allScopes} {
		resp, _ := f.request(t, "GET", "/access-grant-sets?source=x&scope_ref=y", secret, nil)
		if resp.StatusCode != 401 {
			t.Errorf("access-grant-sets with another credential = %d, want 401", resp.StatusCode)
		}
	}
}

func TestAPISignInAndTokens(t *testing.T) {
	f := newAPIFixture(t, true)
	created := f.call(t, "POST", "/auth/token", "", object{"email": " USER@example.com", "password": "user-pw", "name": "Phone"}, 201)
	secret := created["token"].(string)
	expires, err := time.Parse(time.RFC3339, created["expires_at"].(string))
	if err != nil || time.Until(expires) < 6*24*time.Hour || time.Until(expires) > 7*24*time.Hour {
		t.Errorf("default expiry = %v, %v", expires, err)
	}
	var stored int64
	if f.store.db.Model(&APIToken{}).Where("token_hash LIKE ?", "%"+secret+"%").Count(&stored); stored != 0 {
		t.Error("the token is stored in plain text")
	}

	tokens := items(t, f.call(t, "GET", "/me/tokens", secret, nil, 200))
	if len(tokens) != 2 || tokens[0]["name"] != "Phone" || tokens[0]["current"] != true || tokens[1]["current"] != false {
		t.Errorf("tokens = %v", tokens)
	}
	f.fail(t, "DELETE", fmt.Sprintf("/me/tokens/%v", tokens[0]["id"]), f.adminToken, nil, 404, "not_found")
	f.call(t, "DELETE", "/auth/token", secret, nil, 204)
	f.fail(t, "GET", "/me", secret, nil, 401, "unauthorized")
	f.call(t, "GET", "/me", f.userToken, nil, 200)

	for _, body := range []object{
		{"email": "user@example.com", "password": "user-pw", "expires_in_days": 0},
		{"email": "user@example.com", "password": "user-pw", "expires_in_days": 366},
		{"email": "user@example.com", "password": "user-pw", "name": " "},
	} {
		f.fail(t, "POST", "/auth/token", "", body, 400, "invalid_request")
	}
	f.fail(t, "POST", "/auth/token", "", `{"email":1}`, 400, "invalid_json")
	f.fail(t, "POST", "/auth/token", "", object{"email": strings.Repeat("x", maxAPIBodyBytes)}, 413, "request_too_large")
}

func TestCredentialNameLimitCountsCharacters(t *testing.T) {
	name := strings.Repeat("ő", maxCredentialName)
	if got, err := normalizeCredentialName(" " + name + " "); err != nil || got != name {
		t.Errorf("name of %d characters = %q, %v", maxCredentialName, got, err)
	}
	if _, err := normalizeCredentialName(name + "ő"); !errors.Is(err, ErrInvalidCredentialName) {
		t.Errorf("longer name = %v, want ErrInvalidCredentialName", err)
	}
}

func TestAPIPasswordAttemptsAreLimited(t *testing.T) {
	f := newAPIFixture(t, true)
	wrong := object{"email": "user@example.com", "password": "wrong"}
	right := object{"email": "user@example.com", "password": "user-pw"}
	for range passwordAttempts - 1 {
		f.fail(t, "POST", "/auth/token", "", wrong, 401, "invalid_credentials")
	}
	f.call(t, "POST", "/auth/token", "", right, 201) // success starts over

	// Incomplete password changes are not guesses.
	for range passwordAttempts {
		f.fail(t, "PUT", "/me/password", f.userToken, object{"current_password": "", "new_password": "x"}, 400, "invalid_request")
		f.fail(t, "PUT", "/me/password", f.userToken, object{"current_password": "user-pw"}, 400, "invalid_request")
	}

	for range passwordAttempts {
		f.fail(t, "POST", "/auth/token", "", wrong, 401, "invalid_credentials")
	}
	resp, _ := f.request(t, "POST", "/auth/token", "", right)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Errorf("sign-in over the limit = %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	f.fail(t, "POST", "/auth/token", "", object{"email": " USER@example.com", "password": "user-pw"}, 429, "rate_limited")
	f.call(t, "GET", "/me", f.userToken, nil, 200)
	f.call(t, "POST", "/auth/token", "", object{"email": "admin@example.com", "password": "admin-pw"}, 201)

	// An email without an account is limited too, which hides that it has none.
	for range passwordAttempts {
		f.fail(t, "POST", "/auth/token", "", object{"email": "nobody@example.com", "password": "x"}, 401, "invalid_credentials")
	}
	f.fail(t, "POST", "/auth/token", "", object{"email": "nobody@example.com", "password": "x"}, 429, "rate_limited")

	// A new password that is refused is not a wrong guess.
	for range passwordAttempts + 1 {
		f.fail(t, "PUT", "/me/password", f.userToken, object{"current_password": "user-pw", "new_password": strings.Repeat("x", 73)}, 400, "password_too_long")
	}

	// Password changes are limited as well, but failed sign-ins do not block them.
	guess := object{"current_password": "wrong", "new_password": "x"}
	for range passwordAttempts - 1 {
		f.fail(t, "PUT", "/me/password", f.userToken, guess, 403, "wrong_password")
	}
	f.call(t, "PUT", "/me/password", f.userToken, object{"current_password": "user-pw", "new_password": "user-pw"}, 204)
	for range passwordAttempts {
		f.fail(t, "PUT", "/me/password", f.userToken, guess, 403, "wrong_password")
	}
	f.fail(t, "PUT", "/me/password", f.userToken, object{"current_password": "user-pw", "new_password": "x"}, 429, "rate_limited")
}

// Anyone can send sign-ins with made-up emails. They must not use much memory or
// affect the limit of real accounts.
func TestMadeUpEmailsDoNotAffectAccounts(t *testing.T) {
	store := newTestStore(t)
	user := seedUser(t, store, "user@example.com", "pw", false)
	s := &server{
		store:          store,
		signInLimiter:  newRateLimiter(1, time.Minute),
		unknownSignIns: newRateLimiter(1, time.Minute),
	}
	limiter, key := s.signInLimit(user.Email)
	if limiter != s.signInLimiter {
		t.Error("an account's email is counted as unknown")
	}
	limiter.take(key, time.Now())

	limiter, key = s.signInLimit(strings.Repeat("x", maxAPIBodyBytes))
	if limiter != s.unknownSignIns || len(key) > 64 {
		t.Errorf("made-up email: key of %d bytes, counted as an account = %v", len(key), limiter == s.signInLimiter)
	}
	for i := range maxRateLimitKeys + 10 {
		if _, ok := limiter.take(fmt.Sprint(i), time.Now()); !ok {
			t.Fatalf("new email %d refused", i)
		}
	}
	if len(limiter.hits) > maxRateLimitKeys {
		t.Errorf("limiter keeps %d keys", len(limiter.hits))
	}
	if _, ok := s.signInLimiter.take(userLimitKey(user.ID), time.Now()); ok {
		t.Error("made-up emails reset the limit of an account")
	}
}

func TestRateLimiterWindow(t *testing.T) {
	l := newRateLimiter(1, time.Minute)
	now := time.Now()
	if _, ok := l.take("a", now); !ok {
		t.Fatal("first attempt refused")
	}
	if wait, ok := l.take("a", now.Add(20*time.Second)); ok || wait != 40*time.Second {
		t.Errorf("second attempt = %v, %v", wait, ok)
	}
	if _, ok := l.take("a", now.Add(time.Minute)); !ok {
		t.Error("attempt in the next window refused")
	}
	for i := range maxRateLimitKeys + 10 {
		if _, ok := l.take(fmt.Sprint("key", i), now.Add(time.Minute)); !ok {
			t.Fatalf("full limiter refused new key %d", i)
		}
	}
	if len(l.hits) > maxRateLimitKeys {
		t.Errorf("limiter keeps %d keys", len(l.hits))
	}
}

func TestAPIAccount(t *testing.T) {
	f := newAPIFixture(t, true)
	me := f.call(t, "GET", "/me", f.userToken, nil, 200)
	if me["email"] != "user@example.com" || me["admin"] != false || me["sso_issuer"] != nil {
		t.Errorf("me = %v", me)
	}

	web := login(t, f.srv, "user@example.com", "user-pw")
	other := f.newToken(t, f.user)
	f.call(t, "POST", "/me/sessions/revoke-others", f.userToken, nil, 204)
	assertSession(t, f.srv, web, "web session", false)
	f.fail(t, "GET", "/me", other, nil, 401, "unauthorized")

	web = login(t, f.srv, "user@example.com", "user-pw")
	other = f.newToken(t, f.user)
	f.fail(t, "PUT", "/me/password", f.userToken, object{"current_password": "user-pw"}, 400, "invalid_request")
	f.fail(t, "PUT", "/me/password", f.userToken, object{"current_password": "user-pw", "new_password": strings.Repeat("x", 73)}, 400, "password_too_long")
	f.call(t, "PUT", "/me/password", f.userToken, object{"current_password": "user-pw", "new_password": "new-pw"}, 204)
	assertSession(t, f.srv, web, "web session", false)
	f.fail(t, "GET", "/me", other, nil, 401, "unauthorized")
	f.call(t, "GET", "/me", f.userToken, nil, 200)
	f.call(t, "GET", "/me", f.adminToken, nil, 200)

	// The web UI's sign-out covers tokens as well.
	web = login(t, f.srv, "user@example.com", "new-pw")
	postAccount(t, f.srv, web, "/htmx/account/sessions/revoke-others", nil)
	assertSession(t, f.srv, web, "acting web session", true)
	f.fail(t, "GET", "/me", f.userToken, nil, 401, "unauthorized")
}

func TestAPIDoor(t *testing.T) {
	f := newAPIFixture(t, true)
	door := make(chan string, 32)
	if err := f.svc.broker.Subscribe(f.svc.topics.DoorControl(), func(_ string, p []byte) { door <- string(p) }); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t, "GET", "/me/door", f.userToken, nil, 200); got["can_open"] != true {
		t.Errorf("door = %v", got)
	}
	f.call(t, "POST", "/me/door/open", f.userToken, nil, 202)
	if got := waitFor(t, door); got != DoorOpen {
		t.Errorf("door command = %q", got)
	}
	entries := items(t, f.call(t, "GET", "/logs/entries", f.adminToken, nil, 200))
	if len(entries) != 1 || entries[0]["method"] != "remote" || entries[0]["email"] != "user@example.com" {
		t.Errorf("entries = %v", entries)
	}

	f.call(t, "PUT", fmt.Sprintf("/users/%d/access", f.user.ID), f.adminToken, object{"permanent_access": false}, 200)
	if got := f.call(t, "GET", "/me/door", f.userToken, nil, 200); got["can_open"] != false {
		t.Errorf("door without access = %v", got)
	}
	f.fail(t, "POST", "/me/door/open", f.userToken, nil, 403, "access_denied")
	expectNothing(t, door)

	for range apiDoorOpenAttempts {
		f.call(t, "POST", "/me/door/open", f.adminToken, nil, 202)
	}
	f.fail(t, "POST", "/me/door/open", f.adminToken, nil, 429, "rate_limited")
}

func TestDoorOpenWhileControllerIsOffline(t *testing.T) {
	f := newAPIFixture(t, true)
	f.svc.access.controllerOnline = func() bool { return false }

	f.fail(t, "POST", "/me/door/open", f.userToken, nil, 503, "controller_offline")
	client := f.newClient(t, scopeDoorOpen)
	f.fail(t, "POST", fmt.Sprintf("/users/%d/door/open", f.user.ID), client, nil, 503, "controller_offline")

	resp, err := login(t, f.srv, "user@example.com", "user-pw").Post(f.srv.URL+"/htmx/door/open", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 503 || !strings.Contains(string(body), "The door controller is offline.") {
		t.Errorf("open in the web UI = %d/%s", resp.StatusCode, body)
	}

	if entries := items(t, f.call(t, "GET", "/logs/entries", f.adminToken, nil, 200)); len(entries) != 0 {
		t.Errorf("entries = %v, want none", entries)
	}

	// Someone without access learns only that.
	f.call(t, "PUT", fmt.Sprintf("/users/%d/access", f.user.ID), f.adminToken, object{"permanent_access": false}, 200)
	f.fail(t, "POST", "/me/door/open", f.userToken, nil, 403, "access_denied")
}

func TestAPIDoorForAnotherPerson(t *testing.T) {
	f := newAPIFixture(t, true)
	door := make(chan string, 128)
	if err := f.svc.broker.Subscribe(f.svc.topics.DoorControl(), func(_ string, p []byte) { door <- string(p) }); err != nil {
		t.Fatal(err)
	}
	client := f.newClient(t, scopeDoorOpen)
	path := fmt.Sprintf("/users/%d/door", f.user.ID)

	if got := f.call(t, "GET", path, client, nil, 200); got["can_open"] != true {
		t.Errorf("door = %v", got)
	}
	f.call(t, "POST", path+"/open", client, nil, 202)
	if got := waitFor(t, door); got != DoorOpen {
		t.Errorf("door command = %q", got)
	}
	f.call(t, "POST", "/me/door/open", f.userToken, nil, 202)
	waitFor(t, door)
	entries := items(t, f.call(t, "GET", "/logs/entries", f.adminToken, nil, 200))
	if len(entries) != 2 || entries[1]["api_client"] != "test" || entries[1]["api_client_id"] != float64(1) || entries[1]["email"] != "user@example.com" || entries[0]["api_client"] != nil || entries[0]["api_client_id"] != nil {
		t.Errorf("entries = %v", entries)
	}
	_, csv := f.request(t, "GET", "/logs/entries.csv", f.adminToken, nil)
	if !strings.Contains(string(csv), ",user@example.com,,server,test,1\n") {
		t.Errorf("CSV = %q", csv)
	}

	// The person's own rules decide, not the client's scope.
	f.call(t, "PUT", fmt.Sprintf("/users/%d/access", f.user.ID), f.adminToken, object{"permanent_access": false}, 200)
	if got := f.call(t, "GET", path, client, nil, 200); got["can_open"] != false {
		t.Errorf("door without access = %v", got)
	}
	f.fail(t, "POST", path+"/open", client, nil, 403, "access_denied")
	now := time.Now().UTC()
	if _, err := f.store.CreateManualAccessGrant(f.user.ID, now.Add(-time.Minute), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.call(t, "POST", path+"/open", client, nil, 202)
	waitFor(t, door)
	if err := f.store.SetUserActive(f.user.ID, false); err != nil {
		t.Fatal(err)
	}
	f.fail(t, "POST", path+"/open", client, nil, 403, "access_denied")
	f.fail(t, "POST", "/users/999/door/open", client, nil, 404, "not_found")
	expectNothing(t, door)
}

func TestAPIDoorClientLimit(t *testing.T) {
	f := newAPIFixture(t, true)
	client := f.newClient(t, scopeDoorOpen)
	for range apiClientDoorOpens {
		f.fail(t, "POST", "/users/999/door/open", client, nil, 404, "not_found")
	}
	f.fail(t, "POST", fmt.Sprintf("/users/%d/door/open", f.user.ID), client, nil, 429, "rate_limited")
	// Another client is not affected, but the limit per person applies to it.
	other := f.newClient(t, scopeDoorOpen)
	for range apiDoorOpenAttempts {
		f.call(t, "POST", fmt.Sprintf("/users/%d/door/open", f.user.ID), other, nil, 202)
	}
	f.fail(t, "POST", fmt.Sprintf("/users/%d/door/open", f.user.ID), other, nil, 429, "rate_limited")
}

func TestAPIOwnCards(t *testing.T) {
	f := newAPIFixture(t, true)
	commands := subscribeDBControl(t, f.svc)
	card := seedCard(t, f.store, f.user.ID, "AA:BB:CC:01", "Keys")
	foreign := seedCard(t, f.store, f.admin.ID, "AA:BB:CC:02", "")
	path := fmt.Sprintf("/me/cards/%d", card.ID)

	cards := f.call(t, "GET", "/me/cards", f.userToken, nil, 200)
	if got := items(t, cards); len(got) != 1 || got[0]["uid_prefix"] != "AA" || got[0]["status"] != "active" {
		t.Errorf("cards = %v", cards)
	}
	if got := f.call(t, "PATCH", path, f.userToken, object{"label": " Wallet "}, 200); got["label"] != "Wallet" {
		t.Errorf("relabeled card = %v", got)
	}
	f.fail(t, "PATCH", path, f.userToken, object{}, 400, "invalid_request")
	f.fail(t, "PATCH", fmt.Sprintf("/me/cards/%d", foreign.ID), f.userToken, object{"label": "x"}, 404, "not_found")
	f.fail(t, "DELETE", fmt.Sprintf("/me/cards/%d", foreign.ID), f.userToken, nil, 404, "not_found")
	f.fail(t, "DELETE", "/me/cards/zero", f.userToken, nil, 400, "invalid_request")

	if got := f.call(t, "POST", path+"/suspend", f.userToken, nil, 200); got["status"] != "suspended" {
		t.Errorf("suspended card = %v", got)
	}
	waitForMessage(t, commands, DBDelete("AA:BB:CC:01"))
	seedCard(t, f.store, f.user.ID, "AA:BB:CC:03", "")
	setCardLimit(t, f.store, 1)
	f.fail(t, "POST", path+"/reactivate", f.userToken, nil, 409, "card_limit_reached")
	f.fail(t, "POST", "/me/pairing", f.userToken, nil, 409, "card_limit_reached")
	setCardLimit(t, f.store, 0)
	if got := f.call(t, "POST", path+"/reactivate", f.userToken, nil, 200); got["status"] != "active" {
		t.Errorf("reactivated card = %v", got)
	}

	adminPath := fmt.Sprintf("/users/%d/cards/%d", f.user.ID, card.ID)
	if got := f.call(t, "POST", adminPath+"/suspend", f.adminToken, nil, 200); got["status"] != "suspended_by_admin" {
		t.Errorf("card suspended by admin = %v", got)
	}
	f.fail(t, "POST", path+"/reactivate", f.userToken, nil, 403, "card_suspended_by_admin")
	f.fail(t, "DELETE", path, f.userToken, nil, 403, "card_suspended_by_admin")
	f.call(t, "POST", adminPath+"/reactivate", f.adminToken, nil, 200)

	setCardPolicy(t, f.store, CardPolicy{Admins: defaultCardPolicy().Admins})
	f.fail(t, "PATCH", path, f.userToken, object{"label": "x"}, 403, "card_permission_denied")
	f.fail(t, "DELETE", path, f.userToken, nil, 403, "card_permission_denied")
	f.fail(t, "POST", path+"/suspend", f.userToken, nil, 403, "card_permission_denied")
	f.fail(t, "POST", "/me/pairing", f.userToken, nil, 403, "card_permission_denied")
	setCardPolicy(t, f.store, defaultCardPolicy())

	f.call(t, "DELETE", path, f.userToken, nil, 204)
	f.fail(t, "DELETE", path, f.userToken, nil, 404, "not_found")
}

func TestAPIPairing(t *testing.T) {
	f := newAPIFixture(t, true)
	if got := f.call(t, "GET", "/me/pairing", f.userToken, nil, 200); got["state"] != "idle" {
		t.Errorf("pairing before start = %v", got)
	}
	waitForState := func(path, token, want string) {
		t.Helper()
		waitForCondition(t, func() bool {
			return f.call(t, "GET", path, token, nil, 200)["state"] == want
		})
	}

	if got := f.call(t, "POST", "/me/pairing", f.userToken, nil, 202); got["state"] != "waiting" {
		t.Errorf("started pairing = %v", got)
	}
	f.fail(t, "POST", "/me/pairing", f.adminToken, nil, 409, "pairing_busy")
	f.scanCard(t, "DD:EE:FF:01")
	waitForState("/me/pairing", f.userToken, "paired")

	// An API client can pair for a person, even one who may not do it themselves.
	setCardPolicy(t, f.store, CardPolicy{})
	client := f.newClient(t, scopeCardsRead, scopeCardsWrite)
	path := fmt.Sprintf("/users/%d/pairing", f.user.ID)
	waitForCondition(t, func() bool {
		resp, _ := f.request(t, "POST", path, client, nil)
		return resp.StatusCode == 202
	})
	f.scanCard(t, "DD:EE:FF:01")
	waitForState(path, client, "duplicate")
	f.fail(t, "POST", "/users/999/pairing", client, nil, 404, "not_found")
}

func TestAPIPeople(t *testing.T) {
	f := newAPIFixture(t, true)
	commands := subscribeDBControl(t, f.svc)
	client := f.newClient(t, scopePeopleRead, scopePeopleWrite)

	created := f.call(t, "POST", "/users", client, object{"email": "New@example.com", "permanent_access": false}, 201)
	if created["email"] != "new@example.com" || created["active"] != true || created["admin"] != false || created["permanent_access"] != false {
		t.Errorf("created user = %v", created)
	}
	path := fmt.Sprintf("/users/%v", created["id"])
	f.fail(t, "POST", "/users", f.adminToken, object{"email": "new@example.com", "password": "x"}, 409, "email_taken")
	f.fail(t, "POST", "/users", f.adminToken, object{"email": "x@example.com"}, 400, "invalid_request")
	f.fail(t, "POST", "/users", client, object{"email": "x@example.com", "password": "x", "role": "admin"}, 400, "invalid_json")

	emails := func(query string) string {
		t.Helper()
		var result []string
		for _, user := range items(t, f.call(t, "GET", "/users"+query, client, nil, 200)) {
			result = append(result, strings.TrimSuffix(user["email"].(string), "@example.com"))
		}
		return strings.Join(result, ",")
	}
	// A deactivated user's credentials end at once and stay dead.
	token := f.newToken(t, f.user)
	seedCard(t, f.store, f.user.ID, "AA:BB:CC:09", "")
	userPath := fmt.Sprintf("/users/%d", f.user.ID)
	if got := f.call(t, "POST", userPath+"/deactivate", client, nil, 200); got["active"] != false {
		t.Errorf("deactivated user = %v", got)
	}
	waitForMessage(t, commands, DBDelete("AA:BB:CC:09"))
	f.fail(t, "GET", "/me", token, nil, 401, "unauthorized")
	f.fail(t, "POST", "/auth/token", "", object{"email": "user@example.com", "password": "user-pw"}, 401, "invalid_credentials")
	for query, want := range map[string]string{
		"":                              "admin,new",
		"?status=inactive":              "user",
		"?status=all":                   "admin,user,new",
		"?status=all&role=user":         "user,new",
		"?access=scheduled":             "new",
		"?search=ADM":                   "admin",
		"?status=all&per_page=2":        "admin,user",
		"?status=all&per_page=2&page=2": "new",
		"?page=1000000&per_page=100":    "",
	} {
		if got := emails(query); got != want {
			t.Errorf("users%s = %s, want %s", query, got, want)
		}
	}
	f.call(t, "POST", userPath+"/activate", client, nil, 200)
	f.fail(t, "GET", "/me", token, nil, 401, "unauthorized")
	for _, query := range []string{"?status=gone", "?rol=admin", "?role=admin&role=user", "?page=0", "?per_page=101", "?page=x", "?role="} {
		f.fail(t, "GET", "/users"+query, client, nil, 400, "invalid_request")
	}

	// Characters that are wildcards in SQL have no special meaning.
	seedUser(t, f.store, "axb@example.com", "pw", false)
	seedUser(t, f.store, "a_b@example.com", "pw", false)
	for query, want := range map[string]string{"?search=a_b": "a_b", "?search=%25": ""} {
		if got := emails(query); got != want {
			t.Errorf("users%s = %s, want %s", query, got, want)
		}
	}

	// email matches the whole address, unlike search.
	seedUser(t, f.store, "auser@example.com", "pw", false)
	seedUser(t, f.store, "user@example.com.hu", "pw", false)
	for query, want := range map[string]string{
		"?search=user@example.com":             "user,auser,user@example.com.hu",
		"?email=user@example.com":              "user",
		"?email=%20USER@Example.com":           "user",
		"?email=user@example":                  "",
		"?email=%25":                           "",
		"?email=user@example.com&role=admin":   "",
		"?email=user@example.com&search=admin": "",
	} {
		if got := emails(query); got != want {
			t.Errorf("users%s = %s, want %s", query, got, want)
		}
	}
	for _, query := range []string{"?email=", "?email=%20"} {
		f.fail(t, "GET", "/users"+query, client, nil, 400, "invalid_request")
	}

	// Administrator accounts are out of reach for API clients.
	adminPath := fmt.Sprintf("/users/%d", f.admin.ID)
	f.fail(t, "POST", "/users", client, object{"email": "x@example.com", "admin": true, "permanent_access": false}, 403, "admin_account")
	f.fail(t, "POST", adminPath+"/deactivate", client, nil, 403, "admin_account")
	f.fail(t, "POST", adminPath+"/activate", client, nil, 403, "admin_account")
	f.fail(t, "PUT", path+"/admin", client, object{"admin": true}, 403, "user_required")

	f.fail(t, "POST", adminPath+"/deactivate", f.adminToken, nil, 409, "own_account")
	f.fail(t, "PUT", adminPath+"/admin", f.adminToken, object{"admin": false}, 409, "own_account")
	f.fail(t, "PUT", path+"/admin", f.adminToken, object{}, 400, "invalid_request")
	if got := f.call(t, "PUT", path+"/admin", f.adminToken, object{"admin": true}, 200); got["admin"] != true {
		t.Errorf("promoted user = %v", got)
	}
	f.fail(t, "GET", "/users/999", client, nil, 404, "not_found")
	f.fail(t, "POST", "/users/999/activate", client, nil, 404, "not_found")
}

func TestAPIClientCreatesPeopleWithoutDoorAccess(t *testing.T) {
	f := newAPIFixture(t, true)
	people := f.newClient(t, scopePeopleWrite)
	f.fail(t, "POST", "/users", people, object{"email": "a@example.com", "password": "pw", "permanent_access": false}, 403, "password_not_allowed")
	f.fail(t, "POST", "/users", people, object{"email": "a@example.com"}, 403, "insufficient_scope")
	f.fail(t, "POST", "/users", people, object{"email": "a@example.com", "permanent_access": true}, 403, "insufficient_scope")
	if _, err := f.store.UserByEmail("a@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused request created the person: %v", err)
	}

	f.call(t, "POST", "/users", people, object{"email": "a@example.com", "permanent_access": false}, 201)
	both := f.newClient(t, scopePeopleWrite, scopeAccessWrite)
	if got := f.call(t, "POST", "/users", both, object{"email": "b@example.com"}, 201); got["permanent_access"] != true {
		t.Errorf("person created with access:write = %v", got)
	}

	// Nobody can sign in with a password, but the SSO identity can be linked.
	for _, password := range []string{"", "pw"} {
		f.fail(t, "POST", "/auth/token", "", object{"email": "a@example.com", "password": password}, 401, "invalid_credentials")
	}
	assertSession(t, f.srv, login(t, f.srv, "a@example.com", ""), "web login", false)
	if _, err := f.store.LinkOIDCIdentity("https://sso.example.com", "a", "a@example.com"); err != nil {
		t.Errorf("link SSO identity: %v", err)
	}

	simple := newAPIFixture(t, false)
	simple.call(t, "POST", "/users", simple.newClient(t, scopePeopleWrite), object{"email": "a@example.com"}, 201)
}

// A token that could not be deleted must not work again after reactivation, so
// then the deactivation as a whole fails.
func TestAPIDeactivationRevokesTokensOrFails(t *testing.T) {
	f := newAPIFixture(t, true)
	path := fmt.Sprintf("/users/%d", f.user.ID)
	if err := f.store.db.Exec("CREATE TRIGGER keep_tokens BEFORE DELETE ON api_tokens BEGIN SELECT RAISE(ABORT, 'no'); END").Error; err != nil {
		t.Fatal(err)
	}
	f.fail(t, "POST", path+"/deactivate", f.adminToken, nil, 500, "internal_error")
	if got := f.call(t, "GET", path, f.adminToken, nil, 200); got["active"] != true {
		t.Errorf("user after the failed deactivation = %v", got)
	}

	if err := f.store.db.Exec("DROP TRIGGER keep_tokens").Error; err != nil {
		t.Fatal(err)
	}
	f.call(t, "POST", path+"/deactivate", f.adminToken, nil, 200)
	f.call(t, "POST", path+"/activate", f.adminToken, nil, 200)
	f.fail(t, "GET", "/me", f.userToken, nil, 401, "unauthorized")
}

func TestAPICardPolicy(t *testing.T) {
	f := newAPIFixture(t, true)
	client := f.newClient(t, scopeCardPolicyRead, scopeCardPolicyWrite)
	on, off := object{"pair": true, "label": true, "remove": true}, object{"pair": false, "label": false, "remove": false}

	f.call(t, "PUT", "/card-policy", client, object{"admins": on, "users": off, "max_active_cards": 2}, 200)
	policy := f.call(t, "GET", "/card-policy", client, nil, 200)
	if policy["max_active_cards"] != 2.0 || policy["users"].(object)["pair"] != false {
		t.Errorf("policy = %v", policy)
	}
	for _, body := range []object{
		{"admins": on, "users": on},
		{"admins": on, "max_active_cards": 0},
		{"admins": on, "users": object{"pair": true, "label": true}, "max_active_cards": 0},
		{"admins": on, "users": on, "max_active_cards": -1},
	} {
		f.fail(t, "PUT", "/card-policy", client, body, 400, "invalid_request")
	}

	path := fmt.Sprintf("/users/%d/card-permissions", f.user.ID)
	got := f.call(t, "PUT", path, client, object{"pair": true, "label": nil, "remove": false}, 200)
	if overrides, effective := got["overrides"].(object), got["effective"].(object); overrides["label"] != nil || effective["pair"] != true || effective["label"] != false {
		t.Errorf("card permissions = %v", got)
	}
	f.fail(t, "PUT", path, client, object{"pair": true, "label": nil}, 400, "invalid_request")
	f.fail(t, "PUT", path, client, object{"pair": true, "label": nil, "remove": nil, "x": nil}, 400, "invalid_request")
	f.call(t, "GET", path, client, nil, 200)
	f.fail(t, "PUT", "/users/999/card-permissions", client, off, 404, "not_found")
}

func TestAPILogs(t *testing.T) {
	f := newAPIFixture(t, true)
	client := f.newClient(t, scopeLogsRead)
	uid := "AA:11:22:33"
	for day := 1; day <= 3; day++ {
		at := time.Date(2026, 3, day, 12, 0, 0, 0, time.UTC)
		if err := f.store.CreateEntry(&Entry{UserID: &f.user.ID, CardUID: &uid, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
		if err := f.store.CreateCardRead(&CardRead{CardUID: uid, UserID: &f.user.ID, Accepted: true, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.CreateCardRead(&CardRead{CardUID: "BB:11", CreatedAt: time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)}); err != nil {
		t.Fatal(err)
	}

	// 13:00+01:00 is exactly the second entry, which a range start includes.
	query := "?" + url.Values{"from": {"2026-03-02T13:00:00+01:00"}, "until": {"2026-03-03T12:00:00Z"}, "user_id": {fmt.Sprint(f.user.ID)}}.Encode()
	entries := f.call(t, "GET", "/logs/entries"+query, client, nil, 200)
	if got := items(t, entries); len(got) != 1 || got[0]["created_at"] != "2026-03-02T12:00:00Z" || got[0]["method"] != "card" || entries["total"] != 1.0 {
		t.Errorf("filtered entries = %v", entries)
	}
	reads := f.call(t, "GET", "/logs/card-reads?per_page=1&page=2", client, nil, 200)
	if got := items(t, reads); len(got) != 1 || got[0]["result"] != "accepted" || reads["total"] != 4.0 {
		t.Errorf("second page of card reads = %v", reads)
	}
	denied := items(t, f.call(t, "GET", "/logs/card-reads?result=denied", client, nil, 200))
	if len(denied) != 1 || denied[0]["email"] != nil || denied[0]["user_id"] != nil {
		t.Errorf("denied card reads = %v", denied)
	}

	for path, want := range map[string]string{
		"/logs/entries.csv" + query:          "timestamp_utc,user,card_uid_prefix,source,api_client,api_client_id\n2026-03-02T12:00:00Z,user@example.com,AA,server,,\n",
		"/logs/card-reads.csv?result=denied": "timestamp_utc,user,card_uid_prefix,result,source\n2026-03-04T00:00:00Z,,BB,denied,server\n",
	} {
		if resp, body := f.request(t, "GET", path, client, nil); resp.StatusCode != 200 || string(body) != want {
			t.Errorf("%s = %d %q, want %q", path, resp.StatusCode, body, want)
		}
	}
	for _, path := range []string{
		"/logs/entries?result=denied", "/logs/entries?user_id=0", "/logs/entries?from=2026-03-02T13:00",
		"/logs/entries?from=", "/logs/card-reads?result=maybe", "/logs/entries.csv?page=1", "/logs/card-reads.csv?form=x",
		"/logs/entries?from=2026-03-02T00:00:00Z&until=2026-03-02T00:00:00Z",
	} {
		f.fail(t, "GET", path, client, nil, 400, "invalid_request")
	}
}

// Events that the controller reports can have no person, and the physical button
// is not a remote open.
func TestAPILogsOfControllerEvents(t *testing.T) {
	f := newAPIFixture(t, true)
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if _, err := f.store.SaveReportedEvents([]ReportedEvent{
		{Type: EntryManual, Accepted: true, At: at},
		{Type: EntryOffline, Card: "AA:11", Accepted: true, At: at.Add(time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateEntry(&Entry{UserID: &f.user.ID, CreatedAt: at.Add(2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}

	entries := items(t, f.call(t, "GET", "/logs/entries", f.adminToken, nil, 200))
	want := []object{
		{"method": "remote", "source": "server", "email": "user@example.com", "user_id": float64(f.user.ID), "uid_prefix": nil},
		{"method": "card", "source": "offline", "email": nil, "user_id": nil, "uid_prefix": "AA"},
		{"method": "button", "source": "manual", "email": nil, "user_id": nil, "uid_prefix": nil},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %v", entries)
	}
	for i, fields := range want {
		for name, value := range fields {
			if entries[i][name] != value {
				t.Errorf("entry %d: %s = %v, want %v", i, name, entries[i][name], value)
			}
		}
	}
	reads := items(t, f.call(t, "GET", "/logs/card-reads", f.adminToken, nil, 200))
	if len(reads) != 1 || reads[0]["source"] != "offline" || reads[0]["user_id"] != nil {
		t.Errorf("card reads = %v", reads)
	}
}

func TestAPITimeLimitedAccess(t *testing.T) {
	f := newAPIFixture(t, true)
	client := f.newClient(t, scopeAccessRead, scopeAccessWrite)
	if got := f.call(t, "PUT", fmt.Sprintf("/users/%d/access", f.user.ID), client, object{"permanent_access": false}, 200); got["permanent_access"] != false {
		t.Errorf("scheduled-only user = %v", got)
	}

	now := time.Now().Truncate(time.Second)
	window := func(from, until time.Duration) object {
		return object{"user_id": f.user.ID, "valid_from": now.Add(from), "valid_until": now.Add(until)}
	}
	grant := f.call(t, "POST", "/access-grants", client, window(-time.Hour, time.Hour), 201)
	if grant["state"] != "active" || grant["external"] != false || grant["email"] != "user@example.com" {
		t.Errorf("grant = %v", grant)
	}
	if got := f.call(t, "GET", "/me/door", f.userToken, nil, 200); got["can_open"] != true {
		t.Error("the entry window does not open the door")
	}
	if got := f.call(t, "POST", "/access-grants", client, window(time.Hour, 2*time.Hour), 201); got["state"] != "upcoming" {
		t.Errorf("future grant = %v", got)
	}
	if got := f.call(t, "POST", "/access-grants", client, window(-2*time.Hour, -time.Hour), 201); got["state"] != "ended" {
		t.Errorf("past grant = %v", got)
	}
	list := f.call(t, "GET", "/access-grants?per_page=1&page=2", client, nil, 200)
	if got := items(t, list); list["total"] != 2.0 || len(got) != 1 || got[0]["state"] != "upcoming" {
		t.Errorf("second page of grants = %v", list)
	}
	f.fail(t, "POST", "/access-grants", client, window(time.Hour, time.Hour), 400, "invalid_time_window")
	f.fail(t, "POST", "/access-grants", client, object{"user_id": 999, "valid_from": now, "valid_until": now.Add(time.Hour)}, 422, "unknown_user")
	grantPath := fmt.Sprintf("/access-grants/%v", grant["id"])
	f.call(t, "DELETE", grantPath, client, nil, 204)
	f.fail(t, "DELETE", grantPath, client, nil, 404, "not_found")

	schedule := object{
		"user_id": f.user.ID, "days_of_week": []string{"wednesday", "monday"}, "start_time": "09:00", "end_time": "17:00",
		"from_date": "2026-01-01", "to_date": "2999-12-31", "time_zone": "Europe/Budapest",
	}
	created := f.call(t, "POST", "/recurring-schedules", client, schedule, 201)
	if fmt.Sprint(created["days_of_week"]) != "[monday wednesday]" {
		t.Errorf("schedule = %v", created)
	}
	if got := f.call(t, "GET", "/recurring-schedules", client, nil, 200); got["total"] != 1.0 {
		t.Errorf("schedules = %v", got)
	}
	f.call(t, "DELETE", fmt.Sprintf("/recurring-schedules/%v", created["id"]), client, nil, 204)
	schedule["time_zone"] = "Mars/Olympus"
	f.fail(t, "POST", "/recurring-schedules", client, schedule, 400, "invalid_recurring_schedule")
	schedule["time_zone"] = "UTC"
	if err := f.store.SetUserActive(f.user.ID, false); err != nil {
		t.Fatal(err)
	}
	f.fail(t, "POST", "/recurring-schedules", client, schedule, 409, "inactive_user")
}

func TestAPIAccessSnapshotsMatchSpecification(t *testing.T) {
	f := newAPIFixture(t, true)
	now := time.Now().UTC()
	f.call(t, "PUT", "/access-grant-sets", externalTestToken, ExternalAccessGrantSetRequest{
		Source: "s", ScopeRef: "r", Revision: 1,
		Grants: []ExternalAccessGrant{{ExternalRef: "a", Email: f.user.Email, ValidFrom: now, ValidUntil: now.Add(time.Hour)}},
		RecurringSchedules: []ExternalRecurringAccessSchedule{{
			ExternalRef: "b", Email: f.user.Email, DaysOfWeek: []string{"monday"}, StartTime: "09:00", EndTime: "17:00",
			FromDate: "2026-01-01", ToDate: "2999-12-31", TimeZone: "UTC",
		}},
	}, 200)
	f.call(t, "GET", "/access-grant-sets?source=s&scope_ref=r", externalTestToken, nil, 200)
	if got := items(t, f.call(t, "GET", "/access-grants", f.adminToken, nil, 200)); len(got) != 1 || got[0]["external"] != true {
		t.Errorf("external grant = %v", got)
	}
}

func TestAPIClients(t *testing.T) {
	f := newAPIFixture(t, true)
	created := f.call(t, "POST", "/api-clients", f.adminToken, object{"name": "Archive", "scopes": []string{"logs:read", "logs:read"}, "expires_in_days": 1}, 201)
	secret := created["token"].(string)
	if scopes := created["scopes"].([]any); len(scopes) != 1 {
		t.Errorf("scopes = %v", scopes)
	}
	f.call(t, "GET", "/logs/entries", secret, nil, 200)
	clients := items(t, f.call(t, "GET", "/api-clients", f.adminToken, nil, 200))
	if len(clients) != 1 || clients[0]["last_used_at"] == nil || clients[0]["created_by_user_id"] != float64(f.admin.ID) {
		t.Errorf("clients = %v", clients)
	}
	path := fmt.Sprintf("/api-clients/%v", created["id"])
	f.call(t, "DELETE", path, f.adminToken, nil, 204)
	f.fail(t, "DELETE", path, f.adminToken, nil, 404, "not_found")
	f.fail(t, "GET", "/logs/entries", secret, nil, 401, "unauthorized")
	// The entry log keeps the IDs of revoked clients, so they are not reused.
	next := f.call(t, "POST", "/api-clients", f.adminToken, object{"name": "Archive", "scopes": []string{"logs:read"}}, 201)
	if next["id"] == created["id"] {
		t.Errorf("the ID %v of a revoked client was reused", next["id"])
	}

	f.fail(t, "POST", "/api-clients", f.adminToken, object{"name": "x", "scopes": []string{}}, 400, "invalid_scope")
	f.fail(t, "POST", "/api-clients", f.adminToken, object{"name": "x", "scopes": []string{"door:unlock"}}, 400, "invalid_scope")
	f.fail(t, "POST", "/api-clients", f.adminToken, object{"scopes": []string{"logs:read"}}, 400, "invalid_request")

	past := time.Now().Add(-time.Second)
	_, expired, err := f.store.CreateAPIClient("old", []string{scopeLogsRead}, f.admin.ID, &past)
	if err != nil {
		t.Fatal(err)
	}
	f.fail(t, "GET", "/logs/entries", expired, nil, 401, "unauthorized")
}

func TestAPISimpleMode(t *testing.T) {
	f := newAPIFixture(t, false)
	for name, operation := range f.spec.operations {
		if operation["x-advanced-mode"] != true {
			continue
		}
		method, path, _ := strings.Cut(name, " ")
		path = strings.Replace(path, "{id}", fmt.Sprint(f.user.ID), 1)
		token := f.adminToken
		if path == "/access-grant-sets" {
			token = externalTestToken
		}
		f.fail(t, method, path, token, object{"permanent_access": false}, 404, "advanced_mode_required")
	}
	f.fail(t, "POST", "/users", f.adminToken, object{"email": "x@example.com", "password": "x", "permanent_access": false}, 404, "advanced_mode_required")
	if got := f.call(t, "POST", "/users", f.adminToken, object{"email": "x@example.com", "password": "x"}, 201); got["permanent_access"] != true {
		t.Errorf("user in simple mode = %v", got)
	}
	if got := f.call(t, "GET", "/users", f.adminToken, nil, 200); got["total"] != 3.0 {
		t.Errorf("users = %v", got)
	}
	f.call(t, "POST", "/me/door/open", f.userToken, nil, 202)
}

func TestAPINeverReturnsSecrets(t *testing.T) {
	f := newAPIFixture(t, true)
	const uid = "AA:BB:CC:DD"
	card := seedCard(t, f.store, f.user.ID, uid, "Keys")
	if err := f.store.CreateCardRead(&CardRead{CardUID: uid, UserID: &f.user.ID, Accepted: true}); err != nil {
		t.Fatal(err)
	}
	cardUID := uid
	if err := f.store.CreateEntry(&Entry{UserID: &f.user.ID, CardUID: &cardUID}); err != nil {
		t.Fatal(err)
	}
	web := login(t, f.srv, "user@example.com", "user-pw")
	base, _ := url.Parse(f.srv.URL)
	secrets := []string{uid, hashCardUID(uid), f.user.PasswordHash, f.admin.PasswordHash, f.userToken, f.adminToken, hashAPISecret(f.userToken), web.Jar.Cookies(base)[0].Value}

	for name := range f.spec.operations {
		method, path, _ := strings.Cut(name, " ")
		if method != "GET" || path == "/access-grant-sets" || path == "/openapi.yaml" {
			continue
		}
		path = strings.NewReplacer("{id}", fmt.Sprint(f.user.ID), "{cardID}", fmt.Sprint(card.ID)).Replace(path)
		for _, token := range []string{f.adminToken, f.userToken} {
			resp, body := f.request(t, method, path, token, nil)
			if token == f.adminToken && resp.StatusCode != 200 {
				t.Errorf("%s = %d %s", name, resp.StatusCode, body)
			}
			for _, secret := range secrets {
				if bytes.Contains(body, []byte(secret)) {
					t.Errorf("%s exposes %q: %s", name, secret, body)
				}
			}
			if resp.Header.Get("Cache-Control") != "no-store" {
				t.Errorf("%s may be cached", name)
			}
		}
	}
}

func TestAPICORS(t *testing.T) {
	preflight := func(f *apiFixture, origin string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("OPTIONS", f.srv.URL+apiBasePath+"/me", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if got := preflight(newAPIFixture(t, true), "https://app.example.com"); got.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("cross-origin access should be off by default")
	}

	origins, err := parseAPIOrigins(" https://app.example.com/, http://localhost:5173 ,")
	if err != nil {
		t.Fatal(err)
	}
	f := newAPIFixture(t, true, origins...)
	for _, origin := range []string{"https://app.example.com", "http://localhost:5173"} {
		got := preflight(f, origin)
		if got.StatusCode != 204 || got.Header.Get("Access-Control-Allow-Origin") != origin || got.Header.Get("Access-Control-Allow-Credentials") != "" {
			t.Errorf("preflight from %s = %d %v", origin, got.StatusCode, got.Header)
		}
	}
	for _, origin := range []string{"https://evil.example.com", "http://app.example.com", "https://app.example.com:8443", "https://app.example.com.evil.com", "null"} {
		if got := preflight(f, origin); got.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("preflight from %s is allowed", origin)
		}
	}

	for _, value := range []string{"*", "https://*.example.com", "http://app.example.com", "https://app.example.com/path", "app.example.com"} {
		if _, err := parseAPIOrigins(value); err == nil {
			t.Errorf("parseAPIOrigins(%q) should fail", value)
		}
	}
}

func TestSSOCallbackCannotShadowAPI(t *testing.T) {
	for path, want := range map[string]bool{"/api/v1": true, "/api/v1/callback": true, "/api/auth/callback": false} {
		if got := reservedCallbackPath(path); got != want {
			t.Errorf("reservedCallbackPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestWebTokenManagement(t *testing.T) {
	f := newAPIFixture(t, true)
	web := login(t, f.srv, "user@example.com", "user-pw")
	status, body := send(t, web, "POST", f.srv.URL+"/htmx/account/tokens", url.Values{"name": {"<b>Phone</b>"}, "expires_in_days": {"30"}})
	start := strings.Index(body, apiTokenPrefix)
	if status != 200 || start < 0 || strings.Contains(body, "<b>Phone") {
		t.Fatalf("create token = %d %s", status, body)
	}
	secret, _, _ := strings.Cut(body[start:], `"`)
	f.call(t, "GET", "/me", secret, nil, 200)

	list := getBody(t, web, f.srv.URL+"/htmx/account/tokens")
	if strings.Contains(list, secret) || !strings.Contains(list, "Phone") {
		t.Errorf("token list = %s", list)
	}
	for _, form := range []url.Values{{"name": {"x"}}, {"name": {""}, "expires_in_days": {"7"}}, {"name": {"x"}, "expires_in_days": {"9999"}}} {
		if _, body := send(t, web, "POST", f.srv.URL+"/htmx/account/tokens", form); strings.Contains(body, apiTokenPrefix) {
			t.Errorf("token created from %v", form)
		}
	}

	tokens, err := f.store.APITokensByUser(f.user.ID)
	if err != nil || len(tokens) != 2 {
		t.Fatalf("tokens = %v, %v", tokens, err)
	}
	other := login(t, f.srv, "admin@example.com", "admin-pw")
	target := fmt.Sprintf("%s/htmx/account/tokens/%d", f.srv.URL, tokens[0].ID)
	send(t, other, "DELETE", target, nil)
	f.call(t, "GET", "/me", secret, nil, 200)
	send(t, web, "DELETE", target, nil)
	f.fail(t, "GET", "/me", secret, nil, 401, "unauthorized")
}

func TestAPIGuideListsEveryErrorCodeAndScope(t *testing.T) {
	guide, err := os.ReadFile("docs/api.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, known := range apiErrors {
		if !strings.Contains(string(guide), "`"+known.code+"`") {
			t.Errorf("docs/api.md does not mention the error code %s", known.code)
		}
	}
	for _, scope := range apiScopes {
		if !strings.Contains(string(guide), "`"+scope+"`") {
			t.Errorf("docs/api.md does not mention the scope %s", scope)
		}
	}
}
