package main

import (
	"net/http"
	"time"
)

func (s *server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	// Already logged in? Skip the form.
	if s.currentUser(r) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	message := ""
	if r.URL.Query().Get("error") == "sso" {
		message = "SSO sign-in failed. Please try again or use your password."
	}
	s.renderLogin(w, http.StatusOK, message)
}

// renderLogin shows the login form, with an error unless message is empty.
func (s *server) renderLogin(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	s.render(w, "login", map[string]any{
		"Error":         message,
		"SSOEnabled":    s.sso != nil,
		"SSOButtonText": ssoButtonText(s.sso),
	})
}

func (s *server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	email := r.FormValue("email")
	limiter, key := s.signInLimit(email)
	if wait, ok := limiter.take(key, time.Now()); !ok {
		setRetryAfter(w, wait)
		s.renderLogin(w, http.StatusTooManyRequests, "Too many login attempts. "+tryAgainIn(wait))
		return
	}
	u, err := s.authenticatePassword(email, r.FormValue("password"))
	if err != nil {
		s.renderLogin(w, http.StatusUnauthorized, "Invalid email or password.")
		return
	}
	limiter.reset(key)

	if err := s.startSession(w, r, u.ID); err != nil {
		s.logger.Error("start session", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.clearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
