package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Card policy: what users may do with their own cards, and how many active
// cards an account may have. Permissions only restrict self-service; admins can
// always manage any account's cards from the admin page. The limit applies to
// everyone, because it describes the account rather than who is acting.

var (
	ErrCardPairingDisabled = errors.New("pairing own cards is disabled for this user")
	ErrCardLimitReached    = errors.New("active card limit reached")
)

const cardPolicySetting = "card_policy"

// CardPermissions lists what a user may do with their own cards.
type CardPermissions struct {
	Pair   bool `json:"pair"`
	Manage bool `json:"manage"` // relabel, suspend, and reactivate
	Remove bool `json:"remove"`
}

// CardOverrides replaces role defaults for one user. Nil follows the default.
type CardOverrides struct {
	Pair   *bool
	Manage *bool
	Remove *bool
}

// CardPolicy is the instance-wide policy, stored as one JSON app setting.
type CardPolicy struct {
	Admins         CardPermissions `json:"admins"`
	Users          CardPermissions `json:"users"`
	MaxActiveCards int             `json:"max_active_cards"` // 0 means unlimited
}

func defaultCardPolicy() CardPolicy {
	all := CardPermissions{Pair: true, Manage: true, Remove: true}
	return CardPolicy{Admins: all, Users: all}
}

// RoleDefaults returns the permissions of a user without overrides.
func (p CardPolicy) RoleDefaults(admin bool) CardPermissions {
	if admin {
		return p.Admins
	}
	return p.Users
}

// PermissionsFor returns the user's effective self-service permissions.
func (p CardPolicy) PermissionsFor(user *User) CardPermissions {
	permissions := p.RoleDefaults(user.Admin)
	if o := user.CardOverrides.Pair; o != nil {
		permissions.Pair = *o
	}
	if o := user.CardOverrides.Manage; o != nil {
		permissions.Manage = *o
	}
	if o := user.CardOverrides.Remove; o != nil {
		permissions.Remove = *o
	}
	return permissions
}

// CardUsage compares an account's active cards to the limit. Suspended cards do
// not count, so reactivating one is subject to the limit as well.
type CardUsage struct {
	Active int
	Max    int // 0 means unlimited
}

func (p CardPolicy) UsageOf(cards []Card) CardUsage {
	usage := CardUsage{Max: p.MaxActiveCards}
	for _, card := range cards {
		if card.Active {
			usage.Active++
		}
	}
	return usage
}

// Full reports whether another active card would exceed the limit.
func (u CardUsage) Full() bool { return u.Max > 0 && u.Active >= u.Max }

// Exceeded reports whether the account is already over the limit, which happens
// when the limit is lowered below what it has.
func (u CardUsage) Exceeded() bool { return u.Max > 0 && u.Active > u.Max }

// CardPolicy returns the saved policy, or the unrestricted default.
func (s *Store) CardPolicy() (CardPolicy, error) {
	policy := defaultCardPolicy()
	var setting appSetting
	err := s.db.Where("key = ?", cardPolicySetting).First(&setting).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return policy, nil
	}
	if err != nil {
		return CardPolicy{}, err
	}
	if err := json.Unmarshal([]byte(setting.Value), &policy); err != nil {
		return CardPolicy{}, fmt.Errorf("parse saved card policy: %w", err)
	}
	return policy, nil
}

// SetCardPolicy saves the policy. Existing cards are never changed by it.
func (s *Store) SetCardPolicy(policy CardPolicy) error {
	value, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return s.db.Clauses(clause.OnConflict{UpdateAll: true}).
		Create(&appSetting{Key: cardPolicySetting, Value: string(value)}).Error
}

// SetUserCardOverrides replaces all of a user's card permission overrides.
func (s *Store) SetUserCardOverrides(userID uint, overrides CardOverrides) error {
	res := s.db.Model(&User{}).Where("id = ?", userID).Updates(map[string]any{
		"card_override_pair":   overrides.Pair,
		"card_override_manage": overrides.Manage,
		"card_override_remove": overrides.Remove,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// CheckCardPairing reports whether a card may be paired to the user now:
// ErrCardPairingDisabled if they may not pair their own cards, or
// ErrCardLimitReached. Only the limit applies when an admin is pairing.
func (s *Store) CheckCardPairing(userID uint, byAdmin bool) error {
	user, err := s.UserByID(userID)
	if err != nil {
		return err
	}
	policy, err := s.CardPolicy()
	if err != nil {
		return err
	}
	if !byAdmin && !policy.PermissionsFor(user).Pair {
		return ErrCardPairingDisabled
	}
	return s.checkCardLimit(userID)
}

// checkCardLimit returns ErrCardLimitReached if the account cannot have another
// active card.
func (s *Store) checkCardLimit(userID uint) error {
	policy, err := s.CardPolicy()
	if err != nil {
		return err
	}
	cards, err := s.CardsByUser(userID)
	if err != nil {
		return err
	}
	if policy.UsageOf(cards).Full() {
		return ErrCardLimitReached
	}
	return nil
}

// PairCard assigns a scanned card to the user, checking the policy again
// because it may have changed since pairing started.
func (s *Store) PairCard(userID uint, uid string, byAdmin bool) error {
	return s.db.Transaction(func(db *gorm.DB) error {
		tx := &Store{db: db}
		if err := tx.CheckCardPairing(userID, byAdmin); err != nil {
			return err
		}
		return tx.CreateCard(&Card{UserID: userID, CardUID: uid, Active: true})
	})
}
