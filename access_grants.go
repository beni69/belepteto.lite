package main

import (
	"errors"
	"sort"
	"strings"
	"time"
	_ "time/tzdata"

	"gorm.io/gorm"
)

var ErrInactiveUser = errors.New("user is inactive")

// ExternalAccessGrant is one time window in a versioned, externally-managed
// desired-state snapshot. ExternalRef is stable within its source and scope.
type ExternalAccessGrant struct {
	ExternalRef string    `json:"external_ref"`
	Email       string    `json:"email"`
	ValidFrom   time.Time `json:"valid_from"`
	ValidUntil  time.Time `json:"valid_until"`
}

type ExternalRecurringAccessSchedule struct {
	ExternalRef string   `json:"external_ref"`
	Email       string   `json:"email"`
	DaysOfWeek  []string `json:"days_of_week"`
	StartTime   string   `json:"start_time"`
	EndTime     string   `json:"end_time"`
	FromDate    string   `json:"from_date"`
	ToDate      string   `json:"to_date"`
	TimeZone    string   `json:"time_zone"`
}

type ExternalAccessGrantSetRequest struct {
	Source             string                            `json:"source"`
	ScopeRef           string                            `json:"scope_ref"`
	Revision           uint64                            `json:"revision"`
	Grants             []ExternalAccessGrant             `json:"grants"`
	RecurringSchedules []ExternalRecurringAccessSchedule `json:"recurring_schedules,omitempty"`
}

type ExternalAccessGrantSetResult struct {
	Source                 string   `json:"source"`
	ScopeRef               string   `json:"scope_ref"`
	Revision               uint64   `json:"revision"`
	Applied                bool     `json:"applied"`
	RevisionAdvanced       bool     `json:"revision_advanced"`
	GrantCount             int      `json:"grant_count"`
	RecurringScheduleCount int      `json:"recurring_schedule_count,omitempty"`
	UsersWithAlwaysAccess  []string `json:"users_with_always_access,omitempty"`
}

type ExternalAccessGrantState struct {
	ExternalRef     string    `json:"external_ref"`
	Email           string    `json:"email"`
	ValidFrom       time.Time `json:"valid_from"`
	ValidUntil      time.Time `json:"valid_until"`
	PermanentAccess bool      `json:"permanent_access"`
}

type ExternalRecurringAccessScheduleState struct {
	ExternalRef     string   `json:"external_ref"`
	Email           string   `json:"email"`
	DaysOfWeek      []string `json:"days_of_week"`
	StartTime       string   `json:"start_time"`
	EndTime         string   `json:"end_time"`
	FromDate        string   `json:"from_date"`
	ToDate          string   `json:"to_date"`
	TimeZone        string   `json:"time_zone"`
	PermanentAccess bool     `json:"permanent_access"`
}

type ExternalAccessGrantSetState struct {
	Source             string                                 `json:"source"`
	ScopeRef           string                                 `json:"scope_ref"`
	Revision           uint64                                 `json:"revision"`
	Grants             []ExternalAccessGrantState             `json:"grants"`
	RecurringSchedules []ExternalRecurringAccessScheduleState `json:"recurring_schedules,omitempty"`
}

// AccessGrantView describes an entry window for the web UI and the API. State is
// the machine-readable form of Status.
type AccessGrantView struct {
	ID           uint
	UserID       uint
	ValidFrom    time.Time
	ValidUntil   time.Time
	State        accessState
	Email        string
	FromDisplay  string
	UntilDisplay string
	Status       string
	SourceLabel  string
	External     bool
}

// accessState tells whether an entry window or recurring schedule applies now.
type accessState string

const (
	accessUpcoming     accessState = "upcoming"
	accessActive       accessState = "active"
	accessWaiting      accessState = "waiting" // a schedule between two windows
	accessEnded        accessState = "ended"
	accessUserInactive accessState = "user_inactive"
)

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func validAccessWindow(from, until time.Time) bool {
	return !from.IsZero() && !until.IsZero() && until.After(from)
}

// CreateManualAccessGrant adds a single time window on behalf of an
// administrator and returns its ID.
func (s *Store) CreateManualAccessGrant(userID uint, from, until time.Time) (uint, error) {
	if !validAccessWindow(from, until) {
		return 0, ErrInvalidWindow
	}

	var grant AccessGrant
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if !user.Active {
			return ErrInactiveUser
		}

		grant = AccessGrant{
			UserID:     user.ID,
			ValidFrom:  from.UTC(),
			ValidUntil: until.UTC(),
		}
		return tx.Create(&grant).Error
	})
	return grant.ID, err
}

func (s *Store) SetUserPermanentAccess(userID uint, permanent bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		return tx.Model(&user).Update("permanent_access", permanent).Error
	})
}

func (s *Store) HasActiveAccessGrant(userID uint, at time.Time) (bool, error) {
	var count int64
	at = at.UTC()
	err := s.db.Model(&AccessGrant{}).
		Where("user_id = ? AND revoked_at IS NULL AND valid_from <= ? AND valid_until > ?", userID, at, at).
		Count(&count).Error
	if err != nil || count > 0 {
		return count > 0, err
	}
	return s.HasActiveRecurringAccessSchedule(userID, at)
}

func (s *Store) RevokeAccessGrant(id uint, at time.Time) error {
	result := s.db.Model(&AccessGrant{}).
		Where("id = ? AND revoked_at IS NULL", id).
		Update("revoked_at", at.UTC())
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListVisibleAccessGrants(now time.Time) ([]AccessGrantView, error) {
	return s.accessGrantViews(now, "access_grants.valid_until > ?", now.UTC())
}

// AccessGrantByID returns an entry window that has not been revoked.
func (s *Store) AccessGrantByID(id uint, now time.Time) (AccessGrantView, error) {
	views, err := s.accessGrantViews(now, "access_grants.id = ?", id)
	if err == nil && len(views) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return AccessGrantView{}, err
	}
	return views[0], nil
}

func (s *Store) accessGrantViews(now time.Time, condition string, arg any) ([]AccessGrantView, error) {
	type row struct {
		ID             uint
		UserID         uint
		Email          string
		Active         bool
		ValidFrom      time.Time
		ValidUntil     time.Time
		ExternalSource *string
	}

	var rows []row
	now = now.UTC()
	err := s.db.Table("access_grants").
		Select("access_grants.id, access_grants.user_id, users.email, users.active, access_grants.valid_from, access_grants.valid_until, access_grants.external_source").
		Joins("JOIN users ON users.id = access_grants.user_id").
		Where("access_grants.revoked_at IS NULL").
		Where(condition, arg).
		Order("access_grants.valid_from ASC, users.email ASC, access_grants.id ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	views := make([]AccessGrantView, 0, len(rows))
	for _, item := range rows {
		state, status := accessUpcoming, "Starts later"
		switch {
		case !item.Active:
			state, status = accessUserInactive, "Person inactive"
		case !now.Before(item.ValidUntil):
			state, status = accessEnded, "Ended"
		case !now.Before(item.ValidFrom):
			state, status = accessActive, "Window active"
		}

		sourceLabel := "Added here"
		external := item.ExternalSource != nil && *item.ExternalSource != ""
		if external {
			sourceLabel = "Managed by another system"
		}
		views = append(views, AccessGrantView{
			ID:           item.ID,
			UserID:       item.UserID,
			ValidFrom:    item.ValidFrom,
			ValidUntil:   item.ValidUntil,
			State:        state,
			Email:        item.Email,
			FromDisplay:  item.ValidFrom.In(time.Local).Format("2006-01-02 15:04"),
			UntilDisplay: item.ValidUntil.In(time.Local).Format("2006-01-02 15:04"),
			Status:       status,
			SourceLabel:  sourceLabel,
			External:     external,
		})
	}
	return views, nil
}

func (s *Store) ReplaceExternalAccessGrantSet(req ExternalAccessGrantSetRequest, payloadHash string, now time.Time) (ExternalAccessGrantSetResult, error) {
	result := ExternalAccessGrantSetResult{
		Source:   req.Source,
		ScopeRef: req.ScopeRef,
		Revision: req.Revision,
		Applied:  true,
	}
	if req.Revision == 0 || req.Source == "" || req.ScopeRef == "" || payloadHash == "" {
		return result, ErrInvalidWindow
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	err := s.db.Transaction(func(tx *gorm.DB) error {
		var current AccessGrantSync
		err := tx.Where("source = ? AND scope_ref = ?", req.Source, req.ScopeRef).First(&current).Error
		hasCurrent := err == nil
		sameRevision := false
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if hasCurrent {
			switch {
			case req.Revision < current.Revision:
				return ErrStaleRevision
			case req.Revision == current.Revision && payloadHash != current.PayloadHash:
				return ErrRevisionConflict
			case req.Revision == current.Revision:
				// Reconcile even on an exact retry so the source can repair local
				// drift while keeping the request idempotent.
				sameRevision = true
			}
		}

		usersByRef := make(map[string]User, len(req.Grants)+len(req.RecurringSchedules))
		alwaysAllowed := make(map[string]struct{})
		seenRefs := make(map[string]struct{}, len(req.Grants))
		for _, grant := range req.Grants {
			if grant.ExternalRef == "" || !validAccessWindow(grant.ValidFrom, grant.ValidUntil) {
				return ErrInvalidWindow
			}
			if _, exists := seenRefs[grant.ExternalRef]; exists {
				return ErrDuplicate
			}
			seenRefs[grant.ExternalRef] = struct{}{}

			user, err := userByEmail(tx, grant.Email)
			if err != nil {
				return err
			}
			if !user.Active {
				return ErrInactiveUser
			}
			usersByRef[grant.ExternalRef] = *user
			if user.PermanentAccess {
				alwaysAllowed[user.Email] = struct{}{}
			}
		}
		for _, schedule := range req.RecurringSchedules {
			if strings.TrimSpace(schedule.ExternalRef) == "" {
				return ErrInvalidRecurringAccessSchedule
			}
			if _, exists := seenRefs[schedule.ExternalRef]; exists {
				return ErrDuplicate
			}
			seenRefs[schedule.ExternalRef] = struct{}{}
			if _, err := recurringAccessScheduleFromSpec(schedule); err != nil {
				return err
			}

			user, err := userByEmail(tx, schedule.Email)
			if err != nil {
				return err
			}
			if !user.Active {
				return ErrInactiveUser
			}
			usersByRef[schedule.ExternalRef] = *user
			if user.PermanentAccess {
				alwaysAllowed[user.Email] = struct{}{}
			}
		}

		if err := tx.Model(&AccessGrant{}).
			Where("external_source = ? AND scope_ref = ? AND revoked_at IS NULL", req.Source, req.ScopeRef).
			Update("revoked_at", now).Error; err != nil {
			return err
		}
		if err := tx.Model(&RecurringAccessSchedule{}).
			Where("external_source = ? AND scope_ref = ? AND revoked_at IS NULL", req.Source, req.ScopeRef).
			Update("revoked_at", now).Error; err != nil {
			return err
		}

		for _, grant := range req.Grants {
			user := usersByRef[grant.ExternalRef]
			var existing AccessGrant
			err := tx.Where("external_source = ? AND scope_ref = ? AND external_ref = ?", req.Source, req.ScopeRef, grant.ExternalRef).
				First(&existing).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if errors.Is(err, gorm.ErrRecordNotFound) {
				source, scope, externalRef := req.Source, req.ScopeRef, grant.ExternalRef
				if err := tx.Create(&AccessGrant{
					UserID:         user.ID,
					ValidFrom:      grant.ValidFrom.UTC(),
					ValidUntil:     grant.ValidUntil.UTC(),
					ExternalSource: &source,
					ScopeRef:       &scope,
					ExternalRef:    &externalRef,
				}).Error; err != nil {
					return err
				}
				continue
			}
			if err := tx.Model(&existing).Updates(map[string]any{
				"user_id":     user.ID,
				"valid_from":  grant.ValidFrom.UTC(),
				"valid_until": grant.ValidUntil.UTC(),
				"revoked_at":  nil,
				"updated_at":  now,
			}).Error; err != nil {
				return err
			}
		}

		for _, scheduleSpec := range req.RecurringSchedules {
			user := usersByRef[scheduleSpec.ExternalRef]
			pattern, err := recurringAccessScheduleFromSpec(scheduleSpec)
			if err != nil {
				return err
			}
			var existing RecurringAccessSchedule
			err = tx.Where("external_source = ? AND scope_ref = ? AND external_ref = ?", req.Source, req.ScopeRef, scheduleSpec.ExternalRef).
				First(&existing).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if errors.Is(err, gorm.ErrRecordNotFound) {
				source, scope, externalRef := req.Source, req.ScopeRef, scheduleSpec.ExternalRef
				pattern.UserID = user.ID
				pattern.ExternalSource = &source
				pattern.ScopeRef = &scope
				pattern.ExternalRef = &externalRef
				if err := tx.Create(&pattern).Error; err != nil {
					return err
				}
				continue
			}
			if err := tx.Model(&existing).Updates(map[string]any{
				"user_id":      user.ID,
				"weekday_mask": pattern.WeekdayMask,
				"start_minute": pattern.StartMinute,
				"end_minute":   pattern.EndMinute,
				"from_date":    pattern.FromDate,
				"to_date":      pattern.ToDate,
				"time_zone":    pattern.TimeZone,
				"revoked_at":   nil,
				"updated_at":   now,
			}).Error; err != nil {
				return err
			}
		}

		if hasCurrent && !sameRevision {
			if err := tx.Model(&current).Updates(map[string]any{
				"revision":     req.Revision,
				"payload_hash": payloadHash,
				"updated_at":   now,
			}).Error; err != nil {
				return err
			}
		} else if !hasCurrent {
			if err := tx.Create(&AccessGrantSync{
				Source:      req.Source,
				ScopeRef:    req.ScopeRef,
				Revision:    req.Revision,
				PayloadHash: payloadHash,
				UpdatedAt:   now,
			}).Error; err != nil {
				return err
			}
		}

		result.GrantCount = len(req.Grants)
		result.RecurringScheduleCount = len(req.RecurringSchedules)
		result.RevisionAdvanced = !sameRevision
		result.UsersWithAlwaysAccess = sortedKeys(alwaysAllowed)
		return nil
	})
	return result, err
}

func (s *Store) ExternalAccessGrantSet(source, scopeRef string) (ExternalAccessGrantSetState, error) {
	var syncState AccessGrantSync
	if err := s.db.Where("source = ? AND scope_ref = ?", source, scopeRef).First(&syncState).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ExternalAccessGrantSetState{}, ErrNotFound
		}
		return ExternalAccessGrantSetState{}, err
	}

	var rows []struct {
		ExternalRef     string
		Email           string
		ValidFrom       time.Time
		ValidUntil      time.Time
		PermanentAccess bool
	}
	if err := s.db.Table("access_grants").
		Select("access_grants.external_ref, users.email, access_grants.valid_from, access_grants.valid_until, users.permanent_access").
		Joins("JOIN users ON users.id = access_grants.user_id").
		Where("access_grants.external_source = ? AND access_grants.scope_ref = ? AND access_grants.revoked_at IS NULL", source, scopeRef).
		Order("access_grants.external_ref ASC").
		Scan(&rows).Error; err != nil {
		return ExternalAccessGrantSetState{}, err
	}

	state := ExternalAccessGrantSetState{
		Source:   source,
		ScopeRef: scopeRef,
		Revision: syncState.Revision,
		Grants:   make([]ExternalAccessGrantState, 0, len(rows)),
	}
	for _, row := range rows {
		state.Grants = append(state.Grants, ExternalAccessGrantState{
			ExternalRef:     row.ExternalRef,
			Email:           row.Email,
			ValidFrom:       row.ValidFrom,
			ValidUntil:      row.ValidUntil,
			PermanentAccess: row.PermanentAccess,
		})
	}

	var recurringRows []struct {
		ExternalRef     string
		Email           string
		WeekdayMask     int
		StartMinute     int
		EndMinute       int
		FromDate        string
		ToDate          string
		TimeZone        string
		PermanentAccess bool
	}
	if err := s.db.Table("recurring_access_schedules").
		Select("recurring_access_schedules.external_ref, users.email, recurring_access_schedules.weekday_mask, recurring_access_schedules.start_minute, recurring_access_schedules.end_minute, recurring_access_schedules.from_date, recurring_access_schedules.to_date, recurring_access_schedules.time_zone, users.permanent_access").
		Joins("JOIN users ON users.id = recurring_access_schedules.user_id").
		Where("recurring_access_schedules.external_source = ? AND recurring_access_schedules.scope_ref = ? AND recurring_access_schedules.revoked_at IS NULL", source, scopeRef).
		Order("recurring_access_schedules.external_ref ASC").
		Scan(&recurringRows).Error; err != nil {
		return ExternalAccessGrantSetState{}, err
	}
	state.RecurringSchedules = make([]ExternalRecurringAccessScheduleState, 0, len(recurringRows))
	for _, row := range recurringRows {
		state.RecurringSchedules = append(state.RecurringSchedules, ExternalRecurringAccessScheduleState{
			ExternalRef:     row.ExternalRef,
			Email:           row.Email,
			DaysOfWeek:      recurringWeekdayNames(row.WeekdayMask),
			StartTime:       formatRecurringClock(row.StartMinute),
			EndTime:         formatRecurringClock(row.EndMinute),
			FromDate:        row.FromDate,
			ToDate:          row.ToDate,
			TimeZone:        row.TimeZone,
			PermanentAccess: row.PermanentAccess,
		})
	}
	return state, nil
}

func userByEmail(db *gorm.DB, email string) (*User, error) {
	var users []User
	if err := db.Where("LOWER(email) = ?", normalizeEmail(email)).Limit(2).Find(&users).Error; err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, ErrNotFound
	}
	if len(users) > 1 {
		return nil, ErrAmbiguousEmail
	}
	return &users[0], nil
}

func sortedKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
