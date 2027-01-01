package main

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
)

// The API tokens section of the home page. It is how people who sign in with SSO
// get a token, because only a browser can complete an SSO sign-in.

func (s *server) handleTokenList(w http.ResponseWriter, r *http.Request) {
	s.renderTokenList(w, r, map[string]any{})
}

func (s *server) handleTokenCreate(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.FormValue("expires_in_days"))
	expiresAt, err := expiryAfterDays(days)
	if err != nil {
		s.renderTokenList(w, r, map[string]any{"Error": "Choose when the token expires."})
		return
	}
	user := userFromContext(r.Context())
	token, secret, err := s.store.CreateAPIToken(user.ID, r.FormValue("name"), expiresAt)
	if errors.Is(err, ErrInvalidCredentialName) {
		s.renderTokenList(w, r, map[string]any{"Error": "Enter a name of at most 100 characters."})
		return
	}
	if err != nil {
		s.logger.Error("create API token", "user", user.ID, "err", err)
		s.renderTokenList(w, r, map[string]any{"Error": "Could not create the token."})
		return
	}
	s.logger.Info("API token created", "user", user.ID, "token", token.ID)
	s.renderTokenList(w, r, map[string]any{"Secret": secret})
}

func (s *server) handleTokenDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 63)
	if err != nil || id == 0 {
		http.Error(w, "bad token id", http.StatusBadRequest)
		return
	}
	user := userFromContext(r.Context())
	// A token that is already gone is what the user wanted.
	if err := s.store.DeleteAPIToken(user.ID, uint(id)); err != nil && !errors.Is(err, ErrNotFound) {
		s.logger.Error("delete API token", "user", user.ID, "token", id, "err", err)
		s.renderTokenList(w, r, map[string]any{"Error": "Could not revoke the token."})
		return
	}
	s.renderTokenList(w, r, map[string]any{})
}

func (s *server) renderTokenList(w http.ResponseWriter, r *http.Request, data map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	tokens, err := s.store.APITokensByUser(userFromContext(r.Context()).ID)
	if err != nil {
		s.logger.Error("list API tokens", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data["Tokens"] = tokens
	if err := s.tmpl.Fragment(w, "api-token-list", data); err != nil {
		s.logger.Error("render API token list", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}
