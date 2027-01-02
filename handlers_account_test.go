package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// assertSession checks whether the client's next request is still accepted.
func assertSession(t *testing.T, srv *httptest.Server, client *http.Client, name string, wantActive bool) {
	t.Helper()
	noFollow := noRedirectClient()
	noFollow.Jar = client.Jar
	resp, err := noFollow.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("%s: get /: %v", name, err)
	}
	resp.Body.Close()
	if wantActive {
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", name, resp.StatusCode)
		}
		return
	}
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Errorf("%s: got %d to %q, want 303 to /login", name, resp.StatusCode, resp.Header.Get("Location"))
	}
}

// postAccount posts an account form and returns the rendered result. It fails if
// the response contains the client's session ID.
func postAccount(t *testing.T, srv *httptest.Server, client *http.Client, path string, form url.Values) string {
	t.Helper()
	resp, err := client.PostForm(srv.URL+path, form)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post %s: status = %d, want 200", path, resp.StatusCode)
	}
	base, _ := url.Parse(srv.URL)
	for _, c := range client.Jar.Cookies(base) {
		if c.Name == sessionCookie && strings.Contains(string(body), c.Value) {
			t.Errorf("post %s: response exposes the session ID", path)
		}
	}
	return string(body)
}

func passwordForm(current, next string) url.Values {
	return url.Values{
		"current_password": {current},
		"new_password":     {next},
		"confirm_password": {next},
	}
}

func TestRevokeOtherSessions(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "u@example.com", "pw", false)
	seedUser(t, store, "someone@example.com", "pw", false)

	current := login(t, srv, "u@example.com", "pw")
	phone := login(t, srv, "u@example.com", "pw")
	laptop := login(t, srv, "u@example.com", "pw")
	someone := login(t, srv, "someone@example.com", "pw")
	assertSession(t, srv, phone, "phone before", true)
	assertSession(t, srv, laptop, "laptop before", true)

	body := postAccount(t, srv, current, "/htmx/account/sessions/revoke-others", nil)
	if !strings.Contains(body, "other sessions have been signed out") {
		t.Errorf("missing confirmation, got: %s", body)
	}

	assertSession(t, srv, current, "current", true)
	assertSession(t, srv, phone, "phone", false)
	assertSession(t, srv, laptop, "laptop", false)
	assertSession(t, srv, someone, "another account", true)

	// The password is untouched, so signing in again works.
	assertSession(t, srv, login(t, srv, "u@example.com", "pw"), "new login", true)
}

func TestRevokeOtherSessionsRequiresLogin(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "u@example.com", "pw", false)
	client := login(t, srv, "u@example.com", "pw")

	resp, err := noRedirectClient().Post(srv.URL+"/htmx/account/sessions/revoke-others", "", nil)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("anonymous request: status = %d, want 303", resp.StatusCode)
	}
	assertSession(t, srv, client, "existing session", true)
}

// HTMX must navigate to the login page instead of swapping it into a fragment.
func TestRevokedSessionRedirectsHTMX(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "u@example.com", "pw", false)
	current := login(t, srv, "u@example.com", "pw")
	other := login(t, srv, "u@example.com", "pw")
	postAccount(t, srv, current, "/htmx/account/sessions/revoke-others", nil)

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/htmx/account/password", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("HX-Request", "true")
	resp, err := other.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("HX-Redirect") != "/login" {
		t.Errorf("got %d with HX-Redirect %q, want 401 to /login", resp.StatusCode, resp.Header.Get("HX-Redirect"))
	}
	if len(body) != 0 {
		t.Errorf("unexpected body: %s", body)
	}
}

func TestRevokeOtherSessionsSSO(t *testing.T) {
	provider := newFakeOIDCProvider(t)
	srv, store := newOIDCTestServer(t, provider, "")
	seedUser(t, store, "person@example.com", "local-password", false)
	provider.setIdentity(fakeOIDCIdentity{subject: "stable-subject", email: "person@example.com", verified: true})

	ssoLogin := func() *http.Client {
		client := oidcLoginClient(t, srv)
		resp, err := client.Get(srv.URL + "/sso/login")
		if err != nil {
			t.Fatalf("SSO login: %v", err)
		}
		resp.Body.Close()
		return client
	}
	current := ssoLogin()
	otherSSO := ssoLogin()
	otherLocal := login(t, srv, "person@example.com", "local-password")
	assertSession(t, srv, otherSSO, "other SSO session before", true)
	assertSession(t, srv, otherLocal, "other password session before", true)

	postAccount(t, srv, current, "/htmx/account/sessions/revoke-others", nil)

	assertSession(t, srv, current, "current SSO session", true)
	assertSession(t, srv, otherSSO, "other SSO session", false)
	assertSession(t, srv, otherLocal, "other password session", false)
}

func TestPasswordChangeRevokesOtherSessions(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "u@example.com", "old", false)
	seedUser(t, store, "someone@example.com", "pw", false)

	current := login(t, srv, "u@example.com", "old")
	phone := login(t, srv, "u@example.com", "old")
	laptop := login(t, srv, "u@example.com", "old")
	someone := login(t, srv, "someone@example.com", "pw")

	// A rejected change must not sign anything out.
	body := postAccount(t, srv, current, "/htmx/account/password", passwordForm("wrong", "new"))
	if !strings.Contains(body, "Current password is incorrect") {
		t.Errorf("missing error, got: %s", body)
	}
	assertSession(t, srv, phone, "phone after rejected change", true)
	assertSession(t, srv, laptop, "laptop after rejected change", true)

	body = postAccount(t, srv, current, "/htmx/account/password", passwordForm("old", "new"))
	if !strings.Contains(body, "Password changed") {
		t.Errorf("missing confirmation, got: %s", body)
	}
	assertSession(t, srv, current, "current", true)
	assertSession(t, srv, phone, "phone", false)
	assertSession(t, srv, laptop, "laptop", false)
	assertSession(t, srv, someone, "another account", true)

	assertSession(t, srv, login(t, srv, "u@example.com", "old"), "old password", false)
	assertSession(t, srv, login(t, srv, "u@example.com", "new"), "new password", true)
}

// If the other sessions cannot be revoked, the password must stay unchanged.
func TestSetUserPasswordIsAtomic(t *testing.T) {
	store := newTestStore(t)
	u := seedUser(t, store, "u@example.com", "old", false)
	if err := store.db.Migrator().DropTable(&Session{}); err != nil {
		t.Fatalf("drop sessions: %v", err)
	}

	if err := store.SetUserPassword(u.ID, "new-hash", credential{sessionID: "keep"}); err == nil {
		t.Fatal("expected an error when sessions cannot be revoked")
	}
	got, err := store.UserByID(u.ID)
	if err != nil {
		t.Fatalf("reload user: %v", err)
	}
	if got.PasswordHash != u.PasswordHash {
		t.Error("password changed although the sessions were not revoked")
	}
}

func TestSetUserPasswordUnknownUser(t *testing.T) {
	store := newTestStore(t)
	if err := store.SetUserPassword(999, "hash", credential{sessionID: "keep"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("error = %v, want ErrNotFound", err)
	}
}

func TestPasswordChangeAttemptsAreLimited(t *testing.T) {
	f := newAPIFixture(t, true)
	client := login(t, f.srv, "user@example.com", "user-pw")
	change := func(form url.Values, want string) {
		t.Helper()
		if body := postAccount(t, f.srv, client, "/htmx/account/password", form); !strings.Contains(body, want) {
			t.Fatalf("password change: want %q, got: %s", want, body)
		}
	}

	for range passwordAttempts - 1 {
		change(passwordForm("wrong", "new-pw"), "Current password is incorrect.")
	}
	change(passwordForm("user-pw", "user-pw"), "Password changed.") // success starts over

	// Incomplete forms are not guesses.
	for range passwordAttempts {
		change(passwordForm("", "new-pw"), "All password fields are required.")
	}
	// Neither is a new password that is refused.
	for range passwordAttempts + 1 {
		change(passwordForm("user-pw", strings.Repeat("x", 73)), "The new password is too long.")
	}
	for range passwordAttempts {
		change(passwordForm("wrong", "new-pw"), "Current password is incorrect.")
	}
	change(passwordForm("user-pw", "new-pw"), "Too many attempts. Try again in 15 minutes.")

	// The API shares the count, and signing in is counted apart.
	f.fail(t, "PUT", "/me/password", f.newToken(t, f.user), object{"current_password": "user-pw", "new_password": "x"}, 429, "rate_limited")
	assertSession(t, f.srv, login(t, f.srv, "user@example.com", "user-pw"), "new login", true)
}
