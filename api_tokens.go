package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
)

// API credentials. A personal token acts as its user, with exactly that user's
// rights. An API client is a machine without a user: it may only do what its
// scopes allow. With door:open it can open the door, but only for a named user
// who may enter at that moment. Only hashes are stored, so a credential is shown once, on creation.

const (
	apiTokenPrefix     = "blt_" // personal token
	apiClientPrefix    = "blc_" // API client
	defaultAPITokenTTL = sessionTTL
	maxAPITokenDays    = 365
	maxCredentialName  = 100
	// lastUsedResolution limits how often using a credential writes to the
	// database.
	lastUsedResolution = time.Minute
)

// Scopes of API clients. Writing does not include reading.
const (
	scopePeopleRead      = "people:read"
	scopePeopleWrite     = "people:write"
	scopeCardsRead       = "cards:read"
	scopeCardsWrite      = "cards:write"
	scopeCardPolicyRead  = "card-policy:read"
	scopeCardPolicyWrite = "card-policy:write"
	scopeLogsRead        = "logs:read"
	scopeAccessRead      = "access:read"
	scopeAccessWrite     = "access:write"
	scopeDoorOpen        = "door:open"
)

var apiScopes = []string{
	scopePeopleRead, scopePeopleWrite,
	scopeCardsRead, scopeCardsWrite,
	scopeCardPolicyRead, scopeCardPolicyWrite,
	scopeLogsRead,
	scopeAccessRead, scopeAccessWrite,
	scopeDoorOpen,
}

var (
	ErrInvalidCredentialName = fmt.Errorf("name is required and must be at most %d characters", maxCredentialName)
	ErrInvalidExpiry         = fmt.Errorf("expires_in_days must be between 1 and %d", maxAPITokenDays)
	ErrInvalidScope          = errors.New("invalid scope")
)

// APIToken lets an app act as one user.
type APIToken struct {
	ID         uint      `gorm:"primaryKey"`
	UserID     uint      `gorm:"index;not null"`
	Name       string    `gorm:"not null"`
	TokenHash  string    `gorm:"uniqueIndex;not null"`
	ExpiresAt  time.Time `gorm:"not null"`
	LastUsedAt *time.Time
	CreatedAt  time.Time
}

// APIClient is a machine credential that an administrator created.
type APIClient struct {
	ID          uint       `gorm:"primaryKey"`
	Name        string     `gorm:"not null"`
	TokenHash   string     `gorm:"uniqueIndex;not null"`
	Scopes      string     `gorm:"not null"` // space-separated
	CreatedByID uint       `gorm:"not null"`
	ExpiresAt   *time.Time // nil does not expire
	LastUsedAt  *time.Time
	CreatedAt   time.Time
}

func (c *APIClient) HasScope(scope string) bool {
	return slices.Contains(strings.Fields(c.Scopes), scope)
}

func newAPISecret(prefix string) (secret, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	secret = prefix + base64.RawURLEncoding.EncodeToString(b)
	return secret, hashAPISecret(secret), nil
}

// hashAPISecret needs no salt or slow hash because secrets are 256 random bits.
func hashAPISecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func normalizeCredentialName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxCredentialName {
		return "", ErrInvalidCredentialName
	}
	return name, nil
}

// expiryAfterDays returns the time a credential created now expires.
func expiryAfterDays(days int) (time.Time, error) {
	if days < 1 || days > maxAPITokenDays {
		return time.Time{}, ErrInvalidExpiry
	}
	return time.Now().UTC().Add(time.Duration(days) * 24 * time.Hour), nil
}

// CreateAPIToken returns the new token and its secret, which cannot be read
// again later.
func (s *Store) CreateAPIToken(userID uint, name string, expiresAt time.Time) (*APIToken, string, error) {
	name, err := normalizeCredentialName(name)
	if err != nil {
		return nil, "", err
	}
	secret, hash, err := newAPISecret(apiTokenPrefix)
	if err != nil {
		return nil, "", err
	}
	token := &APIToken{UserID: userID, Name: name, TokenHash: hash, ExpiresAt: expiresAt.UTC()}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Delete(&APIToken{}, "user_id = ? AND expires_at <= ?", userID, time.Now().UTC()).Error; err != nil {
			return err
		}
		return tx.Create(token).Error
	})
	if err != nil {
		return nil, "", err
	}
	return token, secret, nil
}

// APITokenUser returns the token with the given secret and its user. Missing
// and expired tokens and inactive users all return ErrNotFound.
func (s *Store) APITokenUser(secret string) (*APIToken, *User, error) {
	var token APIToken
	err := s.db.Where("token_hash = ?", hashAPISecret(secret)).First(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()
	if !now.Before(token.ExpiresAt) {
		return nil, nil, ErrNotFound
	}
	user, err := s.UserByID(token.UserID)
	if err != nil {
		return nil, nil, err
	}
	if !user.Active {
		return nil, nil, ErrNotFound
	}
	s.touchCredential(&APIToken{}, token.ID, token.LastUsedAt, now)
	return &token, user, nil
}

// touchCredential records when a credential was used. It is only information for
// people, so a failure must not fail the request.
func (s *Store) touchCredential(model any, id uint, lastUsed *time.Time, now time.Time) {
	if lastUsed != nil && now.Sub(*lastUsed) < lastUsedResolution {
		return
	}
	_ = s.db.Model(model).Where("id = ?", id).UpdateColumn("last_used_at", now).Error
}

// APITokensByUser lists the user's tokens that still work, newest first.
func (s *Store) APITokensByUser(userID uint) ([]APIToken, error) {
	var tokens []APIToken
	err := s.db.Where("user_id = ? AND expires_at > ?", userID, time.Now().UTC()).
		Order("created_at DESC, id DESC").Find(&tokens).Error
	return tokens, err
}

// DeleteAPIToken revokes a token only if it belongs to the given user.
func (s *Store) DeleteAPIToken(userID, tokenID uint) error {
	return deletedOne(s.db.Delete(&APIToken{}, "id = ? AND user_id = ?", tokenID, userID))
}

func deletedOne(res *gorm.DB) error {
	if res.Error == nil && res.RowsAffected == 0 {
		return ErrNotFound
	}
	return res.Error
}

// CreateAPIClient returns the new client and its secret, which cannot be read
// again later. A nil expiresAt creates a client that works until it is revoked.
func (s *Store) CreateAPIClient(name string, scopes []string, createdByID uint, expiresAt *time.Time) (*APIClient, string, error) {
	name, err := normalizeCredentialName(name)
	if err != nil {
		return nil, "", err
	}
	if len(scopes) == 0 {
		return nil, "", fmt.Errorf("%w: at least one is required", ErrInvalidScope)
	}
	for _, scope := range scopes {
		if !slices.Contains(apiScopes, scope) {
			return nil, "", fmt.Errorf("%w: %q does not exist", ErrInvalidScope, scope)
		}
	}
	scopes = slices.Compact(slices.Sorted(slices.Values(scopes)))
	secret, hash, err := newAPISecret(apiClientPrefix)
	if err != nil {
		return nil, "", err
	}
	client := &APIClient{
		Name:        name,
		TokenHash:   hash,
		Scopes:      strings.Join(scopes, " "),
		CreatedByID: createdByID,
		ExpiresAt:   expiresAt,
	}
	if err := s.db.Create(client).Error; err != nil {
		return nil, "", err
	}
	return client, secret, nil
}

// APIClientBySecret returns the unexpired client with the given secret.
func (s *Store) APIClientBySecret(secret string) (*APIClient, error) {
	var client APIClient
	err := s.db.Where("token_hash = ?", hashAPISecret(secret)).First(&client).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if client.ExpiresAt != nil && !now.Before(*client.ExpiresAt) {
		return nil, ErrNotFound
	}
	s.touchCredential(&APIClient{}, client.ID, client.LastUsedAt, now)
	return &client, nil
}

// ListAPIClients lists every client, including expired ones, newest first.
func (s *Store) ListAPIClients() ([]APIClient, error) {
	var clients []APIClient
	err := s.db.Order("created_at DESC, id DESC").Find(&clients).Error
	return clients, err
}

func (s *Store) DeleteAPIClient(id uint) error {
	return deletedOne(s.db.Delete(&APIClient{}, "id = ?", id))
}
