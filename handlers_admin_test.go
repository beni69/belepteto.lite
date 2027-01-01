package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestAdminCreateUser(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.PostForm(srv.URL+"/htmx/admin/users", url.Values{
		"email":            {"new@example.com"},
		"password":         {"secret"},
		"permanent_access": {"on"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "User registered: new@example.com") {
		t.Errorf("response fragment should confirm the new user, got: %s", body)
	}
	if got := resp.Header.Get("HX-Trigger"); got != "user-created" {
		t.Errorf("HX-Trigger = %q, want user-created", got)
	}

	// New user can log in.
	u, err := store.UserByEmail("new@example.com")
	if err != nil {
		t.Fatalf("new user not persisted: %v", err)
	}
	if u.Admin {
		t.Errorf("new user should not be admin by default")
	}
	if !u.PermanentAccess {
		t.Errorf("checked access switch should create an always-allowed user")
	}
	resp, err = admin.Get(srv.URL + "/htmx/admin/users")
	if err != nil {
		t.Fatalf("refresh user list: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "new@example.com") {
		t.Fatalf("refreshed user list omitted created user: %s", body)
	}
	if strings.Contains(string(body), `id="user-list"`) {
		t.Error("user-list response must leave the persistent HTMX target in place")
	}
}

func TestAdminUserListFilters(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	seedUser(t, store, "alice@example.com", "pw", false)
	scheduled := seedUser(t, store, "scheduled@example.com", "pw", false)
	inactive := seedUser(t, store, "inactive@example.com", "pw", false)
	if err := store.SetUserPermanentAccess(scheduled.ID, false); err != nil {
		t.Fatalf("make user scheduled-only: %v", err)
	}
	if err := store.SetUserActive(inactive.ID, false); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("get admin page: %v", err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin page status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(page), `<option value="active" selected>Active users</option>`) {
		t.Error("People status filter should default to active users")
	}

	tests := []struct {
		name    string
		query   string
		want    []string
		missing []string
	}{
		{
			name:    "active by default",
			query:   "",
			want:    []string{"admin@example.com", "alice@example.com", "scheduled@example.com"},
			missing: []string{"inactive@example.com"},
		},
		{
			name:  "all statuses",
			query: "?status=all",
			want:  []string{"admin@example.com", "alice@example.com", "scheduled@example.com", "inactive@example.com"},
		},
		{
			name:    "case-insensitive email search",
			query:   "?search=ALICE",
			want:    []string{"alice@example.com"},
			missing: []string{"admin@example.com", "scheduled@example.com", "inactive@example.com"},
		},
		{
			name:    "deactivated users",
			query:   "?status=inactive",
			want:    []string{"inactive@example.com"},
			missing: []string{"admin@example.com", "alice@example.com", "scheduled@example.com"},
		},
		{
			name:    "admin role",
			query:   "?role=admin",
			want:    []string{"admin@example.com"},
			missing: []string{"alice@example.com", "scheduled@example.com", "inactive@example.com"},
		},
		{
			name:    "scheduled access",
			query:   "?access=scheduled",
			want:    []string{"scheduled@example.com"},
			missing: []string{"admin@example.com", "alice@example.com", "inactive@example.com"},
		},
		{
			name:    "combined filters",
			query:   "?status=inactive&role=user&access=always",
			want:    []string{"inactive@example.com"},
			missing: []string{"admin@example.com", "alice@example.com", "scheduled@example.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := admin.Get(srv.URL + "/htmx/admin/users" + tt.query)
			if err != nil {
				t.Fatalf("get filtered user list: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", resp.StatusCode, body)
			}
			for _, email := range tt.want {
				if !strings.Contains(string(body), email) {
					t.Errorf("filtered list missing %q: %s", email, body)
				}
			}
			for _, email := range tt.missing {
				if strings.Contains(string(body), email) {
					t.Errorf("filtered list unexpectedly contains %q: %s", email, body)
				}
			}
		})
	}
}

func TestAdminCreateUserDuplicateEmail(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	seedUser(t, store, "taken@example.com", "pw", false)
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.PostForm(srv.URL+"/htmx/admin/users", url.Values{
		"email":    {"TAKEN@example.com"},
		"password": {"secret"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "already exists") {
		t.Errorf("expected duplicate error, got: %s", body)
	}
	if got := resp.Header.Get("HX-Trigger"); got != "" {
		t.Errorf("duplicate create should not trigger refresh/reset, HX-Trigger = %q", got)
	}
}

func TestAdminCreateScheduledOnlyUser(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.PostForm(srv.URL+"/htmx/admin/users", url.Values{
		"email":    {"scheduled@example.com"},
		"password": {"secret"},
	})
	if err != nil {
		t.Fatalf("create scheduled-only user: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	created, err := store.UserByEmail("scheduled@example.com")
	if err != nil {
		t.Fatalf("load created user: %v", err)
	}
	if created.PermanentAccess {
		t.Fatal("unchecked access switch should create a scheduled-only user")
	}

	resp, err = admin.Get(srv.URL + "/htmx/admin/access-grant-users")
	if err != nil {
		t.Fatalf("refresh access-grant selector: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "scheduled@example.com — scheduled times only") {
		t.Errorf("selector did not include new scheduled-only user: %s", body)
	}
}

func TestAdminAccessSwitchDefaultsToAlwaysAllowed(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("get admin page: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `name="permanent_access" role="switch" checked`) {
		t.Fatalf("always-allowed switch should be checked by default: %s", body)
	}
}

func TestAdminCreateAdminUser(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.PostForm(srv.URL+"/htmx/admin/users", url.Values{
		"email":            {"admin2@example.com"},
		"password":         {"secret"},
		"admin":            {"on"},
		"permanent_access": {"on"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	resp.Body.Close()

	u, err := store.UserByEmail("admin2@example.com")
	if err != nil {
		t.Fatalf("not persisted: %v", err)
	}
	if !u.Admin {
		t.Errorf("user should be admin")
	}
}

func TestAdminCanGrantAndRevokeAdminPrivileges(t *testing.T) {
	srv, store := authTestServer(t)
	me := seedUser(t, store, "admin@example.com", "pw", true)
	target := seedUser(t, store, "target@example.com", "pw", false)
	admin := login(t, srv, "admin@example.com", "pw")
	targetClient := login(t, srv, "target@example.com", "pw")
	roleURL := fmt.Sprintf("%s/htmx/admin/users/%d/admin", srv.URL, target.ID)

	resp, err := admin.PostForm(fmt.Sprintf("%s/htmx/admin/users/%d/admin", srv.URL, me.ID), url.Values{
		"admin": {"false"},
	})
	if err != nil {
		t.Fatalf("attempt to demote self: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("self-demotion status = %d, want 400", resp.StatusCode)
	}

	resp, err = admin.Get(srv.URL + "/htmx/admin/users")
	if err != nil {
		t.Fatalf("load admin user list: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), fmt.Sprintf(`hx-post="/htmx/admin/users/%d/admin"`, target.ID)) {
		t.Error("admin user list should offer a role control for the other user")
	}
	if strings.Contains(string(body), fmt.Sprintf(`hx-post="/htmx/admin/users/%d/admin"`, me.ID)) {
		t.Error("admin user list should not show a role control for the current admin")
	}
	if !strings.Contains(string(body), fmt.Sprintf(`hx-post="/htmx/admin/users/%d/deactivate"`, target.ID)) {
		t.Error("admin user list should offer deactivating the other user")
	}
	if strings.Contains(string(body), fmt.Sprintf(`hx-post="/htmx/admin/users/%d/deactivate"`, me.ID)) {
		t.Error("admin user list should not offer deactivating the current admin")
	}

	resp, err = targetClient.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("check target's initial admin access: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("regular user /admin status = %d, want 403", resp.StatusCode)
	}

	resp, err = admin.PostForm(roleURL, url.Values{"admin": {"true"}})
	if err != nil {
		t.Fatalf("grant admin privileges: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grant admin status = %d, want 200: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("HX-Trigger"); got != "user-updated" {
		t.Errorf("grant admin HX-Trigger = %q, want user-updated", got)
	}
	if !strings.Contains(string(body), "Revoke admin privileges") {
		t.Errorf("promoted user row should offer revoking admin privileges: %s", body)
	}

	resp, err = targetClient.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("check promoted user's admin access: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("promoted user /admin status = %d, want 200", resp.StatusCode)
	}

	resp, err = admin.PostForm(roleURL, url.Values{"admin": {"false"}})
	if err != nil {
		t.Fatalf("revoke admin privileges: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke admin status = %d, want 200: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "Grant admin privileges") {
		t.Errorf("demoted user row should offer granting admin privileges: %s", body)
	}
	// The toggle must point at the actions it collapses on narrow screens.
	menuID := fmt.Sprintf("user-more-actions-%d", target.ID)
	if !strings.Contains(string(body), `aria-expanded="false" aria-controls="`+menuID+`"`) || !strings.Contains(string(body), `id="`+menuID+`"`) {
		t.Errorf("user row should have a toggle for %s: %s", menuID, body)
	}

	resp, err = targetClient.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("check demoted user's admin access: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("demoted user /admin status = %d, want 403", resp.StatusCode)
	}
	resp, err = targetClient.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("check demoted user's regular access: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("demoted user home status = %d, want 200", resp.StatusCode)
	}
}

func TestAdminEndpointsForbiddenForNonAdmin(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "user@example.com", "pw", false)
	user := login(t, srv, "user@example.com", "pw")

	resp, err := user.PostForm(srv.URL+"/htmx/admin/users", url.Values{
		"email":    {"x@example.com"},
		"password": {"secret"},
	})
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("non-admin create: status = %d, want 403", resp.StatusCode)
	}

	resp, err = user.PostForm(srv.URL+"/htmx/admin/users/1/admin", url.Values{
		"admin": {"true"},
	})
	if err != nil {
		t.Fatalf("post admin role update: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("non-admin role update: status = %d, want 403", resp.StatusCode)
	}
}

func TestAdminDeactivateRemovesSessions(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	target := seedUser(t, store, "target@example.com", "pw", false)

	// Target logs in and has a working session.
	targetClient := login(t, srv, "target@example.com", "pw")
	resp, _ := targetClient.Get(srv.URL + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("target should have access before deactivation")
	}

	// Admin deactivates the target.
	admin := login(t, srv, "admin@example.com", "pw")
	resp, err := admin.Post(
		fmt.Sprintf("%s/htmx/admin/users/%d/deactivate", srv.URL, target.ID), "", nil)
	if err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deactivate status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "Inactive") {
		t.Errorf("row should show Inactive, got: %s", body)
	}

	// Target's session is now invalid.
	noFollow := &http.Client{Jar: targetClient.Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, _ = noFollow.Get(srv.URL + "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("deactivated target session: status = %d, want 303", resp.StatusCode)
	}
}

func TestAdminReactivate(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	target := seedUser(t, store, "target@example.com", "pw", false)
	if err := store.SetUserActive(target.ID, false); err != nil {
		t.Fatalf("pre-deactivate: %v", err)
	}

	admin := login(t, srv, "admin@example.com", "pw")
	resp, err := admin.Post(
		fmt.Sprintf("%s/htmx/admin/users/%d/activate", srv.URL, target.ID), "", nil)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "Active") {
		t.Errorf("row should show Active, got: %s", body)
	}
}

func TestAdminCannotDeactivateSelf(t *testing.T) {
	srv, store := authTestServer(t)
	me := seedUser(t, store, "admin@example.com", "pw", true)
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.Post(
		fmt.Sprintf("%s/htmx/admin/users/%d/deactivate", srv.URL, me.ID), "", nil)
	if err != nil {
		t.Fatalf("deactivate self: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("self-deactivate: status = %d, want 400", resp.StatusCode)
	}
}

func TestAdminUserRowKeepsPairingProgress(t *testing.T) {
	srv, store, svc := authTestServerWithServices(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	target := seedUser(t, store, "target@example.com", "pw", false)
	admin := login(t, srv, "admin@example.com", "pw")
	pollURL := fmt.Sprintf(`hx-get="/htmx/admin/users/%d/pair/status"`, target.ID)
	startURL := fmt.Sprintf(`hx-post="/htmx/admin/users/%d/pair"`, target.ID)

	// Both the replaced row and the reloaded list must match the pairing state.
	check := func(step string, waiting bool) {
		t.Helper()
		row, err := admin.PostForm(fmt.Sprintf("%s/htmx/admin/users/%d/admin", srv.URL, target.ID), url.Values{"admin": {"false"}})
		if err != nil {
			t.Fatalf("%s: update row: %v", step, err)
		}
		list, err := admin.Get(srv.URL + "/htmx/admin/users")
		if err != nil {
			t.Fatalf("%s: load list: %v", step, err)
		}
		for name, resp := range map[string]*http.Response{"row": row, "list": list} {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if got := strings.Contains(string(body), pollURL); got != waiting {
				t.Errorf("%s: %s polls pairing = %v, want %v", step, name, got, waiting)
			}
			if got := strings.Contains(string(body), startURL); got == waiting {
				t.Errorf("%s: %s offers pairing = %v, want %v", step, name, got, !waiting)
			}
		}
	}

	check("before pairing", false)
	svc.access.StartAdminPairing(target.ID)
	check("while pairing", true)
	svc.access.onTimeout(target.ID)
	check("after timeout", false)
}

func TestAdminCanRenameAndUnpairUserCard(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	owner := seedUser(t, store, "owner@example.com", "pw", false)
	card := seedCard(t, store, owner.ID, "aa:bb:cc:01", "front door")
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.Get(srv.URL + "/htmx/admin/users")
	if err != nil {
		t.Fatalf("load admin user list: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "front door") || !strings.Contains(string(body), "AA") {
		t.Fatalf("admin card list missing label or safe UID prefix: %s", body)
	}
	if strings.Contains(string(body), card.CardUID) {
		t.Fatalf("admin HTML must not expose the stored card hash")
	}

	resp, err = admin.PostForm(fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d/relabel", srv.URL, owner.ID, card.ID), url.Values{
		"label": {"back door"},
	})
	if err != nil {
		t.Fatalf("relabel card: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "back door") {
		t.Fatalf("relabel response = %d/%s", resp.StatusCode, body)
	}
	updated, err := store.CardsByUser(owner.ID)
	if err != nil || len(updated) != 1 || updated[0].Label != "back door" {
		t.Fatalf("stored card after relabel = %+v, err = %v", updated, err)
	}

	req, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d", srv.URL, owner.ID, card.ID), nil)
	resp, err = admin.Do(req)
	if err != nil {
		t.Fatalf("unpair card: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "No cards paired yet") {
		t.Fatalf("unpair response = %d/%s", resp.StatusCode, body)
	}
	if cards, _ := store.CardsByUser(owner.ID); len(cards) != 0 {
		t.Fatalf("unpaired card remains in store: %+v", cards)
	}
}

func TestAdminCardManagementIsAdminOnlyAndOwnerScoped(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	owner := seedUser(t, store, "owner@example.com", "pw", false)
	other := seedUser(t, store, "other@example.com", "pw", false)
	card := seedCard(t, store, owner.ID, "aa:bb:cc:02", "owned")

	user := login(t, srv, "owner@example.com", "pw")
	resp, err := user.PostForm(fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d/relabel", srv.URL, owner.ID, card.ID), url.Values{
		"label": {"unauthorized"},
	})
	if err != nil {
		t.Fatalf("non-admin relabel: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin relabel status = %d, want 403", resp.StatusCode)
	}

	admin := login(t, srv, "admin@example.com", "pw")
	req, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d", srv.URL, other.ID, card.ID), nil)
	resp, err = admin.Do(req)
	if err != nil {
		t.Fatalf("cross-owner unpair: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-owner unpair status = %d, want 404", resp.StatusCode)
	}
	resp, err = admin.PostForm(
		fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d/suspend", srv.URL, other.ID, card.ID), url.Values{})
	if err != nil {
		t.Fatalf("cross-owner suspend: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-owner suspend status = %d, want 404", resp.StatusCode)
	}
	cards, err := store.CardsByUser(owner.ID)
	if err != nil || len(cards) != 1 || !cards[0].Active || cards[0].AdminSuspended {
		t.Fatalf("owner card should remain active after cross-owner suspend: %+v, err = %v", cards, err)
	}
}
