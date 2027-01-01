package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// seedCard creates a card for a user directly via the store.
func seedCard(t *testing.T, store *Store, userID uint, uid, label string) *Card {
	t.Helper()
	c := &Card{UserID: userID, CardUID: uid, Label: label, Active: true}
	if err := store.CreateCard(c); err != nil {
		t.Fatalf("seed card: %v", err)
	}
	return c
}

func TestCardDeleteOwn(t *testing.T) {
	srv, store := authTestServer(t)
	u := seedUser(t, store, "u@example.com", "pw", false)
	client := login(t, srv, "u@example.com", "pw")
	card := seedCard(t, store, u.ID, "aa:bb:cc:01", "")

	req, _ := http.NewRequest(http.MethodDelete,
		fmt.Sprintf("%s/htmx/cards/%d", srv.URL, card.ID), nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d, want 200", resp.StatusCode)
	}
	if cards, _ := store.CardsByUser(u.ID); len(cards) != 0 {
		t.Errorf("card should be deleted, %d remain", len(cards))
	}
}

func TestCardOwnerCanSuspendAndReactivateOwnCard(t *testing.T) {
	srv, store := authTestServer(t)
	user := seedUser(t, store, "u@example.com", "pw", false)
	client := login(t, srv, "u@example.com", "pw")
	card := seedCard(t, store, user.ID, "aa:bb:cc:01", "keychain")

	resp, err := client.PostForm(fmt.Sprintf("%s/htmx/cards/%d/suspend", srv.URL, card.ID), url.Values{})
	if err != nil {
		t.Fatalf("suspend own card: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Suspended by you") || !strings.Contains(string(body), "Reactivate") {
		t.Fatalf("suspend response = %d/%s", resp.StatusCode, body)
	}

	cards, err := store.CardsByUser(user.ID)
	if err != nil || len(cards) != 1 || cards[0].Active || cards[0].AdminSuspended || cards[0].Label != "keychain" {
		t.Fatalf("card after owner suspension = %+v, err = %v", cards, err)
	}

	resp, err = client.PostForm(fmt.Sprintf("%s/htmx/cards/%d/reactivate", srv.URL, card.ID), url.Values{})
	if err != nil {
		t.Fatalf("reactivate own card: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Active") || !strings.Contains(string(body), "Suspend") {
		t.Fatalf("reactivate response = %d/%s", resp.StatusCode, body)
	}
	cards, err = store.CardsByUser(user.ID)
	if err != nil || len(cards) != 1 || !cards[0].Active || cards[0].AdminSuspended {
		t.Fatalf("card after owner reactivation = %+v, err = %v", cards, err)
	}
}

func TestCardOwnerCannotSuspendAnotherUsersCard(t *testing.T) {
	srv, store := authTestServer(t)
	owner := seedUser(t, store, "owner@example.com", "pw", false)
	seedUser(t, store, "other@example.com", "pw", false)
	card := seedCard(t, store, owner.ID, "aa:bb:cc:03", "owned")
	other := login(t, srv, "other@example.com", "pw")

	resp, err := other.PostForm(fmt.Sprintf("%s/htmx/cards/%d/suspend", srv.URL, card.ID), url.Values{})
	if err != nil {
		t.Fatalf("suspend another user's card: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user suspension status = %d, want 404", resp.StatusCode)
	}
	cards, err := store.CardsByUser(owner.ID)
	if err != nil || len(cards) != 1 || !cards[0].Active {
		t.Fatalf("owner card after cross-user suspension = %+v, err = %v", cards, err)
	}
}

func TestAdminSuspensionCannotBeOverriddenByCardOwner(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	owner := seedUser(t, store, "owner@example.com", "pw", false)
	card := seedCard(t, store, owner.ID, "aa:bb:cc:02", "keychain")
	admin := login(t, srv, "admin@example.com", "pw")
	user := login(t, srv, "owner@example.com", "pw")
	adminCardURL := fmt.Sprintf("%s/htmx/admin/users/%d/cards/%d", srv.URL, owner.ID, card.ID)

	resp, err := admin.PostForm(adminCardURL+"/suspend", url.Values{})
	if err != nil {
		t.Fatalf("admin suspend card: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Suspended by admin") || !strings.Contains(string(body), "Reactivate") {
		t.Fatalf("admin suspension response = %d/%s", resp.StatusCode, body)
	}

	resp, err = user.PostForm(fmt.Sprintf("%s/htmx/cards/%d/reactivate", srv.URL, card.ID), url.Values{})
	if err != nil {
		t.Fatalf("owner reactivate admin-suspended card: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("owner reactivation status = %d, want 403", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/htmx/cards/%d", srv.URL, card.ID), nil)
	resp, err = user.Do(req)
	if err != nil {
		t.Fatalf("owner remove admin-suspended card: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("owner removal status = %d, want 403", resp.StatusCode)
	}
	cards, err := store.CardsByUser(owner.ID)
	if err != nil || len(cards) != 1 || cards[0].Active || !cards[0].AdminSuspended {
		t.Fatalf("card after blocked owner actions = %+v, err = %v", cards, err)
	}

	resp, err = admin.PostForm(adminCardURL+"/reactivate", url.Values{})
	if err != nil {
		t.Fatalf("admin reactivate card: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Active") {
		t.Fatalf("admin reactivation response = %d/%s", resp.StatusCode, body)
	}
	cards, err = store.CardsByUser(owner.ID)
	if err != nil || len(cards) != 1 || !cards[0].Active || cards[0].AdminSuspended {
		t.Fatalf("card after admin reactivation = %+v, err = %v", cards, err)
	}
}

func TestAdminCanBlockCardSuspendedByOwner(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	owner := seedUser(t, store, "owner@example.com", "pw", false)
	card := seedCard(t, store, owner.ID, "aa:bb:cc:04", "keychain")
	if _, err := store.SetUserCardActive(owner.ID, card.ID, false); err != nil {
		t.Fatalf("owner suspend card: %v", err)
	}
	admin := login(t, srv, "admin@example.com", "pw")
	cardsPath := fmt.Sprintf("/htmx/admin/users/%d/cards", owner.ID)
	suspendPath := fmt.Sprintf("%s/%d/suspend", cardsPath, card.ID)
	reactivatePath := fmt.Sprintf("%s/%d/reactivate", cardsPath, card.ID)

	resp, err := admin.Get(srv.URL + cardsPath)
	if err != nil {
		t.Fatalf("list cards: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), suspendPath) || !strings.Contains(string(body), reactivatePath) {
		t.Fatalf("owner-suspended card should offer suspend and reactivate: %s", body)
	}

	resp, err = admin.PostForm(srv.URL+suspendPath, url.Values{})
	if err != nil {
		t.Fatalf("admin suspend card: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), suspendPath) || !strings.Contains(string(body), reactivatePath) {
		t.Fatalf("admin suspend response = %d/%s", resp.StatusCode, body)
	}
	if _, err := store.SetUserCardActive(owner.ID, card.ID, true); !errors.Is(err, ErrCardSuspendedByAdmin) {
		t.Fatalf("owner reactivation err = %v, want ErrCardSuspendedByAdmin", err)
	}
}

func TestCardCannotDeleteOthers(t *testing.T) {
	srv, store := authTestServer(t)
	owner := seedUser(t, store, "owner@example.com", "pw", false)
	seedUser(t, store, "attacker@example.com", "pw", false)
	victim := seedCard(t, store, owner.ID, "aa:bb:cc:02", "")

	attacker := login(t, srv, "attacker@example.com", "pw")
	req, _ := http.NewRequest(http.MethodDelete,
		fmt.Sprintf("%s/htmx/cards/%d", srv.URL, victim.ID), nil)
	resp, err := attacker.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("cross-user delete: status = %d, want 404", resp.StatusCode)
	}
	if cards, _ := store.CardsByUser(owner.ID); len(cards) != 1 {
		t.Errorf("owner's card should be untouched")
	}
}

func TestCardRelabel(t *testing.T) {
	srv, store := authTestServer(t)
	u := seedUser(t, store, "u@example.com", "pw", false)
	client := login(t, srv, "u@example.com", "pw")
	card := seedCard(t, store, u.ID, "aa:bb:cc:03", "old")

	resp, err := client.PostForm(
		fmt.Sprintf("%s/htmx/cards/%d/relabel", srv.URL, card.ID),
		url.Values{"label": {"new label"}})
	if err != nil {
		t.Fatalf("relabel: %v", err)
	}
	resp.Body.Close()
	cards, _ := store.CardsByUser(u.ID)
	if cards[0].Label != "new label" {
		t.Errorf("label = %q, want %q", cards[0].Label, "new label")
	}
}

func TestCardRelabelCrossUserForbidden(t *testing.T) {
	srv, store := authTestServer(t)
	owner := seedUser(t, store, "owner@example.com", "pw", false)
	seedUser(t, store, "attacker@example.com", "pw", false)
	card := seedCard(t, store, owner.ID, "aa:bb:cc:04", "orig")

	attacker := login(t, srv, "attacker@example.com", "pw")
	resp, err := attacker.PostForm(
		fmt.Sprintf("%s/htmx/cards/%d/relabel", srv.URL, card.ID),
		url.Values{"label": {"hacked"}})
	if err != nil {
		t.Fatalf("relabel: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("cross-user relabel: status = %d, want 404", resp.StatusCode)
	}
	reloaded, _ := store.CardsByUser(owner.ID)
	if reloaded[0].Label != "orig" {
		t.Errorf("label should be unchanged, got %q", reloaded[0].Label)
	}
}

func TestCardRoutesRequireAuth(t *testing.T) {
	srv, _ := authTestServer(t)
	client := noRedirectClient()
	resp, err := client.Get(srv.URL + "/htmx/cards")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("unauthenticated /htmx/cards: status = %d, want 303", resp.StatusCode)
	}
}

var pairAnotherButton = regexp.MustCompile(`<button[^>]* hx-(get|post)="([^"]+)"[^>]*>\s*<svg[^>]*>.*?</svg><span>Pair another</span>`)

// TestPairAnotherStartsNewPairing sends the request the "Pair another" button
// is wired to, so it fails if the button only shows the previous result again.
func TestPairAnotherStartsNewPairing(t *testing.T) {
	srv, store, svc := authTestServerWithServices(t)
	user := seedUser(t, store, "u@example.com", "pw", false)
	client := login(t, srv, user.Email, "pw")
	swipe := func(uid string) {
		t.Helper()
		if err := svc.broker.PublishString(svc.topics.CardRead(), fmt.Sprintf(`{"cards":[{"cardID":%q}],"id":1,"timestamp":0}`, uid), QoSExactlyOnce); err != nil {
			t.Fatalf("publish cardRead: %v", err)
		}
		waitForCondition(t, func() bool {
			return svc.access.PairingStatusFor(user.ID).State == PairingPaired
		})
	}

	if _, body := send(t, client, http.MethodPost, srv.URL+"/htmx/cards/pair", nil); !strings.Contains(body, "Waiting for a card swipe") {
		t.Fatalf("first pairing did not start: %s", body)
	}
	swipe("aa:01")

	body := getBody(t, client, srv.URL+"/htmx/cards/pair/status")
	button := pairAnotherButton.FindStringSubmatch(body)
	if button == nil {
		t.Fatalf("no Pair another button after pairing: %s", body)
	}
	if _, body := send(t, client, strings.ToUpper(button[1]), srv.URL+button[2], nil); !strings.Contains(body, "Waiting for a card swipe") {
		t.Fatalf("Pair another did not start a new pairing: %s", body)
	}
	swipe("aa:02")

	if cards, err := store.CardsByUser(user.ID); err != nil || len(cards) != 2 {
		t.Errorf("got %d cards (%v), want 2", len(cards), err)
	}
}
