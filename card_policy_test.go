package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func setCardPolicy(t *testing.T, store *Store, policy CardPolicy) {
	t.Helper()
	if err := store.SetCardPolicy(policy); err != nil {
		t.Fatalf("SetCardPolicy: %v", err)
	}
}

// setCardLimit keeps every permission allowed and only sets the limit.
func setCardLimit(t *testing.T, store *Store, limit int) {
	t.Helper()
	policy := defaultCardPolicy()
	policy.MaxActiveCards = limit
	setCardPolicy(t, store, policy)
}

func activeCardCount(t *testing.T, store *Store, userID uint) int {
	t.Helper()
	cards, err := store.CardsByUser(userID)
	if err != nil {
		t.Fatalf("CardsByUser: %v", err)
	}
	return CardPolicy{}.UsageOf(cards).Active
}

// send makes a request with an optional form body and returns status and body.
func send(t *testing.T, client *http.Client, method, target string, form url.Values) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestCardPermissionsCombineRoleDefaultsAndOverrides(t *testing.T) {
	yes, no := true, false
	policy := CardPolicy{
		Admins: CardPermissions{Pair: true, Label: false, Remove: true},
		Users:  CardPermissions{Pair: false, Label: true, Remove: false},
	}
	for _, tt := range []struct {
		name string
		user User
		want CardPermissions
	}{
		{"user default", User{}, policy.Users},
		{"admin default", User{Admin: true}, policy.Admins},
		{"user override", User{CardOverrides: CardOverrides{Pair: &yes, Label: &no}}, CardPermissions{Pair: true}},
		{"admin override", User{Admin: true, CardOverrides: CardOverrides{Remove: &no}}, CardPermissions{Pair: true}},
	} {
		if got := policy.PermissionsFor(&tt.user); got != tt.want {
			t.Errorf("%s: permissions = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

func TestCardPolicyDefaultsAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.db")
	open := func() (*Store, func()) {
		store, err := OpenStore(path)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		return store, func() {
			if db, err := store.db.DB(); err == nil {
				_ = db.Close()
			}
		}
	}

	store, closeStore := open()
	got, err := store.CardPolicy()
	if err != nil || got != defaultCardPolicy() || got.MaxActiveCards != 0 {
		t.Fatalf("fresh policy = %+v, %v; want everything allowed", got, err)
	}
	user := seedUser(t, store, "u@example.com", "pw", false)
	no := false
	if err := store.SetUserCardOverrides(user.ID, CardOverrides{Label: &no}); err != nil {
		t.Fatalf("SetUserCardOverrides: %v", err)
	}
	want := CardPolicy{Users: CardPermissions{Label: true}, MaxActiveCards: 3}
	setCardLimit(t, store, 9) // the second save must replace the first
	setCardPolicy(t, store, want)
	// The policy shares its table with the mode, and must not affect it.
	if resolveMode(t, store, false) {
		t.Error("saving a card policy should not enable advanced mode")
	}
	closeStore()

	store, closeStore = open()
	defer closeStore()
	if got, err := store.CardPolicy(); err != nil || got != want {
		t.Errorf("reloaded policy = %+v, %v; want %+v", got, err, want)
	}
	user, err = store.UserByID(user.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if o := user.CardOverrides; o.Pair != nil || o.Label == nil || *o.Label || o.Remove != nil {
		t.Errorf("reloaded overrides = %+v, want only label blocked", o)
	}
	if err := store.SetUserCardOverrides(user.ID, CardOverrides{}); err != nil {
		t.Fatalf("clear overrides: %v", err)
	}
	if user, _ = store.UserByID(user.ID); user.CardOverrides != (CardOverrides{}) {
		t.Errorf("cleared overrides = %+v, want none", user.CardOverrides)
	}
	if err := store.SetUserCardOverrides(999, CardOverrides{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("overrides for a missing user: err = %v, want ErrNotFound", err)
	}
}

func TestPairCardChecksPermissionAndLimit(t *testing.T) {
	store := newTestStore(t)
	user := seedUser(t, store, "u@example.com", "pw", false)
	policy := defaultCardPolicy()
	policy.Users.Pair = false
	policy.MaxActiveCards = 1
	setCardPolicy(t, store, policy)

	if err := store.PairCard(user.ID, "aa:01", false); !errors.Is(err, ErrCardPairingDisabled) {
		t.Fatalf("own pairing err = %v, want ErrCardPairingDisabled", err)
	}
	if err := store.PairCard(user.ID, "aa:01", true); err != nil {
		t.Fatalf("admin pairing should ignore the permission: %v", err)
	}
	// The controller sync needs the plaintext UID of cards paired this way.
	if uids, err := store.UserCardPlainUIDs(user.ID); err != nil || len(uids) != 1 || uids[0] != "AA:01" {
		t.Errorf("plaintext UIDs = %v, %v; want [AA:01]", uids, err)
	}
	if err := store.PairCard(user.ID, "aa:02", true); !errors.Is(err, ErrCardLimitReached) {
		t.Fatalf("admin pairing over the limit: err = %v, want ErrCardLimitReached", err)
	}
}

func TestReactivatingCardsRespectsLimit(t *testing.T) {
	store := newTestStore(t)
	user := seedUser(t, store, "u@example.com", "pw", false)
	first := seedCard(t, store, user.ID, "aa:01", "")
	setCardLimit(t, store, 1)

	// Suspending makes room for another card, so the first cannot come back.
	if _, err := store.SetUserCardActive(user.ID, first.ID, false); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	if err := store.PairCard(user.ID, "aa:02", false); err != nil {
		t.Fatalf("pair after suspending: %v", err)
	}
	if _, err := store.SetUserCardActive(user.ID, first.ID, true); !errors.Is(err, ErrCardLimitReached) {
		t.Errorf("owner reactivation err = %v, want ErrCardLimitReached", err)
	}
	if _, err := store.SetAdminUserCardActive(user.ID, first.ID, true); !errors.Is(err, ErrCardLimitReached) {
		t.Errorf("admin reactivation err = %v, want ErrCardLimitReached", err)
	}
	if got := activeCardCount(t, store, user.ID); got != 1 {
		t.Errorf("active cards = %d, want 1", got)
	}

	setCardLimit(t, store, 2)
	if _, err := store.SetUserCardActive(user.ID, first.ID, true); err != nil {
		t.Errorf("reactivation below the limit: %v", err)
	}
}

func TestLoweringLimitKeepsCardsAndMarksAccount(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	user := seedUser(t, store, "u@example.com", "pw", false)
	first := seedCard(t, store, user.ID, "aa:01", "")
	second := seedCard(t, store, user.ID, "aa:02", "")
	admin := login(t, srv, "admin@example.com", "pw")
	owner := login(t, srv, "u@example.com", "pw")

	status, body := send(t, admin, http.MethodPost, srv.URL+"/htmx/admin/card-policy", url.Values{
		"admins_pair": {"on"}, "admins_label": {"on"}, "admins_remove": {"on"},
		"users_pair": {"on"}, "users_label": {"on"}, "users_remove": {"on"},
		"max_active_cards": {"1"},
	})
	if status != http.StatusOK || !strings.Contains(body, "Card settings saved.") {
		t.Fatalf("save policy = %d/%s", status, body)
	}
	if got := activeCardCount(t, store, user.ID); got != 2 {
		t.Fatalf("lowering the limit left %d active cards, want 2", got)
	}
	if card, _, err := store.CardOwner("aa:02"); err != nil || card.Suspended() {
		t.Errorf("a card over the limit should still open the door: %+v, %v", card, err)
	}
	if body := getBody(t, admin, srv.URL+"/htmx/admin/users"); !strings.Contains(body, "Over limit: 2 active, 1 allowed") {
		t.Errorf("people list should mark the account: %s", body)
	}
	if body := getBody(t, owner, srv.URL+"/htmx/cards"); !strings.Contains(body, "You have 2 active cards, but the limit is now 1.") {
		t.Errorf("card list should tell the owner: %s", body)
	}
	if status, body := send(t, admin, http.MethodPost, fmt.Sprintf("%s/htmx/admin/users/%d/pair", srv.URL, user.ID), nil); status != http.StatusOK || !strings.Contains(body, "active card limit") {
		t.Errorf("admin pairing over the limit = %d/%s", status, body)
	}

	// Cleaning up updates the mark, and reactivating explains the refusal.
	cardURL := fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d", srv.URL, user.ID, first.ID)
	if _, body := send(t, admin, http.MethodPost, cardURL+"/suspend", nil); !strings.Contains(body, "Limit reached: 1 of 1 active") {
		t.Errorf("card manager after cleanup: %s", body)
	}
	if status, body := send(t, admin, http.MethodPost, cardURL+"/reactivate", nil); status != http.StatusOK || !strings.Contains(body, "has reached its active card limit") {
		t.Errorf("admin reactivation over the limit = %d/%s", status, body)
	}
	if status, _ := send(t, admin, http.MethodDelete, fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d", srv.URL, user.ID, second.ID), nil); status != http.StatusOK {
		t.Errorf("admin unpair = %d, want 200", status)
	}
}

func TestBlockedCardActionsAreRefusedByServer(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	user := seedUser(t, store, "u@example.com", "pw", false)
	card := seedCard(t, store, user.ID, "aa:01", "keychain")
	setCardPolicy(t, store, CardPolicy{Admins: defaultCardPolicy().Admins})
	owner := login(t, srv, "u@example.com", "pw")
	admin := login(t, srv, "admin@example.com", "pw")

	if body := getBody(t, owner, srv.URL+"/"); strings.Contains(body, `hx-post="/htmx/cards/pair"`) {
		t.Error("home page should not offer pairing")
	}
	cardURL := fmt.Sprintf("%s/htmx/cards/%d", srv.URL, card.ID)
	cardPath := strings.TrimPrefix(cardURL, srv.URL)
	if body := getBody(t, owner, srv.URL+"/htmx/cards"); strings.Contains(body, cardPath) || !strings.Contains(body, "keychain") {
		t.Errorf("card list should show the card without any action: %s", body)
	}
	if _, body := send(t, owner, http.MethodPost, srv.URL+"/htmx/cards/pair", nil); !strings.Contains(body, "turned off adding cards") {
		t.Errorf("pairing should be denied: %s", body)
	}
	for _, action := range []struct{ method, target string }{
		{http.MethodPost, cardURL + "/relabel"},
		{http.MethodPost, cardURL + "/suspend"},
		{http.MethodPost, cardURL + "/reactivate"},
		{http.MethodDelete, cardURL},
	} {
		status, body := send(t, owner, action.method, action.target, url.Values{"label": {"changed"}})
		if status != http.StatusForbidden || !strings.Contains(body, `id="card-list"`) {
			t.Errorf("%s %s = %d/%s, want 403 with the card list", action.method, action.target, status, body)
		}
	}
	cards, err := store.CardsByUser(user.ID)
	if err != nil || len(cards) != 1 || cards[0].Label != "keychain" || !cards[0].Active {
		t.Fatalf("blocked actions changed the card: %+v, %v", cards, err)
	}

	// Admins keep managing the same card.
	adminCardURL := fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d", srv.URL, user.ID, card.ID)
	if status, body := send(t, admin, http.MethodPost, adminCardURL+"/relabel", url.Values{"label": {"by admin"}}); status != http.StatusOK || !strings.Contains(body, "by admin") {
		t.Errorf("admin relabel = %d/%s", status, body)
	}

	// An override lifts exactly one block.
	overridesURL := fmt.Sprintf("%s/htmx/admin/users/%d/card-permissions", srv.URL, user.ID)
	status, body := send(t, admin, http.MethodPost, overridesURL, url.Values{"pair": {""}, "label": {"allow"}, "remove": {""}})
	if status != http.StatusOK || !strings.Contains(body, `<option value="allow" selected>`) || !strings.Contains(body, "Role default (blocked)") {
		t.Fatalf("save overrides = %d/%s", status, body)
	}
	if status, _ := send(t, owner, http.MethodPost, cardURL+"/relabel", url.Values{"label": {"mine"}}); status != http.StatusOK {
		t.Errorf("relabel with override = %d, want 200", status)
	}
	for _, action := range []struct{ method, target string }{
		{http.MethodPost, cardURL + "/suspend"},
		{http.MethodDelete, cardURL},
	} {
		if status, _ := send(t, owner, action.method, action.target, nil); status != http.StatusForbidden {
			t.Errorf("%s %s with only labeling allowed = %d, want 403", action.method, action.target, status)
		}
	}

	// Removal includes suspending and reactivating, but not labeling.
	if status, body := send(t, admin, http.MethodPost, overridesURL, url.Values{"pair": {""}, "label": {""}, "remove": {"allow"}}); status != http.StatusOK {
		t.Fatalf("save overrides = %d/%s", status, body)
	}
	if status, _ := send(t, owner, http.MethodPost, cardURL+"/relabel", url.Values{"label": {"changed"}}); status != http.StatusForbidden {
		t.Errorf("relabel with only removal allowed = %d, want 403", status)
	}
	if status, body := send(t, owner, http.MethodPost, cardURL+"/suspend", nil); status != http.StatusOK || !strings.Contains(body, cardPath+"/reactivate") {
		t.Errorf("suspend with removal allowed = %d/%s", status, body)
	}
	if status, body := send(t, owner, http.MethodPost, cardURL+"/reactivate", nil); status != http.StatusOK || !strings.Contains(body, cardPath+"/suspend") {
		t.Errorf("reactivate with removal allowed = %d/%s", status, body)
	}
	if status, _ := send(t, owner, http.MethodDelete, cardURL, nil); status != http.StatusOK {
		t.Errorf("remove with removal allowed = %d, want 200", status)
	}
}

func TestCardPolicyFormsRejectInvalidInput(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	user := seedUser(t, store, "u@example.com", "pw", false)
	admin := login(t, srv, "admin@example.com", "pw")
	regular := login(t, srv, "u@example.com", "pw")
	policyURL := srv.URL + "/htmx/admin/card-policy"
	overridesURL := fmt.Sprintf("%s/htmx/admin/users/%d/card-permissions", srv.URL, user.ID)

	for _, limit := range []string{"", "-1", "many"} {
		if _, body := send(t, admin, http.MethodPost, policyURL, url.Values{"max_active_cards": {limit}}); !strings.Contains(body, "The card limit must be") {
			t.Errorf("limit %q was not rejected: %s", limit, body)
		}
	}
	for _, form := range []url.Values{
		{"pair": {"allow"}, "label": {"allow"}},
		{"pair": {"allow"}, "label": {"allow"}, "remove": {"maybe"}},
	} {
		if status, _ := send(t, admin, http.MethodPost, overridesURL, form); status != http.StatusBadRequest {
			t.Errorf("overrides %v = %d, want 400", form, status)
		}
	}
	for _, target := range []string{policyURL, overridesURL} {
		if status, _ := send(t, regular, http.MethodPost, target, url.Values{"max_active_cards": {"1"}}); status != http.StatusForbidden {
			t.Errorf("non-admin POST %s = %d, want 403", target, status)
		}
	}

	if policy, err := store.CardPolicy(); err != nil || policy != defaultCardPolicy() {
		t.Errorf("policy after rejected input = %+v, %v; want default", policy, err)
	}
	if reloaded, _ := store.UserByID(user.ID); reloaded.CardOverrides != (CardOverrides{}) {
		t.Errorf("overrides after rejected input = %+v, want none", reloaded.CardOverrides)
	}
}
