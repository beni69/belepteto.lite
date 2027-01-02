package main

import "time"

type User struct {
	ID              uint    `gorm:"primaryKey"`
	Email           string  `gorm:"uniqueIndex;not null"`
	PasswordHash    string  `gorm:"not null"`
	OIDCIssuer      *string `gorm:"column:oidc_issuer;uniqueIndex:idx_users_oidc_identity,priority:1"`
	OIDCSubject     *string `gorm:"column:oidc_subject;uniqueIndex:idx_users_oidc_identity,priority:2"`
	Admin           bool    `gorm:"not null;default:false"`
	Active          bool    `gorm:"not null;default:true"`
	PermanentAccess bool    `gorm:"not null;default:true"`
	// CardOverrides holds this user's exceptions to the role defaults in
	// CardPolicy.
	CardOverrides CardOverrides `gorm:"embedded;embeddedPrefix:card_override_"`
	CreatedAt     time.Time
	Cards         []Card        `gorm:"constraint:OnDelete:CASCADE"`
	Sessions      []Session     `gorm:"constraint:OnDelete:CASCADE"`
	AccessGrants  []AccessGrant `gorm:"constraint:OnDelete:CASCADE"`
}

type Session struct {
	ID        string `gorm:"primaryKey"`
	UserID    uint   `gorm:"index;not null"`
	ExpiresAt time.Time
	CreatedAt time.Time
}

type Card struct {
	ID uint `gorm:"primaryKey"`
	// CardUID stores the SHA-256 hash of the normalized reader UID. It is the
	// lookup key; the raw UID is never persisted in this field.
	CardUID string `gorm:"uniqueIndex;not null"`
	// CardUIDPlain is the normalized reader UID. The controller's localDB sync
	// needs it to send `dbControl add <uid>`. It is nil for cards paired before
	// the column existed until the card is scanned again. It is never shown in
	// the UI, and card-read/entry logs stay hash-only.
	CardUIDPlain *string `gorm:"column:card_uid_plain"`
	// CardUIDPrefix contains the first two characters of the normalized UID for
	// display in the frontend. It is intentionally stored separately because a
	// one-way hash cannot recover a display prefix.
	CardUIDPrefix string `gorm:"column:card_uid_prefix"`
	UserID        uint   `gorm:"index;not null"`
	Label         string
	Active        bool `gorm:"not null;default:true"`
	// AdminSuspended distinguishes an administrator block from a user's own
	// suspension so the owner cannot reactivate an admin-blocked card.
	AdminSuspended bool `gorm:"not null;default:false"`
	CreatedAt      time.Time
}

// Suspended reports whether the owner or an administrator suspended the card.
func (c *Card) Suspended() bool { return !c.Active || c.AdminSuspended }

// AccessGrant allows a user to enter during one half-open time interval:
// ValidFrom <= now < ValidUntil. ExternalSource/ScopeRef/ExternalRef are nil
// for grants created by an administrator in the web UI.
type AccessGrant struct {
	ID uint `gorm:"primaryKey"`

	UserID     uint       `gorm:"not null;index:idx_access_grant_window,priority:1"`
	ValidFrom  time.Time  `gorm:"not null;index:idx_access_grant_window,priority:2"`
	ValidUntil time.Time  `gorm:"not null"`
	RevokedAt  *time.Time `gorm:"index"`

	ExternalSource *string `gorm:"uniqueIndex:idx_access_grant_external,priority:1;index:idx_access_grant_scope,priority:1"`
	ScopeRef       *string `gorm:"uniqueIndex:idx_access_grant_external,priority:2;index:idx_access_grant_scope,priority:2"`
	ExternalRef    *string `gorm:"uniqueIndex:idx_access_grant_external,priority:3"`

	CreatedAt time.Time
	UpdatedAt time.Time
}

// RecurringAccessSchedule grants access during a weekly local-time window on
// selected start days, bounded by an inclusive date range.
type RecurringAccessSchedule struct {
	ID     uint `gorm:"primaryKey"`
	UserID uint `gorm:"not null;index:idx_recurring_access_user,priority:1"`

	WeekdayMask int    `gorm:"not null"`
	StartMinute int    `gorm:"not null"`
	EndMinute   int    `gorm:"not null"`
	FromDate    string `gorm:"not null"`
	ToDate      string `gorm:"not null"`
	TimeZone    string `gorm:"not null"`

	RevokedAt *time.Time `gorm:"index:idx_recurring_access_user,priority:2"`

	ExternalSource *string `gorm:"uniqueIndex:idx_recurring_access_external,priority:1;index:idx_recurring_access_scope,priority:1"`
	ScopeRef       *string `gorm:"uniqueIndex:idx_recurring_access_external,priority:2;index:idx_recurring_access_scope,priority:2"`
	ExternalRef    *string `gorm:"uniqueIndex:idx_recurring_access_external,priority:3"`

	CreatedAt time.Time
	UpdatedAt time.Time
}

// AccessGrantSync stores the last accepted version of an external source's
// desired state for one opaque scope. It makes retries idempotent and prevents
// an older snapshot from overwriting a newer one.
type AccessGrantSync struct {
	ID          uint   `gorm:"primaryKey"`
	Source      string `gorm:"not null;uniqueIndex:idx_access_grant_sync,priority:1"`
	ScopeRef    string `gorm:"not null;uniqueIndex:idx_access_grant_sync,priority:2"`
	Revision    uint64 `gorm:"not null"`
	PayloadHash string `gorm:"not null"`
	UpdatedAt   time.Time
}

// SourceServer marks log rows for events the server handled itself. Rows
// reported by the controller afterwards use the EntryMsg type instead:
// EntryOffline, EntryTimeout, or EntryManual.
const SourceServer = "server"

type CardRead struct {
	ID uint `gorm:"primaryKey"`
	// CardUID stores the SHA-256 hash of the normalized reader UID.
	CardUID string `gorm:"index;not null"`
	// CardUIDPrefix contains the first two characters of the normalized UID for
	// the admin log, without exposing the hash or raw UID.
	CardUIDPrefix string    `gorm:"column:card_uid_prefix"`
	UserID        *uint     `gorm:"index"`
	Accepted      bool      `gorm:"not null"`
	Source        string    `gorm:"not null;default:server"`
	CreatedAt     time.Time `gorm:"index"`
}

type Entry struct {
	ID uint `gorm:"primaryKey"`
	// UserID is nil if the person is not known: for openings with the physical
	// button, and for cards that were unpaired before the controller reported
	// that it had accepted them.
	UserID *uint `gorm:"index"`
	// CardUID is nil for entries opened without a card. When present, it stores
	// the SHA-256 hash of the normalized reader UID.
	CardUID *string `gorm:"index"`
	// CardUIDPrefix is nil when CardUID is nil and otherwise contains the first
	// two characters of the normalized UID for the admin log.
	CardUIDPrefix *string `gorm:"column:card_uid_prefix"`
	Source        string  `gorm:"not null;default:server"`
	// APIClientID and APIClient are the ID and name of the API client that opened
	// the door on the user's behalf. Names are not unique. Both are copies, so that
	// the log outlives the client.
	APIClientID *uint
	APIClient   *string   `gorm:"column:api_client"`
	CreatedAt   time.Time `gorm:"index"`
}
