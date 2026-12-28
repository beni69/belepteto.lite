package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The app runs in one of two modes. Advanced mode has every feature. Simple
// mode, the default, leaves out everything that limits when a user may enter:
// scheduled-only users, entry times, recurring schedules, and the external
// access API.
//
// In simple mode every user has PermanentAccess set: nothing there can clear it,
// and ResolveAdvancedMode never picks simple mode for a database where someone
// lacks it. Door decisions and the controller card sync therefore need no mode
// checks and behave identically in both modes.

const (
	advancedModeEnv     = "BELEPTETO_ADVANCED_MODE"
	advancedModeSetting = "advanced_mode"
)

// appSetting is a persistent instance-wide setting.
type appSetting struct {
	Key   string `gorm:"primaryKey"`
	Value string `gorm:"not null"`
}

func (appSetting) TableName() string { return "app_settings" }

// parseAdvancedMode reads the BELEPTETO_ADVANCED_MODE value. Empty means not
// requested; anything that is not a boolean is an error, so a typo does not
// silently leave the app in simple mode.
func parseAdvancedMode(value string) (bool, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return false, nil
	}
	requested, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false, got %q", advancedModeEnv, value)
	}
	return requested, nil
}

// ResolveAdvancedMode reports whether the app runs in advanced mode. The switch
// to advanced mode is one-way: once stored, it applies no matter what is
// requested later.
//
// A database that already has scheduled-only users is switched even when
// advanced mode was not requested. This covers installations that predate the
// two modes: running them in simple mode would either give those users
// unrestricted access or hide the restriction from administrators.
func (s *Store) ResolveAdvancedMode(requested bool) (bool, error) {
	advanced := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var setting appSetting
		err := tx.Where("key = ?", advancedModeSetting).First(&setting).Error
		if err == nil {
			advanced = true
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		if !requested {
			var scheduledOnly int64
			if err := tx.Model(&User{}).Where("permanent_access = ?", false).Count(&scheduledOnly).Error; err != nil {
				return err
			}
			if scheduledOnly == 0 {
				return nil
			}
		}

		advanced = true
		return tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&appSetting{Key: advancedModeSetting, Value: "true"}).Error
	})
	if err != nil {
		return false, fmt.Errorf("resolve app mode: %w", err)
	}
	return advanced, nil
}
