package main

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

type adminUserView struct {
	ID              uint
	Email           string
	Admin           bool
	Active          bool
	PermanentAccess bool
	CanChangeAdmin  bool
	Advanced        bool // show the access policy badge and controls
	CardsExpanded   bool
	CardsError      string
	Cards           []adminCardView
	CardUsage       CardUsage
	CardPermissions cardPermissionsForm
}

type adminCardView struct {
	ID             uint
	CardUIDPrefix  string
	Label          string
	Active         bool
	AdminSuspended bool
}

func adminUserViewFor(user User, policy CardPolicy) adminUserView {
	view := adminUserView{
		ID:              user.ID,
		Email:           user.Email,
		Admin:           user.Admin,
		Active:          user.Active,
		PermanentAccess: user.PermanentAccess,
		Cards:           make([]adminCardView, 0, len(user.Cards)),
		CardUsage:       policy.UsageOf(user.Cards),
		CardPermissions: cardPermissionsFormFor(user, policy),
	}
	for _, card := range user.Cards {
		view.Cards = append(view.Cards, adminCardView{
			ID:             card.ID,
			CardUIDPrefix:  card.CardUIDPrefix,
			Label:          card.Label,
			Active:         card.Active,
			AdminSuspended: card.AdminSuspended,
		})
	}
	return view
}

func (s *server) handleAdminUserList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.renderUserList(w, r, "")
}

func (s *server) handleAdminUserCreate(w http.ResponseWriter, r *http.Request) {
	email := strings.TrimSpace(r.FormValue("email"))
	password := r.FormValue("password")
	admin := r.FormValue("admin") != ""
	// Simple mode has no scheduled-only users, so its form has no such switch.
	permanentAccess := !s.advanced || r.FormValue("permanent_access") == "on"

	if email == "" || password == "" {
		s.renderUserCreateResult(w, "", "Email and password are required.")
		return
	}

	hash, err := HashPassword(password)
	if err != nil {
		s.logger.Error("hash password", "err", err)
		s.renderUserCreateResult(w, "", "Could not prepare the user's password.")
		return
	}

	err = s.store.CreateUserWithAccess(&User{
		Email:        email,
		PasswordHash: hash,
		Admin:        admin,
		Active:       true,
	}, permanentAccess)
	if errors.Is(err, ErrDuplicate) {
		s.renderUserCreateResult(w, "", "A user with that email already exists.")
		return
	}
	if err != nil {
		s.logger.Error("create user", "err", err)
		s.renderUserCreateResult(w, "", "Could not create the user.")
		return
	}

	w.Header().Set("HX-Trigger", "user-created")
	s.renderUserCreateResult(w, "User registered: "+email, "")
}

func (s *server) renderUserCreateResult(w http.ResponseWriter, success, errorMessage string) {
	if err := s.tmpl.Fragment(w, "user-create-result", map[string]any{
		"Success": success,
		"Error":   errorMessage,
	}); err != nil {
		s.logger.Error("render user creation result", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *server) handleAdminAccessGrantUsers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	targetID := r.URL.Query().Get("target")
	if targetID != "recurring-schedule-user-select" {
		targetID = "grant-user-select"
	}
	users, err := s.store.ListUsers()
	if err != nil {
		s.logger.Error("list people for access-grant selector", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := s.tmpl.Fragment(w, "admin-access-grant-users", map[string]any{
		"Users":    users,
		"TargetID": targetID,
	}); err != nil {
		s.logger.Error("render access-grant user selector", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *server) handleAdminUserDeactivate(w http.ResponseWriter, r *http.Request) {
	s.setUserActive(w, r, false)
}

func (s *server) handleAdminUserActivate(w http.ResponseWriter, r *http.Request) {
	s.setUserActive(w, r, true)
}

func (s *server) handleAdminUserSetAdmin(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id == 0 {
		http.Error(w, "bad user id", http.StatusBadRequest)
		return
	}

	admin, err := strconv.ParseBool(r.FormValue("admin"))
	if err != nil {
		http.Error(w, "admin must be true or false", http.StatusBadRequest)
		return
	}
	if me := userFromContext(r.Context()); me != nil && me.ID == uint(id) {
		http.Error(w, "you cannot change your own admin role", http.StatusBadRequest)
		return
	}

	if err := s.store.SetUserAdmin(uint(id), admin); err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			http.Error(w, "user not found", http.StatusNotFound)
		case errors.Is(err, ErrLastAdmin):
			http.Error(w, "cannot revoke the last active admin", http.StatusConflict)
		default:
			s.logger.Error("set user admin role", "user", id, "admin", admin, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("HX-Trigger", "user-updated")
	s.renderAdminUserRow(w, r, uint(id))
}

// handleAdminUserPairStart puts the reader into pairing mode for the selected
// user. The next card read will be assigned to that user's account.
func (s *server) handleAdminUserPairStart(w http.ResponseWriter, r *http.Request) {
	user, ok := s.adminPairingUser(w, r)
	if !ok {
		return
	}

	s.access.StartAdminPairing(user.ID)
	s.renderAdminPairStatus(w, user.ID)
}

// handleAdminUserPairStatus is polled while the selected user's pairing is in
// progress.
func (s *server) handleAdminUserPairStatus(w http.ResponseWriter, r *http.Request) {
	user, ok := s.adminPairingUser(w, r)
	if !ok {
		return
	}

	s.renderAdminPairStatus(w, user.ID)
}

func (s *server) adminPairingUser(w http.ResponseWriter, r *http.Request) (*User, bool) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "bad user id", http.StatusBadRequest)
		return nil, false
	}

	user, err := s.store.UserByID(uint(id))
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "user not found", http.StatusNotFound)
		return nil, false
	}
	if err != nil {
		s.logger.Error("look up user for pairing", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return nil, false
	}
	return user, true
}

func (s *server) adminUserView(userID uint) (adminUserView, error) {
	user, err := s.store.UserByID(userID)
	if err != nil {
		return adminUserView{}, err
	}
	cards, err := s.store.CardsByUser(userID)
	if err != nil {
		return adminUserView{}, err
	}
	user.Cards = cards
	policy, err := s.store.CardPolicy()
	if err != nil {
		return adminUserView{}, err
	}
	return adminUserViewFor(*user, policy), nil
}

func (s *server) renderAdminUserCards(w http.ResponseWriter, userID uint, errMsg string) {
	view, err := s.adminUserView(userID)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.logger.Error("load admin user cards", "user", userID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	view.CardsExpanded = true
	view.CardsError = errMsg
	if err := s.tmpl.Fragment(w, "admin-user-cards", view); err != nil {
		s.logger.Error("render admin user cards", "user", userID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *server) handleAdminUserCards(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	userID, err := strconv.ParseUint(chi.URLParam(r, "userID"), 10, 64)
	if err != nil || userID == 0 {
		http.Error(w, "bad user id", http.StatusBadRequest)
		return
	}
	s.renderAdminUserCards(w, uint(userID), "")
}

func (s *server) adminCardRouteIDs(w http.ResponseWriter, r *http.Request) (uint, uint, bool) {
	userID, err := strconv.ParseUint(chi.URLParam(r, "userID"), 10, 64)
	if err != nil || userID == 0 {
		http.Error(w, "bad user id", http.StatusBadRequest)
		return 0, 0, false
	}
	cardID, err := strconv.ParseUint(chi.URLParam(r, "cardID"), 10, 64)
	if err != nil || cardID == 0 {
		http.Error(w, "bad card id", http.StatusBadRequest)
		return 0, 0, false
	}
	return uint(userID), uint(cardID), true
}

func (s *server) handleAdminCardRelabel(w http.ResponseWriter, r *http.Request) {
	userID, cardID, ok := s.adminCardRouteIDs(w, r)
	if !ok {
		return
	}
	if err := s.store.RelabelUserCard(userID, cardID, strings.TrimSpace(r.FormValue("label"))); err != nil {
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "card not found", http.StatusNotFound)
			return
		}
		s.logger.Error("admin relabel card", "user", userID, "card", cardID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.renderAdminUserCards(w, userID, "")
}

func (s *server) handleAdminCardDelete(w http.ResponseWriter, r *http.Request) {
	userID, cardID, ok := s.adminCardRouteIDs(w, r)
	if !ok {
		return
	}
	card, err := s.store.DeleteUserCard(userID, cardID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "card not found", http.StatusNotFound)
			return
		}
		s.logger.Error("admin unpair card", "user", userID, "card", cardID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.dbsync.RevokeCard(card)
	s.renderAdminUserCards(w, userID, "")
}

func (s *server) handleAdminCardSuspend(w http.ResponseWriter, r *http.Request) {
	s.setAdminUserCardActive(w, r, false)
}

func (s *server) handleAdminCardReactivate(w http.ResponseWriter, r *http.Request) {
	s.setAdminUserCardActive(w, r, true)
}

func (s *server) setAdminUserCardActive(w http.ResponseWriter, r *http.Request, active bool) {
	userID, cardID, ok := s.adminCardRouteIDs(w, r)
	if !ok {
		return
	}
	card, err := s.store.SetAdminUserCardActive(userID, cardID, active)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "card not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, ErrCardLimitReached) {
			s.renderAdminUserCards(w, userID, "This account has reached its active card limit. Suspend or unpair another card first.")
			return
		}
		s.logger.Error("set admin card active", "user", userID, "card", cardID, "active", active, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// A suspended card must also leave the controller's offline list. Adding it
	// back after reactivation waits for the next reconcile.
	if !active {
		s.dbsync.RevokeCard(card)
	}
	s.renderAdminUserCards(w, userID, "")
}

func (s *server) renderAdminPairStatus(w http.ResponseWriter, userID uint) {
	st := s.access.PairingStatusFor(userID)
	if err := s.tmpl.Fragment(w, "admin-pair-status", map[string]any{
		"UserID":  userID,
		"State":   string(st.State),
		"Message": st.Message,
	}); err != nil {
		s.logger.Error("render admin pair-status", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *server) setUserActive(w http.ResponseWriter, r *http.Request, active bool) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "bad user id", http.StatusBadRequest)
		return
	}

	// Guard: an admin cannot deactivate themselves (would lock out the acting
	// session mid-request and is almost always a mistake).
	if !active {
		if me := userFromContext(r.Context()); me != nil && me.ID == uint(id) {
			http.Error(w, "you cannot deactivate your own account", http.StatusBadRequest)
			return
		}
	}

	if err := s.store.SetUserActive(uint(id), active); err != nil {
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "user not found", http.StatusNotFound)
			return
		}
		s.logger.Error("set user active", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Deactivation forces logout by removing the user's sessions and removes
	// the user's cards from the controller's offline list.
	if !active {
		s.dbsync.RevokeUserCards(uint(id))
		if err := s.store.DeleteUserSessions(uint(id)); err != nil {
			s.logger.Error("delete user sessions", "err", err)
		}
	}

	w.Header().Set("HX-Trigger", "user-updated")
	s.renderAdminUserRow(w, r, uint(id))
}

func (s *server) renderAdminUserRow(w http.ResponseWriter, r *http.Request, userID uint) {
	view, err := s.adminUserView(userID)
	if err != nil {
		s.logger.Error("reload user row", "user", userID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if me := userFromContext(r.Context()); me != nil {
		view.CanChangeAdmin = me.ID != userID
	}
	view.Advanced = s.advanced
	if err := s.tmpl.Fragment(w, "user-row", view); err != nil {
		s.logger.Error("render user-row", "user", userID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

const logPageSize = 20

// parsePage returns a 1-based page number from the query string, defaulting to 1.
func parsePage(r *http.Request) int {
	p, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || p < 1 {
		return 1
	}
	return p
}

// pagerData holds the fields the shared "pager" fragment needs.
func pagerData(baseURL, targetID string, page int, total int64, extraQuery string) map[string]any {
	totalPages := int((total + int64(logPageSize) - 1) / int64(logPageSize))
	if totalPages < 1 {
		totalPages = 1
	}
	sep := ""
	if extraQuery != "" {
		sep = extraQuery + "&"
	}
	return map[string]any{
		"BaseURL":    baseURL,
		"TargetID":   targetID,
		"Page":       page,
		"TotalPages": totalPages,
		"HasPrev":    page > 1,
		"HasNext":    page < totalPages,
		"PrevQuery":  fmt.Sprintf("%spage=%d", sep, page-1),
		"NextQuery":  fmt.Sprintf("%spage=%d", sep, page+1),
	}
}

func (s *server) handleAdminEntryLog(w http.ResponseWriter, r *http.Request) {
	page := parsePage(r)
	rows, total, err := s.store.ListEntries(logPageSize, (page-1)*logPageSize)
	if err != nil {
		s.logger.Error("list entries", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data := pagerData("/htmx/admin/logs/entries", "entry-log", page, total, "")
	data["Rows"] = rows
	if err := s.tmpl.Fragment(w, "entry-log", data); err != nil {
		s.logger.Error("render entry-log", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *server) handleAdminCardReadLog(w http.ResponseWriter, r *http.Request) {
	page := parsePage(r)
	acceptedOnly := r.URL.Query().Get("accepted") == "1"

	rows, total, err := s.store.ListCardReads(acceptedOnly, logPageSize, (page-1)*logPageSize)
	if err != nil {
		s.logger.Error("list card reads", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	extra := ""
	if acceptedOnly {
		extra = "accepted=1"
	}
	data := pagerData("/htmx/admin/logs/cardreads", "cardread-log", page, total, extra)
	data["Rows"] = rows
	data["AcceptedOnly"] = acceptedOnly
	if err := s.tmpl.Fragment(w, "cardread-log", data); err != nil {
		s.logger.Error("render cardread-log", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// renderUserList renders the whole user list fragment, optionally with an error
// message shown above the list.
func (s *server) renderUserList(w http.ResponseWriter, r *http.Request, errMsg string) {
	users, err := s.store.ListUsersWithCardsFiltered(adminUserListFilterFromRequest(r))
	if err != nil {
		s.logger.Error("list users", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	policy, err := s.store.CardPolicy()
	if err != nil {
		s.logger.Error("load card policy for user list", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	views := make([]adminUserView, 0, len(users))
	currentUserID := uint(0)
	if me := userFromContext(r.Context()); me != nil {
		currentUserID = me.ID
	}
	for _, user := range users {
		view := adminUserViewFor(user, policy)
		view.CanChangeAdmin = user.ID != currentUserID
		view.Advanced = s.advanced
		views = append(views, view)
	}
	data := map[string]any{"Users": views}
	if errMsg != "" {
		data["Error"] = errMsg
	}
	if err := s.tmpl.Fragment(w, "user-list", data); err != nil {
		s.logger.Error("render user-list", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func adminUserListFilterFromRequest(r *http.Request) userListFilter {
	filter := userListFilter{
		Search: strings.TrimSpace(r.URL.Query().Get("search")),
		Status: r.URL.Query().Get("status"),
		Role:   r.URL.Query().Get("role"),
		Access: r.URL.Query().Get("access"),
	}
	if filter.Status == "" {
		filter.Status = "active"
	}
	if filter.Status != "active" && filter.Status != "inactive" && filter.Status != "all" {
		filter.Status = "active"
	}
	if filter.Role != "admin" && filter.Role != "user" {
		filter.Role = "all"
	}
	if filter.Access != "always" && filter.Access != "scheduled" {
		filter.Access = "all"
	}
	return filter
}
