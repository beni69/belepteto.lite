package main

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

const (
	sessionCookie = "belepteto_session"
	sessionTTL    = 7 * 24 * time.Hour
)

type ctxKey string

const userCtxKey ctxKey = "user"

func HashPassword(plain string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
	return string(b), err
}

func CheckPassword(hash, plain string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)) == nil
}

// create a session row, set the session cookie
func (s *server) startSession(w http.ResponseWriter, r *http.Request, userID uint) error {
	sess := &Session{
		ID:        uuid.NewString(),
		UserID:    userID,
		ExpiresAt: time.Now().Add(sessionTTL),
	}
	if err := s.store.CreateSession(sess); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sess.ID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.secureCookies(r),
		Expires:  sess.ExpiresAt,
	})
	return nil
}

func (s *server) clearSession(w http.ResponseWriter, r *http.Request) {
	if id := sessionID(r); id != "" {
		_ = s.store.DeleteSession(id)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookies(r),
		MaxAge:   -1,
	})
}

func (s *server) secureCookies(r *http.Request) bool {
	return r.TLS != nil || (s.sso != nil && s.sso.secureCookies)
}

// sessionID returns the session the request was made with, or "" if it has none.
// The value is a login credential: never render or log it.
func sessionID(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

func (s *server) currentUser(r *http.Request) *User {
	id := sessionID(r)
	if id == "" {
		return nil
	}
	u, err := s.store.SessionUser(id)
	if err != nil {
		return nil
	}
	return u
}

func userFromContext(ctx context.Context) *User {
	u, _ := ctx.Value(userCtxKey).(*User)
	return u
}

// RequireAuth redirects unauthenticated requests to /login and otherwise stores
// the user in the request context. HTMX would follow a regular redirect and swap
// the login page into a fragment, so it is told to navigate instead.
func (s *server) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := s.currentUser(r)
		if u == nil {
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", "/login")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		ctx := context.WithValue(r.Context(), userCtxKey, u)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequireAdmin must run inside RequireAuth
// non-admin: 403
func (s *server) RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := userFromContext(r.Context())
		if u == nil || !u.Admin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
