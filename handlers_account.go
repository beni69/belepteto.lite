package main

import (
	"errors"
	"net/http"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type accountView struct {
	Email     string
	SSOIssuer string
}

func accountViewForUser(u *User) accountView {
	view := accountView{Email: u.Email}
	if u.OIDCIssuer != nil {
		view.SSOIssuer = *u.OIDCIssuer
	}
	return view
}

func (s *server) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	currentPassword := r.FormValue("current_password")
	newPassword := r.FormValue("new_password")
	confirmPassword := r.FormValue("confirm_password")

	if currentPassword == "" || newPassword == "" || confirmPassword == "" {
		s.renderAccountResult(w, "All password fields are required.", false)
		return
	}
	if newPassword != confirmPassword {
		s.renderAccountResult(w, "The new passwords do not match.", false)
		return
	}

	// A stolen session must not allow guessing the password without a limit.
	key := userLimitKey(u.ID)
	if wait, ok := s.passwordChangeLimiter.take(key, time.Now()); !ok {
		s.renderAccountResult(w, "Too many attempts. "+tryAgainIn(wait), false)
		return
	}

	err := s.changePassword(u, currentPassword, newPassword, credential{sessionID: sessionID(r)})
	if !errors.Is(err, ErrWrongPassword) {
		s.passwordChangeLimiter.reset(key) // only a wrong password is a failed guess
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrWrongPassword):
			s.renderAccountResult(w, "Current password is incorrect.", false)
		case errors.Is(err, bcrypt.ErrPasswordTooLong):
			s.renderAccountResult(w, "The new password is too long.", false)
		case errors.Is(err, ErrNotFound):
			http.Error(w, "user not found", http.StatusNotFound)
		default:
			s.logger.Error("change password", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("HX-Trigger", "api-tokens-changed")
	s.renderAccountResult(w, "Password changed. Your other sessions have been signed out and your API tokens revoked.", true)
}

// handleRevokeOtherSessions signs the account out everywhere except in the
// session making the request.
func (s *server) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := s.store.DeleteOtherUserSessions(u.ID, credential{sessionID: sessionID(r)}); err != nil {
		s.logger.Error("revoke other sessions", "user", u.ID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("HX-Trigger", "api-tokens-changed")
	s.renderAccountResult(w, "Your other sessions have been signed out and your API tokens revoked.", true)
}

func (s *server) renderAccountResult(w http.ResponseWriter, message string, success bool) {
	data := map[string]any{}
	if success {
		data["Success"] = message
	} else {
		data["Error"] = message
	}
	if err := s.tmpl.Fragment(w, "account-result", data); err != nil {
		s.logger.Error("render account result", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}
