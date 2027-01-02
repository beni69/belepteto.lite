package main

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (s *server) handleAPIUsers(w http.ResponseWriter, r *http.Request) {
	query, ok := apiQuery(w, r, "search", "email", "status", "role", "access", "page", "per_page")
	if !ok {
		return
	}
	filter := userListFilter{
		Search: strings.TrimSpace(query.Get("search")),
		Email:  strings.TrimSpace(query.Get("email")),
	}
	// Ignoring an empty email would list everyone to a caller that expects one
	// person.
	if query.Has("email") && filter.Email == "" {
		writeInvalidRequest(w, "email must not be empty")
		return
	}
	for _, param := range []struct {
		name   string
		values []string // the first one is the default
		target *string
	}{
		{"status", []string{"active", "inactive", "all"}, &filter.Status},
		{"role", []string{"all", "admin", "user"}, &filter.Role},
		{"access", []string{"all", "always", "scheduled"}, &filter.Access},
	} {
		if *param.target, ok = apiChoice(w, query, param.name, param.values); !ok {
			return
		}
	}
	page, ok := apiPageFrom(w, query)
	if !ok {
		return
	}
	policy, err := s.store.CardPolicy()
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	users, total, err := s.store.ListUsersPage(filter, page.size, page.offset())
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeAPIPage(w, users, total, page, func(user User) apiUser { return presentUser(user, policy) })
}

// apiChoice reads a query parameter with a fixed set of values. The first value
// is the default.
func apiChoice(w http.ResponseWriter, query url.Values, name string, values []string) (string, bool) {
	if !query.Has(name) {
		return values[0], true
	}
	value := query.Get(name)
	if !slices.Contains(values, value) {
		writeInvalidRequest(w, fmt.Sprintf("%s must be one of: %s", name, strings.Join(values, ", ")))
		return "", false
	}
	return value, true
}

func (s *server) handleAPIUser(w http.ResponseWriter, r *http.Request) {
	if id, ok := apiID(w, r, "id"); ok {
		s.finishAPIUserChange(w, r, http.StatusOK, id, nil)
	}
}

// finishAPIUserChange answers with the user after a change, or with its error.
func (s *server) finishAPIUserChange(w http.ResponseWriter, r *http.Request, status int, userID uint, err error) {
	var view apiUser
	if err == nil {
		view, err = s.loadAPIUser(userID)
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, status, view)
}

func (s *server) handleAPIUserCreate(w http.ResponseWriter, r *http.Request) {
	body := struct {
		Email           string `json:"email"`
		Password        string `json:"password"`
		Admin           bool   `json:"admin"`
		PermanentAccess bool   `json:"permanent_access"`
	}{PermanentAccess: true}
	if !decodeAPIBody(w, r, &body) {
		return
	}
	p := principalFrom(r)
	// Always-allowed access is door access, which people:write does not cover. In
	// simple mode everyone has it, so there is nothing to ask for.
	if p.client != nil && s.advanced && body.PermanentAccess && !p.client.HasScope(scopeAccessWrite) {
		writeInsufficientScope(w, scopeAccessWrite+`, or "permanent_access": false`)
		return
	}
	user, err := s.createUser(p.user, body.Email, body.Password, body.Admin, body.PermanentAccess)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	s.finishAPIUserChange(w, r, http.StatusCreated, user.ID, nil)
}

func (s *server) handleAPIUserActivate(w http.ResponseWriter, r *http.Request) {
	s.setAPIUserActive(w, r, true)
}

func (s *server) handleAPIUserDeactivate(w http.ResponseWriter, r *http.Request) {
	s.setAPIUserActive(w, r, false)
}

func (s *server) setAPIUserActive(w http.ResponseWriter, r *http.Request, active bool) {
	if id, ok := apiID(w, r, "id"); ok {
		s.finishAPIUserChange(w, r, http.StatusOK, id, s.changeUserActive(principalFrom(r).user, id, active))
	}
}

func (s *server) handleAPIUserAdmin(w http.ResponseWriter, r *http.Request) {
	if id, admin, ok := apiUserSwitch(w, r, "admin"); ok {
		s.finishAPIUserChange(w, r, http.StatusOK, id, s.changeUserAdmin(principalFrom(r).user, id, admin))
	}
}

func (s *server) handleAPIUserAccess(w http.ResponseWriter, r *http.Request) {
	if id, permanent, ok := apiUserSwitch(w, r, "permanent_access"); ok {
		s.finishAPIUserChange(w, r, http.StatusOK, id, s.changePermanentAccess(id, permanent))
	}
}

// apiUserSwitch reads a request that sets one boolean of a user.
func apiUserSwitch(w http.ResponseWriter, r *http.Request, field string) (id uint, value, ok bool) {
	if id, ok = apiID(w, r, "id"); !ok {
		return 0, false, false
	}
	var body map[string]*bool
	if !decodeAPIBody(w, r, &body) {
		return 0, false, false
	}
	if len(body) != 1 || body[field] == nil {
		writeInvalidRequest(w, fmt.Sprintf("the body must contain %s and nothing else; it must be true or false", field))
		return 0, false, false
	}
	return id, *body[field], true
}

func (s *server) handleAPIUserCards(w http.ResponseWriter, r *http.Request) {
	if id, ok := s.apiExistingUser(w, r); ok {
		s.writeAPICards(w, r, id)
	}
}

func (s *server) handleAPIUserPairingStatus(w http.ResponseWriter, r *http.Request) {
	if id, ok := s.apiExistingUser(w, r); ok {
		s.writeAPIPairing(w, http.StatusOK, id)
	}
}

func (s *server) handleAPIUserPairingStart(w http.ResponseWriter, r *http.Request) {
	if id, ok := s.apiExistingUser(w, r); ok {
		s.finishAPIPairingStart(w, r, id, s.access.StartAdminPairing(id))
	}
}

func (s *server) apiExistingUser(w http.ResponseWriter, r *http.Request) (uint, bool) {
	id, ok := apiID(w, r, "id")
	if !ok {
		return 0, false
	}
	if _, err := s.store.UserByID(id); err != nil {
		s.apiFail(w, r, err)
		return 0, false
	}
	return id, true
}

func (s *server) handleAPICardPolicy(w http.ResponseWriter, r *http.Request) {
	policy, err := s.store.CardPolicy()
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

// handleAPICardPolicyPut replaces the whole policy. Leaving something out is an
// error, so that an incomplete request cannot change a permission by accident.
func (s *server) handleAPICardPolicyPut(w http.ResponseWriter, r *http.Request) {
	type permissions struct {
		Pair   *bool `json:"pair"`
		Label  *bool `json:"label"`
		Remove *bool `json:"remove"`
	}
	var body struct {
		Admins         permissions `json:"admins"`
		Users          permissions `json:"users"`
		MaxActiveCards *int        `json:"max_active_cards"`
	}
	if !decodeAPIBody(w, r, &body) {
		return
	}
	for _, p := range []permissions{body.Admins, body.Users} {
		if p.Pair == nil || p.Label == nil || p.Remove == nil {
			writeInvalidRequest(w, "admins and users must each contain pair, label, and remove")
			return
		}
	}
	if body.MaxActiveCards == nil || *body.MaxActiveCards < 0 {
		writeInvalidRequest(w, "max_active_cards must be 0 or a positive whole number")
		return
	}
	policy := CardPolicy{
		Admins:         CardPermissions{Pair: *body.Admins.Pair, Label: *body.Admins.Label, Remove: *body.Admins.Remove},
		Users:          CardPermissions{Pair: *body.Users.Pair, Label: *body.Users.Label, Remove: *body.Users.Remove},
		MaxActiveCards: *body.MaxActiveCards,
	}
	if err := s.store.SetCardPolicy(policy); err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func (s *server) handleAPIUserCardPermissions(w http.ResponseWriter, r *http.Request) {
	if id, ok := apiID(w, r, "id"); ok {
		s.writeAPIUserCardPermissions(w, r, id)
	}
}

func (s *server) writeAPIUserCardPermissions(w http.ResponseWriter, r *http.Request, userID uint) {
	user, err := s.store.UserByID(userID)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	policy, err := s.store.CardPolicy()
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"overrides": map[string]*bool{
			"pair":   user.CardOverrides.Pair,
			"label":  user.CardOverrides.Label,
			"remove": user.CardOverrides.Remove,
		},
		"effective": policy.PermissionsFor(user),
	})
}

// handleAPIUserCardPermissionsPut replaces a user's overrides. Null follows the
// role default, so a missing field is an error instead: an incomplete request
// must not lift a block.
func (s *server) handleAPIUserCardPermissionsPut(w http.ResponseWriter, r *http.Request) {
	id, ok := apiID(w, r, "id")
	if !ok {
		return
	}
	var body map[string]*bool
	if !decodeAPIBody(w, r, &body) {
		return
	}
	pair, hasPair := body["pair"]
	label, hasLabel := body["label"]
	remove, hasRemove := body["remove"]
	if !hasPair || !hasLabel || !hasRemove || len(body) != 3 {
		writeInvalidRequest(w, "the body must contain pair, label, and remove and nothing else; each must be true, false, or null")
		return
	}
	if err := s.store.SetUserCardOverrides(id, CardOverrides{Pair: pair, Label: label, Remove: remove}); err != nil {
		s.apiFail(w, r, err)
		return
	}
	s.writeAPIUserCardPermissions(w, r, id)
}

type apiClientView struct {
	ID          uint       `json:"id"`
	Name        string     `json:"name"`
	Scopes      []string   `json:"scopes"`
	CreatedByID uint       `json:"created_by_user_id"`
	ExpiresAt   *time.Time `json:"expires_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	CreatedAt   time.Time  `json:"created_at"`
}

func presentClient(client APIClient) apiClientView {
	return apiClientView{
		ID:          client.ID,
		Name:        client.Name,
		Scopes:      strings.Fields(client.Scopes),
		CreatedByID: client.CreatedByID,
		ExpiresAt:   utcPointer(client.ExpiresAt),
		LastUsedAt:  utcPointer(client.LastUsedAt),
		CreatedAt:   client.CreatedAt.UTC(),
	}
}

func (s *server) handleAPIClients(w http.ResponseWriter, r *http.Request) {
	clients, err := s.store.ListAPIClients()
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": presentAll(clients, presentClient)})
}

func (s *server) handleAPIClientCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name          string   `json:"name"`
		Scopes        []string `json:"scopes"`
		ExpiresInDays *int     `json:"expires_in_days"`
	}
	if !decodeAPIBody(w, r, &body) {
		return
	}
	var expiresAt *time.Time
	if body.ExpiresInDays != nil {
		at, err := expiryAfterDays(*body.ExpiresInDays)
		if err != nil {
			s.apiFail(w, r, err)
			return
		}
		expiresAt = &at
	}
	user := principalFrom(r).user
	client, secret, err := s.store.CreateAPIClient(body.Name, body.Scopes, user.ID, expiresAt)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	s.logger.Info("API client created", "client", client.ID, "scopes", client.Scopes, "by", user.ID)
	writeJSON(w, http.StatusCreated, struct {
		Token string `json:"token"`
		apiClientView
	}{secret, presentClient(*client)})
}

func (s *server) handleAPIClientDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := apiID(w, r, "id")
	if !ok {
		return
	}
	if err := s.store.DeleteAPIClient(id); err != nil {
		s.apiFail(w, r, err)
		return
	}
	s.logger.Info("API client revoked", "client", id, "by", principalFrom(r).user.ID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleAPIUserDoorStatus(w http.ResponseWriter, r *http.Request) {
	if id, ok := s.apiDoorUser(w, r); ok {
		s.writeAPIDoorStatus(w, r, id)
	}
}

func (s *server) handleAPIUserDoorOpen(w http.ResponseWriter, r *http.Request) {
	client := principalFrom(r).client
	if !limitAPI(w, s.clientLimiter, strconv.FormatUint(uint64(client.ID), 10)) {
		return
	}
	if id, ok := s.apiDoorUser(w, r); ok {
		s.openAPIDoor(w, r, id, client)
	}
}

// apiDoorUser reads the user in the path, so that an unknown user is a 404 and
// not merely someone without access.
func (s *server) apiDoorUser(w http.ResponseWriter, r *http.Request) (uint, bool) {
	id, ok := apiID(w, r, "id")
	if !ok {
		return 0, false
	}
	if _, err := s.store.UserByID(id); err != nil {
		s.apiFail(w, r, err)
		return 0, false
	}
	return id, true
}
