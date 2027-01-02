package main

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
)

type apiUser struct {
	ID              uint            `json:"id"`
	Email           string          `json:"email"`
	Admin           bool            `json:"admin"`
	Active          bool            `json:"active"`
	PermanentAccess bool            `json:"permanent_access"`
	CardPermissions CardPermissions `json:"card_permissions"`
	CardUsage       apiCardUsage    `json:"card_usage"`
	CreatedAt       time.Time       `json:"created_at"`
}

type apiCardUsage struct {
	Active int `json:"active"`
	Max    int `json:"max"`
}

type apiCard struct {
	ID        uint      `json:"id"`
	UIDPrefix string    `json:"uid_prefix"`
	Label     string    `json:"label"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

type apiCardList struct {
	Items []apiCard    `json:"items"`
	Usage apiCardUsage `json:"usage"`
}

type apiPairing struct {
	State   PairingState `json:"state"`
	Message string       `json:"message"`
}

type apiToken struct {
	ID         uint       `json:"id"`
	Name       string     `json:"name"`
	Current    bool       `json:"current"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// presentUser needs the user's cards to be loaded.
func presentUser(user User, policy CardPolicy) apiUser {
	return apiUser{
		ID:              user.ID,
		Email:           user.Email,
		Admin:           user.Admin,
		Active:          user.Active,
		PermanentAccess: user.PermanentAccess,
		CardPermissions: policy.PermissionsFor(&user),
		CardUsage:       presentCardUsage(policy.UsageOf(user.Cards)),
		CreatedAt:       user.CreatedAt.UTC(),
	}
}

func presentCardUsage(usage CardUsage) apiCardUsage {
	return apiCardUsage{Active: usage.Active, Max: usage.Max}
}

func presentCard(card Card) apiCard {
	status := "active"
	switch {
	case card.AdminSuspended:
		status = "suspended_by_admin"
	case !card.Active:
		status = "suspended"
	}
	return apiCard{
		ID:        card.ID,
		UIDPrefix: card.CardUIDPrefix,
		Label:     card.Label,
		Status:    status,
		CreatedAt: card.CreatedAt.UTC(),
	}
}

func presentToken(token APIToken, currentID uint) apiToken {
	return apiToken{
		ID:         token.ID,
		Name:       token.Name,
		Current:    token.ID == currentID,
		ExpiresAt:  token.ExpiresAt.UTC(),
		LastUsedAt: utcPointer(token.LastUsedAt),
		CreatedAt:  token.CreatedAt.UTC(),
	}
}

// loadAPIUser returns the current state of a user.
func (s *server) loadAPIUser(userID uint) (apiUser, error) {
	user, err := s.store.UserByID(userID)
	if err != nil {
		return apiUser{}, err
	}
	if user.Cards, err = s.store.CardsByUser(userID); err != nil {
		return apiUser{}, err
	}
	policy, err := s.store.CardPolicy()
	if err != nil {
		return apiUser{}, err
	}
	return presentUser(*user, policy), nil
}

// handleAPITokenCreate signs a user in with their password. Accounts that use
// SSO create a token on the home page of the web UI instead.
func (s *server) handleAPITokenCreate(w http.ResponseWriter, r *http.Request) {
	body := struct {
		Email         string `json:"email"`
		Password      string `json:"password"`
		Name          string `json:"name"`
		ExpiresInDays *int   `json:"expires_in_days"`
	}{Name: "API sign-in"}
	if !decodeAPIBody(w, r, &body) {
		return
	}
	expiresAt := time.Now().UTC().Add(defaultAPITokenTTL)
	if body.ExpiresInDays != nil {
		var err error
		if expiresAt, err = expiryAfterDays(*body.ExpiresInDays); err != nil {
			s.apiFail(w, r, err)
			return
		}
	}
	if _, err := normalizeCredentialName(body.Name); err != nil {
		s.apiFail(w, r, err)
		return
	}

	// The limit is per account and not per address, because clients can forge the
	// forwarding headers that addresses come from.
	limiter, key := s.signInLimit(body.Email)
	if !limitAPI(w, limiter, key) {
		return
	}
	user, err := s.authenticatePassword(body.Email, body.Password)
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	}
	limiter.reset(key)

	token, secret, err := s.store.CreateAPIToken(user.ID, body.Name, expiresAt)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	s.logger.Info("API token created", "user", user.ID, "token", token.ID)
	writeJSON(w, http.StatusCreated, struct {
		Token string `json:"token"`
		apiToken
	}{secret, presentToken(*token, token.ID)})
}

// signInLimit returns the limiter and key that count sign-ins with this email.
// Emails without an account are counted apart, so that made-up ones cannot push
// out the count of a real account. They are still limited, because otherwise the
// missing 429 would tell which accounts exist.
func (s *server) signInLimit(email string) (*rateLimiter, string) {
	user, err := s.store.UserByEmail(email)
	if err != nil {
		// The hash keeps the key short, whatever was sent.
		return s.unknownSignIns, hashAPISecret(normalizeEmail(email))
	}
	return s.signInLimiter, userLimitKey(user.ID)
}

func userLimitKey(userID uint) string {
	return strconv.FormatUint(uint64(userID), 10)
}

func (s *server) handleAPISignOut(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	s.finishAPITokenDelete(w, r, p.user.ID, p.token.ID)
}

func (s *server) handleAPIMyTokenDelete(w http.ResponseWriter, r *http.Request) {
	if id, ok := apiID(w, r, "id"); ok {
		s.finishAPITokenDelete(w, r, principalFrom(r).user.ID, id)
	}
}

func (s *server) finishAPITokenDelete(w http.ResponseWriter, r *http.Request, userID, tokenID uint) {
	if err := s.store.DeleteAPIToken(userID, tokenID); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleAPIMyTokens(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	tokens, err := s.store.APITokensByUser(p.user.ID)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": presentAll(tokens, func(token APIToken) apiToken { return presentToken(token, p.token.ID) }),
	})
}

func (s *server) handleAPIMe(w http.ResponseWriter, r *http.Request) {
	user := principalFrom(r).user
	view, err := s.loadAPIUser(user.ID)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		apiUser
		SSOIssuer *string `json:"sso_issuer"`
	}{view, user.OIDCIssuer})
}

func (s *server) handleAPIPasswordChange(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if !decodeAPIBody(w, r, &body) {
		return
	}
	// An incomplete request is not a guess, so it must not use up an attempt.
	if body.CurrentPassword == "" || body.NewPassword == "" {
		s.apiFail(w, r, ErrMissingField)
		return
	}
	p := principalFrom(r)
	// A stolen token must not allow guessing the password without a limit. It is
	// not shared with the sign-in, where anyone who knows the email can use it up
	// and would keep the user from changing their password.
	key := userLimitKey(p.user.ID)
	if !limitAPI(w, s.passwordChangeLimiter, key) {
		return
	}
	err := s.changePassword(p.user, body.CurrentPassword, body.NewPassword, credential{tokenID: p.token.ID})
	if !errors.Is(err, ErrWrongPassword) {
		s.passwordChangeLimiter.reset(key) // only a wrong password is a failed guess
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleAPIRevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	if err := s.store.DeleteOtherUserSessions(p.user.ID, credential{tokenID: p.token.ID}); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleAPIDoorStatus(w http.ResponseWriter, r *http.Request) {
	s.writeAPIDoorStatus(w, r, principalFrom(r).user.ID)
}

func (s *server) writeAPIDoorStatus(w http.ResponseWriter, r *http.Request, userID uint) {
	canOpen, err := s.access.CanOpenDoor(userID)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"can_open": canOpen})
}

func (s *server) handleAPIDoorOpen(w http.ResponseWriter, r *http.Request) {
	s.openAPIDoor(w, r, principalFrom(r).user.ID, nil)
}

// openAPIDoor opens the door for a user. The limit per user is shared by the
// user's own requests and those of API clients.
func (s *server) openAPIDoor(w http.ResponseWriter, r *http.Request, userID uint, via *APIClient) {
	if !limitAPI(w, s.doorLimiter, userLimitKey(userID)) {
		return
	}
	if err := s.access.OpenDoorForUser(userID, via); err != nil {
		if errors.Is(err, ErrDoorAccessDenied) || errors.Is(err, ErrControllerOffline) {
			s.apiFail(w, r, err)
			return
		}
		s.logger.Error("publish remote door open", "user", userID, "err", err)
		writeAPIError(w, http.StatusServiceUnavailable, "open_failed", "could not send the open request")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "requested"})
}

func (s *server) handleAPIMyCards(w http.ResponseWriter, r *http.Request) {
	s.writeAPICards(w, r, principalFrom(r).user.ID)
}

func (s *server) writeAPICards(w http.ResponseWriter, r *http.Request, userID uint) {
	cards, err := s.store.CardsByUser(userID)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	policy, err := s.store.CardPolicy()
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apiCardList{
		Items: presentAll(cards, presentCard),
		Usage: presentCardUsage(policy.UsageOf(cards)),
	})
}

// apiCardRoute identifies the card of a request. The card routes exist twice:
// under /me/cards for the user's own cards, and under /users/{id}/cards for an
// administrator.
func apiCardRoute(w http.ResponseWriter, r *http.Request) (userID, cardID uint, byAdmin, ok bool) {
	if byAdmin = chi.URLParam(r, "id") != ""; byAdmin {
		if userID, ok = apiID(w, r, "id"); !ok {
			return 0, 0, false, false
		}
	} else {
		userID = principalFrom(r).user.ID
	}
	cardID, ok = apiID(w, r, "cardID")
	return userID, cardID, byAdmin, ok
}

func (s *server) handleAPICardRelabel(w http.ResponseWriter, r *http.Request) {
	userID, cardID, _, ok := apiCardRoute(w, r)
	if !ok {
		return
	}
	var body struct {
		Label *string `json:"label"`
	}
	if !decodeAPIBody(w, r, &body) {
		return
	}
	if body.Label == nil {
		writeInvalidRequest(w, "label is required; use an empty string to clear it")
		return
	}
	s.finishAPICardChange(w, r, userID, cardID, s.relabelCard(userID, cardID, *body.Label))
}

func (s *server) handleAPICardDelete(w http.ResponseWriter, r *http.Request) {
	userID, cardID, byAdmin, ok := apiCardRoute(w, r)
	if !ok {
		return
	}
	if err := s.removeCard(userID, cardID, byAdmin); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleAPICardSuspend(w http.ResponseWriter, r *http.Request) {
	s.setAPICardActive(w, r, false)
}

func (s *server) handleAPICardReactivate(w http.ResponseWriter, r *http.Request) {
	s.setAPICardActive(w, r, true)
}

func (s *server) setAPICardActive(w http.ResponseWriter, r *http.Request, active bool) {
	userID, cardID, byAdmin, ok := apiCardRoute(w, r)
	if !ok {
		return
	}
	s.finishAPICardChange(w, r, userID, cardID, s.changeCardActive(userID, cardID, active, byAdmin))
}

// finishAPICardChange answers with the card after a change, or with its error.
func (s *server) finishAPICardChange(w http.ResponseWriter, r *http.Request, userID, cardID uint, err error) {
	var card *Card
	if err == nil {
		card, err = s.store.UserCard(userID, cardID)
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, presentCard(*card))
}

func (s *server) handleAPIMyPairingStart(w http.ResponseWriter, r *http.Request) {
	userID := principalFrom(r).user.ID
	s.finishAPIPairingStart(w, r, userID, s.access.StartPairing(userID))
}

func (s *server) handleAPIMyPairingStatus(w http.ResponseWriter, r *http.Request) {
	s.writeAPIPairing(w, http.StatusOK, principalFrom(r).user.ID)
}

func (s *server) finishAPIPairingStart(w http.ResponseWriter, r *http.Request, userID uint, err error) {
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	s.writeAPIPairing(w, http.StatusAccepted, userID)
}

func (s *server) writeAPIPairing(w http.ResponseWriter, status int, userID uint) {
	pairing := s.access.PairingStatusFor(userID)
	writeJSON(w, status, apiPairing{State: pairing.State, Message: pairing.Message})
}
