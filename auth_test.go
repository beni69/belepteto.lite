package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// authTestServer returns a running server plus its store so tests can seed users.
func authTestServer(t *testing.T) (*httptest.Server, *Store) {
	t.Helper()
	srv, store, _ := authTestServerWithServices(t)
	return srv, store
}

// authTestServerWithServices also returns the MQTT services, so tests can
// observe what the server publishes to the controller.
func authTestServerWithServices(t *testing.T) (*httptest.Server, *Store, testServices) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tmpl, err := LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	store := newTestStore(t)
	svc := newTestServices(t, store)
	srv := httptest.NewServer(newRouter(logger, tmpl, store, svc.access, svc.dbsync, "", nil, true, nil))
	t.Cleanup(srv.Close)
	return srv, store, svc
}

func seedUser(t *testing.T, store *Store, email, password string, admin bool) *User {
	t.Helper()
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	u := &User{Email: email, PasswordHash: hash, Admin: admin, Active: true}
	if err := store.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u
}

// login posts credentials using a cookie-jar client and returns that client,
// which now carries the session cookie.
func login(t *testing.T, srv *httptest.Server, email, password string) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.PostForm(srv.URL+"/login", url.Values{
		"email":    {email},
		"password": {password},
	})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	return client
}

func TestLoginWrongPassword(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "u@example.com", "correct-horse", false)

	client := noRedirectClient()
	resp, err := client.PostForm(srv.URL+"/login", url.Values{
		"email":    {"u@example.com"},
		"password": {"wrong"},
	})
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
	if !strings.Contains(string(body), "Invalid email or password") {
		t.Errorf("expected error message in body")
	}
	if len(resp.Cookies()) > 0 && resp.Cookies()[0].Value != "" {
		t.Errorf("no session cookie should be set on failed login")
	}
}

func TestLoginSuccessGrantsAccess(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "u@example.com", "correct-horse", false)

	client := login(t, srv, "u@example.com", "correct-horse")

	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / after login: status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "My cards") {
		t.Errorf("home page not rendered after login")
	}
}

func TestAdminGating(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "user@example.com", "pw", false)
	seedUser(t, store, "admin@example.com", "pw", true)

	// Regular user is forbidden from /admin.
	userClient := login(t, srv, "user@example.com", "pw")
	resp, err := userClient.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("get /admin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("non-admin /admin: status = %d, want 403", resp.StatusCode)
	}

	// Admin user gets in.
	adminClient := login(t, srv, "admin@example.com", "pw")
	resp, err = adminClient.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("get /admin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("admin /admin: status = %d, want 200", resp.StatusCode)
	}
}

func TestDeactivatedUserCannotLogIn(t *testing.T) {
	srv, store := authTestServer(t)
	u := seedUser(t, store, "u@example.com", "pw", false)
	u.Active = false
	if err := store.db.Save(u).Error; err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	client := noRedirectClient()
	resp, err := client.PostForm(srv.URL+"/login", url.Values{
		"email":    {"u@example.com"},
		"password": {"pw"},
	})
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("deactivated login: status = %d, want 401", resp.StatusCode)
	}
}

func TestDeactivationInvalidatesSession(t *testing.T) {
	srv, store := authTestServer(t)
	u := seedUser(t, store, "u@example.com", "pw", false)

	client := login(t, srv, "u@example.com", "pw")

	// Confirm access works first.
	resp, _ := client.Get(srv.URL + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected access before deactivation")
	}

	// Deactivate the user; their existing session must stop working.
	u.Active = false
	if err := store.db.Save(u).Error; err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	noFollow := &http.Client{Jar: client.Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, _ = noFollow.Get(srv.URL + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("deactivated session: status = %d, want 303 redirect to login", resp.StatusCode)
	}
}

func TestLogout(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "u@example.com", "pw", false)
	client := login(t, srv, "u@example.com", "pw")

	resp, err := client.Post(srv.URL+"/logout", "", nil)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	resp.Body.Close()

	noFollow := &http.Client{Jar: client.Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, _ = noFollow.Get(srv.URL + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("after logout: status = %d, want 303", resp.StatusCode)
	}
}

// postLogin returns the response to a login and its body.
func postLogin(t *testing.T, srv *httptest.Server, email, password string) (*http.Response, string) {
	t.Helper()
	resp, err := noRedirectClient().PostForm(srv.URL+"/login", url.Values{
		"email":    {email},
		"password": {password},
	})
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func TestLoginAttemptsAreLimited(t *testing.T) {
	f := newAPIFixture(t, true)
	attempt := func(email, password string, want int) {
		t.Helper()
		if resp, _ := postLogin(t, f.srv, email, password); resp.StatusCode != want {
			t.Fatalf("login as %q = %d, want %d", email, resp.StatusCode, want)
		}
	}

	session := login(t, f.srv, "user@example.com", "user-pw")
	for range passwordAttempts - 1 {
		attempt("user@example.com", "wrong", http.StatusUnauthorized)
	}
	attempt("user@example.com", "user-pw", http.StatusSeeOther) // success starts over

	for range passwordAttempts {
		attempt("user@example.com", "wrong", http.StatusUnauthorized)
	}
	resp, body := postLogin(t, f.srv, "user@example.com", "user-pw")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Errorf("login over the limit = %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if len(resp.Cookies()) > 0 {
		t.Error("login over the limit sets a cookie")
	}
	if !strings.Contains(body, "Too many login attempts. Try again in 15 minutes.") || !strings.Contains(body, `action="/login"`) {
		t.Errorf("login over the limit does not show the form with the reason, got: %s", body)
	}
	attempt(" USER@example.com", "user-pw", http.StatusTooManyRequests)

	// The API shares the count. Sessions and other accounts are not affected.
	f.fail(t, "POST", "/auth/token", "", object{"email": "user@example.com", "password": "user-pw"}, 429, "rate_limited")
	assertSession(t, f.srv, session, "existing session", true)
	attempt("admin@example.com", "admin-pw", http.StatusSeeOther)

	// An email without an account is limited too, which hides that it has none.
	for range passwordAttempts {
		attempt("nobody@example.com", "x", http.StatusUnauthorized)
	}
	attempt("nobody@example.com", "x", http.StatusTooManyRequests)
}

func TestTryAgainIn(t *testing.T) {
	for wait, want := range map[time.Duration]string{
		time.Second:      "Try again in 1 minute.",
		time.Minute:      "Try again in 1 minute.",
		61 * time.Second: "Try again in 2 minutes.",
		15 * time.Minute: "Try again in 15 minutes.",
	} {
		if got := tryAgainIn(wait); got != want {
			t.Errorf("tryAgainIn(%v) = %q, want %q", wait, got, want)
		}
	}
}

func TestLoginPageRenderFailure(t *testing.T) {
	s := &server{logger: slog.New(slog.DiscardHandler), tmpl: &Templates{}}
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		rec := httptest.NewRecorder()
		s.renderLogin(rec, status, "")
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("failed render with status %d = %d, want 500", status, rec.Code)
		}
	}
}

// The password check must take equally long whether or not the account exists.
func TestSignInHash(t *testing.T) {
	for name, user := range map[string]*User{
		"unknown":  nil,
		"inactive": {PasswordHash: "hash"},
		"SSO only": {Active: true},
	} {
		if hash, ok := signInHash(user); hash != dummyPasswordHash || ok {
			t.Errorf("%s: signInHash = %q, %v, want the dummy and false", name, hash, ok)
		}
	}
	if hash, ok := signInHash(&User{Active: true, PasswordHash: "hash"}); hash != "hash" || !ok {
		t.Errorf("active user: signInHash = %q, %v", hash, ok)
	}

	hashed, err := HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := bcrypt.Cost([]byte(hashed))
	if got, err := bcrypt.Cost([]byte(dummyPasswordHash)); err != nil || got != want {
		t.Errorf("dummy hash cost = %d, %v, want %d", got, err, want)
	}
}
