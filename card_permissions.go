package main

import (
	"errors"
	"strconv"

	"gorm.io/gorm"
)

var (
	ErrCardSelfServiceDisabled       = errors.New("self-service card permission is disabled")
	ErrCardLimitReached              = errors.New("active card limit reached")
	ErrInvalidCardLimit              = errors.New("maximum active cards must be zero or greater")
	ErrInvalidCardPermissionOverride = errors.New("invalid card permission override")
)

type CardSelfServicePermissions struct {
	CanCreateOwnCards bool
	CanManageOwnCards bool
	CanDeleteOwnCards bool
	ActiveCardCount   int
	MaxCardsPerUser   int
	OverLimit         bool
	CardLimitReached  bool
	CanAddCard        bool
}

func defaultCardPermissionPolicy() CardPermissionPolicy {
	return CardPermissionPolicy{
		ID:                     1,
		AdminCanCreateOwnCards: true,
		AdminCanManageOwnCards: true,
		AdminCanDeleteOwnCards: true,
		UserCanCreateOwnCards:  true,
		UserCanManageOwnCards:  true,
		UserCanDeleteOwnCards:  true,
	}
}

func (s *Store) GetCardPermissionPolicy() (CardPermissionPolicy, error) {
	return cardPermissionPolicyFromDB(s.db)
}

func cardPermissionPolicyFromDB(db *gorm.DB) (CardPermissionPolicy, error) {
	var policy CardPermissionPolicy
	if err := db.First(&policy, 1).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return defaultCardPermissionPolicy(), nil
		}
		return CardPermissionPolicy{}, err
	}
	return policy, nil
}

func (s *Store) SaveCardPermissionPolicy(policy CardPermissionPolicy) error {
	if policy.MaxCardsPerUser < 0 {
		return ErrInvalidCardLimit
	}
	policy.ID = 1
	return s.db.Save(&policy).Error
}

func effectiveCardSelfServicePermissions(user User, policy CardPermissionPolicy, activeCardCount int) CardSelfServicePermissions {
	canCreate := policy.UserCanCreateOwnCards
	canManage := policy.UserCanManageOwnCards
	canDelete := policy.UserCanDeleteOwnCards
	if user.Admin {
		canCreate = policy.AdminCanCreateOwnCards
		canManage = policy.AdminCanManageOwnCards
		canDelete = policy.AdminCanDeleteOwnCards
	}
	if user.CardCreateOverride != nil {
		canCreate = *user.CardCreateOverride
	}
	if user.CardManageOverride != nil {
		canManage = *user.CardManageOverride
	}
	if user.CardDeleteOverride != nil {
		canDelete = *user.CardDeleteOverride
	}

	limitReached := policy.MaxCardsPerUser > 0 && activeCardCount >= policy.MaxCardsPerUser
	return CardSelfServicePermissions{
		CanCreateOwnCards: canCreate,
		CanManageOwnCards: canManage,
		CanDeleteOwnCards: canDelete,
		ActiveCardCount:   activeCardCount,
		MaxCardsPerUser:   policy.MaxCardsPerUser,
		OverLimit:         policy.MaxCardsPerUser > 0 && activeCardCount > policy.MaxCardsPerUser,
		CardLimitReached:  limitReached,
		CanAddCard:        canCreate && !limitReached,
	}
}

func (s *Store) CardSelfServicePermissions(userID uint) (CardSelfServicePermissions, error) {
	user, err := s.UserByID(userID)
	if err != nil {
		return CardSelfServicePermissions{}, err
	}
	policy, err := s.GetCardPermissionPolicy()
	if err != nil {
		return CardSelfServicePermissions{}, err
	}
	return cardSelfServicePermissionsForDB(s.db, *user, policy)
}

func cardSelfServicePermissionsForDB(db *gorm.DB, user User, policy CardPermissionPolicy) (CardSelfServicePermissions, error) {
	var activeCardCount int64
	if err := db.Model(&Card{}).Where("user_id = ? AND active = ?", user.ID, true).Count(&activeCardCount).Error; err != nil {
		return CardSelfServicePermissions{}, err
	}
	return effectiveCardSelfServicePermissions(user, policy, int(activeCardCount)), nil
}

func parseCardPermissionOverride(value string) (*bool, error) {
	switch value {
	case "inherit":
		return nil, nil
	case "allow":
		allowed := true
		return &allowed, nil
	case "deny":
		allowed := false
		return &allowed, nil
	default:
		return nil, ErrInvalidCardPermissionOverride
	}
}

func cardPermissionOverrideValue(value *bool) string {
	if value == nil {
		return "inherit"
	}
	if *value {
		return "allow"
	}
	return "deny"
}

func (s *Store) SetUserCardPermissionOverrides(userID uint, create, manage, delete *bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		return tx.Model(&user).Updates(map[string]any{
			"card_create_override": create,
			"card_manage_override": manage,
			"card_delete_override": delete,
		}).Error
	})
}

func (s *Store) DeleteOwnUserCard(userID, cardID uint) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var card Card
		if err := tx.Where("id = ? AND user_id = ?", cardID, userID).First(&card).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		policy, err := cardPermissionPolicyFromDB(tx)
		if err != nil {
			return err
		}
		permissions, err := cardSelfServicePermissionsForDB(tx, user, policy)
		if err != nil {
			return err
		}
		if !permissions.CanDeleteOwnCards {
			return ErrCardSelfServiceDisabled
		}
		return tx.Delete(&card).Error
	})
}

func (s *Store) RelabelOwnUserCard(userID, cardID uint, label string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var card Card
		if err := tx.Where("id = ? AND user_id = ?", cardID, userID).First(&card).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		policy, err := cardPermissionPolicyFromDB(tx)
		if err != nil {
			return err
		}
		permissions, err := cardSelfServicePermissionsForDB(tx, user, policy)
		if err != nil {
			return err
		}
		if !permissions.CanManageOwnCards {
			return ErrCardSelfServiceDisabled
		}
		if card.Label == label {
			return nil
		}
		return tx.Model(&card).Update("label", label).Error
	})
}

// CreatePairedCard enforces both self-service permission and the optional
// active-card limit at the moment the reader assigns the card.
func (s *Store) CreatePairedCard(userID uint, uid string, adminInitiated bool) error {
	hash, prefix := cardUIDHashAndPrefix(uid)
	return s.db.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		policy, err := cardPermissionPolicyFromDB(tx)
		if err != nil {
			return err
		}
		permissions, err := cardSelfServicePermissionsForDB(tx, user, policy)
		if err != nil {
			return err
		}
		if !adminInitiated && !permissions.CanCreateOwnCards {
			return ErrCardSelfServiceDisabled
		}
		if permissions.CardLimitReached {
			return ErrCardLimitReached
		}

		card := &Card{UserID: userID, CardUID: hash, CardUIDPrefix: prefix, Active: true}
		if err := tx.Create(card).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return ErrDuplicate
			}
			return err
		}
		return nil
	})
}

func parseMaxCardsPerUser(value string) (int, error) {
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 0 {
		return 0, ErrInvalidCardLimit
	}
	return limit, nil
}
