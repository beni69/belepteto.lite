package main

import (
	"errors"
	"strings"
)

// Actions are the business rules behind the web UI and the API. Handlers of
// both only read the request, call one of these, and present the result.

var (
	ErrOwnDeactivation    = errors.New("you cannot deactivate your own account")
	ErrOwnAdminRole       = errors.New("you cannot change your own admin role")
	ErrAdminAccount       = errors.New("API clients cannot manage administrator accounts")
	ErrPasswordNotAllowed = errors.New("API clients cannot set a password; leave it out, and the person can sign in with SSO")
	ErrMissingField       = errors.New("a required field is empty")
	ErrWrongPassword      = errors.New("current password is incorrect")
	ErrAdvancedOnly       = errors.New("only available in advanced mode")
)

// authenticatePassword returns the active user with these credentials, or
// ErrNotFound.
func (s *server) authenticatePassword(email, password string) (*User, error) {
	user, err := s.store.UserByEmail(strings.TrimSpace(email))
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.logger.Error("login lookup", "err", err)
		}
		user = nil
	}
	hash, canSignIn := signInHash(user)
	if !CheckPassword(hash, password) || !canSignIn {
		return nil, ErrNotFound
	}
	return user, nil
}

// dummyPasswordHash is of a random password that was thrown away. Its cost must be
// the one that HashPassword uses.
const dummyPasswordHash = "$2a$10$DJWaw/UMZZwXxNW2fChCS.4TZVvk7xFRWJePEeiOHlgpHkGl2jNRm"

// signInHash returns the hash to check a password against, and whether the user can
// sign in with one at all. If not, the hash is a dummy, because skipping the slow
// check would tell which emails have an account. The user may be nil.
func signInHash(user *User) (hash string, canSignIn bool) {
	if user == nil || !user.Active || user.PasswordHash == "" {
		return dummyPasswordHash, false
	}
	return user.PasswordHash, true
}

// changePassword also signs the user out everywhere except in keep.
func (s *server) changePassword(user *User, current, next string, keep credential) error {
	if current == "" || next == "" {
		return ErrMissingField
	}
	if !CheckPassword(user.PasswordHash, current) {
		return ErrWrongPassword
	}
	hash, err := HashPassword(next)
	if err != nil {
		return err
	}
	return s.store.SetUserPassword(user.ID, hash, keep)
}

// The people actions take the administrator who is acting. A nil actor is an API
// client, which may not touch administrator accounts: it could otherwise give
// itself a person's full rights, or lock out every administrator.

func (s *server) checkActor(actor *User, targetID uint) error {
	if actor != nil {
		return nil
	}
	target, err := s.store.UserByID(targetID)
	if err != nil {
		return err
	}
	if target.Admin {
		return ErrAdminAccount
	}
	return nil
}

// createUser registers a person. An API client must not choose a password, because
// it could then sign in as that person and open the door. Without a password, the
// account has an empty hash, which no password matches, and only SSO can sign in.
func (s *server) createUser(actor *User, email, password string, admin, permanentAccess bool) (*User, error) {
	email = strings.TrimSpace(email)
	if email == "" || (password == "" && actor != nil) {
		return nil, ErrMissingField
	}
	if admin && actor == nil {
		return nil, ErrAdminAccount
	}
	if password != "" && actor == nil {
		return nil, ErrPasswordNotAllowed
	}
	if !permanentAccess && !s.advanced {
		return nil, ErrAdvancedOnly
	}
	hash := ""
	if password != "" {
		var err error
		if hash, err = HashPassword(password); err != nil {
			return nil, err
		}
	}
	user := &User{Email: email, PasswordHash: hash, Admin: admin, Active: true}
	if err := s.store.CreateUserWithAccess(user, permanentAccess); err != nil {
		return nil, err
	}
	return user, nil
}

func (s *server) changeUserActive(actor *User, userID uint, active bool) error {
	// Deactivating yourself would lock out the acting session mid-request and is
	// almost always a mistake.
	if !active && actor != nil && actor.ID == userID {
		return ErrOwnDeactivation
	}
	if err := s.checkActor(actor, userID); err != nil {
		return err
	}
	if err := s.store.SetUserActive(userID, active); err != nil {
		return err
	}
	// Deactivation has already revoked the user's sessions and API tokens. Also
	// remove the user's cards from the controller's offline list.
	if !active {
		s.dbsync.RevokeUserCards(userID)
	}
	return nil
}

func (s *server) changeUserAdmin(actor *User, userID uint, admin bool) error {
	if actor == nil {
		return ErrAdminAccount
	}
	if actor.ID == userID {
		return ErrOwnAdminRole
	}
	return s.store.SetUserAdmin(userID, admin)
}

func (s *server) changePermanentAccess(userID uint, permanent bool) error {
	if !s.advanced {
		return ErrAdvancedOnly
	}
	if err := s.store.SetUserPermanentAccess(userID, permanent); err != nil {
		return err
	}
	// Time-limited users are not kept in the controller's offline list. Adding
	// cards back after re-enabling permanent access waits for the next
	// reconcile.
	if !permanent {
		s.dbsync.RevokeUserCards(userID)
	}
	return nil
}

// removeCard unpairs a card. Its owner cannot remove a card that an
// administrator suspended.
func (s *server) removeCard(userID, cardID uint, byAdmin bool) error {
	remove := s.store.DeleteOwnedUserCard
	if byAdmin {
		remove = s.store.DeleteUserCard
	}
	card, err := remove(userID, cardID)
	if err != nil {
		return err
	}
	s.dbsync.RevokeCard(card)
	return nil
}

func (s *server) changeCardActive(userID, cardID uint, active, byAdmin bool) error {
	set := s.store.SetUserCardActive
	if byAdmin {
		set = s.store.SetAdminUserCardActive
	}
	card, err := set(userID, cardID, active)
	if err != nil {
		return err
	}
	// A suspended card must also leave the controller's offline list. Adding it
	// back after reactivation waits for the next reconcile.
	if !active {
		s.dbsync.RevokeCard(card)
	}
	return nil
}

func (s *server) relabelCard(userID, cardID uint, label string) error {
	return s.store.RelabelUserCard(userID, cardID, strings.TrimSpace(label))
}
