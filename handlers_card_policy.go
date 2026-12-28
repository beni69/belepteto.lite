package main

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
)

// RequireCardPermission guards the routes with which users act on their own
// cards. It must run inside RequireAuth. All of those routes swap the card list,
// so a refusal answers with the list and an explanation.
func (s *server) RequireCardPermission(allowed func(CardPermissions) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := userFromContext(r.Context())
			policy, err := s.store.CardPolicy()
			if err != nil {
				s.logger.Error("load card policy", "err", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if !allowed(policy.PermissionsFor(u)) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusForbidden)
				s.renderCardList(w, u.ID, "An administrator has turned this off for your account.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (s *server) handleAdminCardPolicy(w http.ResponseWriter, r *http.Request) {
	maxActive, err := strconv.Atoi(r.FormValue("max_active_cards"))
	if err != nil || maxActive < 0 {
		s.renderCardPolicyResult(w, "", "The card limit must be 0 or a positive whole number.")
		return
	}
	permissions := func(role string) CardPermissions {
		return CardPermissions{
			Pair:   r.FormValue(role+"_pair") == "on",
			Manage: r.FormValue(role+"_manage") == "on",
			Remove: r.FormValue(role+"_remove") == "on",
		}
	}
	if err := s.store.SetCardPolicy(CardPolicy{
		Admins:         permissions("admins"),
		Users:          permissions("users"),
		MaxActiveCards: maxActive,
	}); err != nil {
		s.logger.Error("save card policy", "err", err)
		s.renderCardPolicyResult(w, "", "Could not save the card settings.")
		return
	}
	// Every row of the people list may show different permissions and limits now.
	w.Header().Set("HX-Trigger", "user-updated")
	s.renderCardPolicyResult(w, "Card settings saved.", "")
}

func (s *server) renderCardPolicyResult(w http.ResponseWriter, success, errorMessage string) {
	if err := s.tmpl.Fragment(w, "card-policy-result", map[string]any{
		"Success": success,
		"Error":   errorMessage,
	}); err != nil {
		s.logger.Error("render card policy result", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// cardPermissionsForm is the per-user override form in the people list.
type cardPermissionsForm struct {
	UserID uint
	Fields []cardPermissionField
	Saved  bool // open the form and confirm the change
}

type cardPermissionField struct {
	Name     string
	Label    string
	Override string // "allow", "block", or "" to follow the role default
	Default  bool
}

func cardPermissionsFormFor(user User, policy CardPolicy) cardPermissionsForm {
	defaults := policy.RoleDefaults(user.Admin)
	return cardPermissionsForm{
		UserID: user.ID,
		Fields: []cardPermissionField{
			{"pair", "Pair new cards", formatCardOverride(user.CardOverrides.Pair), defaults.Pair},
			{"manage", "Label, suspend, and reactivate", formatCardOverride(user.CardOverrides.Manage), defaults.Manage},
			{"remove", "Remove cards", formatCardOverride(user.CardOverrides.Remove), defaults.Remove},
		},
	}
}

func formatCardOverride(override *bool) string {
	switch {
	case override == nil:
		return ""
	case *override:
		return "allow"
	default:
		return "block"
	}
}

// parseCardOverride reads one override field. A missing field is an error, not a
// request to follow the default, so an incomplete form cannot lift a block.
func parseCardOverride(r *http.Request, name string) (*bool, error) {
	values := r.Form[name]
	if len(values) != 1 {
		return nil, errors.New("missing " + name + " permission")
	}
	switch values[0] {
	case "":
		return nil, nil
	case "allow", "block":
		allowed := values[0] == "allow"
		return &allowed, nil
	default:
		return nil, errors.New("invalid " + name + " permission")
	}
}

func (s *server) handleAdminUserCardPermissions(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(chi.URLParam(r, "userID"), 10, 64)
	if err != nil || id == 0 {
		http.Error(w, "bad user id", http.StatusBadRequest)
		return
	}
	userID := uint(id)

	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	pair, pairErr := parseCardOverride(r, "pair")
	manage, manageErr := parseCardOverride(r, "manage")
	remove, removeErr := parseCardOverride(r, "remove")
	if err := errors.Join(pairErr, manageErr, removeErr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	err = s.store.SetUserCardOverrides(userID, CardOverrides{Pair: pair, Manage: manage, Remove: remove})
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.logger.Error("save user card permissions", "user", userID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	view, err := s.adminUserView(userID)
	if err != nil {
		s.logger.Error("reload user card permissions", "user", userID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	view.CardPermissions.Saved = true
	if err := s.tmpl.Fragment(w, "admin-user-card-permissions", view.CardPermissions); err != nil {
		s.logger.Error("render user card permissions", "user", userID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}
