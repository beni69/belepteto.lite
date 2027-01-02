package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var (
	ErrNotFound             = errors.New("not found")
	ErrDuplicate            = errors.New("already exists")
	ErrCardSuspendedByAdmin = errors.New("card is suspended by an administrator")
	ErrAmbiguousEmail       = errors.New("email matches more than one user")
	ErrLastAdmin            = errors.New("cannot remove the last active admin")
	ErrInvalidWindow        = errors.New("invalid access time window")
	ErrStaleRevision        = errors.New("snapshot revision is older than the current revision")
	ErrRevisionConflict     = errors.New("snapshot revision was already used with different data")
	ErrOIDCIdentityConflict = errors.New("OIDC identity is already linked to another account")
)

type Store struct {
	db *gorm.DB
}

const (
	legacyCardUIDCanonicalColumn = "card_uid_canonical"
	cardUIDHashMigrationName     = "card_uid_sha256"
	cardUIDHashMigrationVersion  = 1
)

type schemaMigration struct {
	Name    string `gorm:"primaryKey"`
	Version int    `gorm:"not null"`
}

func (schemaMigration) TableName() string { return "schema_migrations" }

func OpenStore(dsn string) (*Store, error) {
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:         logger.Default.LogMode(logger.Silent),
		TranslateError: true,
	})
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	if err := migrateEntryUserOptional(db); err != nil {
		return nil, fmt.Errorf("make entry user optional: %w", err)
	}
	if err := db.AutoMigrate(&User{}, &Session{}, &Card{}, &AccessGrant{}, &RecurringAccessSchedule{}, &AccessGrantSync{}, &CardRead{}, &Entry{}, &schemaMigration{}, &appSetting{}, &APIToken{}, &APIClient{}); err != nil {
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if err := migrateCardUID(db); err != nil {
		return nil, fmt.Errorf("migrate card UID data: %w", err)
	}

	return &Store{db: db}, nil
}

// migrateEntryUserOptional drops the NOT NULL constraint that entries.user_id
// had before entries without a known person were recorded. AutoMigrate never
// relaxes a constraint. This must run before AutoMigrate, which restores the
// indexes that are lost when SQLite rebuilds the table.
func migrateEntryUserOptional(db *gorm.DB) error {
	if !db.Migrator().HasTable(&Entry{}) {
		return nil
	}
	columns, err := db.Migrator().ColumnTypes(&Entry{})
	if err != nil {
		return err
	}
	for _, column := range columns {
		if nullable, ok := column.Nullable(); column.Name() == "user_id" && ok && !nullable {
			return db.Migrator().AlterColumn(&Entry{}, "UserID")
		}
	}
	return nil
}

// migrateCardUID hashes existing plaintext UIDs and records the migration so
// the operation is not repeated on later startups. The migration includes
// card reads and entries because all persisted UID-bearing values must use the
// same representation as cards.
func migrateCardUID(db *gorm.DB) error {
	var migration schemaMigration
	err := db.Where("name = ?", cardUIDHashMigrationName).First(&migration).Error
	if err == nil && migration.Version >= cardUIDHashMigrationVersion {
		return nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, table := range []string{"cards", "card_reads", "entries"} {
			if err := migrateUIDTable(tx, table); err != nil {
				return fmt.Errorf("hash UIDs in %s: %w", table, err)
			}
		}

		if tx.Migrator().HasTable(&Card{}) && tx.Migrator().HasColumn(&Card{}, legacyCardUIDCanonicalColumn) {
			if err := dropLegacyCardUIDColumn(tx); err != nil {
				return fmt.Errorf("drop %s: %w", legacyCardUIDCanonicalColumn, err)
			}
		}

		if err := tx.Where("name = ?", cardUIDHashMigrationName).Delete(&schemaMigration{}).Error; err != nil {
			return fmt.Errorf("replace card UID migration marker: %w", err)
		}
		if err := tx.Create(&schemaMigration{
			Name:    cardUIDHashMigrationName,
			Version: cardUIDHashMigrationVersion,
		}).Error; err != nil {
			return fmt.Errorf("write card UID migration marker: %w", err)
		}
		return nil
	})
}

// migrateUIDTable hashes every non-null card_uid and derives its safe display
// prefix. The prefix is deliberately kept in a separate column because it is
// impossible to recover it from a one-way hash.
func migrateUIDTable(tx *gorm.DB, table string) error {
	var rows []struct {
		ID      uint    `gorm:"column:id"`
		CardUID *string `gorm:"column:card_uid"`
	}
	if err := tx.Table(table).Select("id, card_uid").Find(&rows).Error; err != nil {
		return err
	}

	for _, row := range rows {
		if row.CardUID == nil {
			continue
		}
		hash, prefix := cardUIDHashAndPrefix(*row.CardUID)
		if err := tx.Table(table).Where("id = ?", row.ID).Updates(map[string]any{
			"card_uid":        hash,
			"card_uid_prefix": prefix,
		}).Error; err != nil {
			return fmt.Errorf("update row %d: %w", row.ID, err)
		}
	}
	return nil
}

func dropLegacyCardUIDColumn(tx *gorm.DB) error {
	// The old column had a unique index in some database versions. SQLite
	// refuses to drop an indexed column, so remove any legacy index that refers
	// to it before dropping the column itself.
	var indexes []struct {
		Name string
	}
	if err := tx.Raw(
		"SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql LIKE ?",
		"cards", "%card_uid_canonical%",
	).Scan(&indexes).Error; err != nil {
		return err
	}
	for _, index := range indexes {
		quotedName := `"` + strings.ReplaceAll(index.Name, `"`, `""`) + `"`
		if err := tx.Exec("DROP INDEX " + quotedName).Error; err != nil {
			return err
		}
	}
	return tx.Exec("ALTER TABLE cards DROP COLUMN card_uid_canonical").Error
}

func normalizeCardUID(uid string) string {
	return strings.ToUpper(uid)
}

func cardUIDHashAndPrefix(uid string) (string, string) {
	normalized := normalizeCardUID(uid)
	digest := sha256.Sum256([]byte(normalized))
	prefix := normalized
	if len(prefix) > 2 {
		prefix = prefix[:2]
	}
	return hex.EncodeToString(digest[:]), prefix
}

func hashCardUID(uid string) string {
	hash, _ := cardUIDHashAndPrefix(uid)
	return hash
}

func cardUIDPrefix(uid string) string {
	_, prefix := cardUIDHashAndPrefix(uid)
	return prefix
}

func (s *Store) CreateUser(u *User) error {
	return s.createUser(u, true)
}

// CreateUserWithAccess creates a user with an explicit door access policy.
// CreateUser remains always-allowed by default for existing callers.
func (s *Store) CreateUserWithAccess(u *User, permanentAccess bool) error {
	return s.createUser(u, permanentAccess)
}

func (s *Store) createUser(u *User, permanentAccess bool) error {
	u.Email = normalizeEmail(u.Email)
	if u.Email == "" {
		return errors.New("email is required")
	}
	for i := range u.Cards {
		prepareCardUID(&u.Cards[i])
	}

	// GORM applies the bool column default to a zero value during Create. Insert
	// with the legacy true value, then explicitly update to false in the same
	// transaction when scheduled-only access was requested.
	u.PermanentAccess = true
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var existing int64
		if err := tx.Model(&User{}).Where("LOWER(email) = ?", u.Email).Count(&existing).Error; err != nil {
			return err
		}
		if existing > 0 {
			return ErrDuplicate
		}

		if err := tx.Create(u).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return ErrDuplicate
			}
			return err
		}
		if !permanentAccess {
			return tx.Model(&User{}).Where("id = ?", u.ID).UpdateColumn("permanent_access", false).Error
		}
		return nil
	})
	if err != nil {
		return err
	}
	u.PermanentAccess = permanentAccess
	return nil
}

// SetUserActive toggles a user's active flag. Deactivating also revokes all of
// the user's sessions and API tokens. Both happen or neither does, so nothing
// from before works again if the user is reactivated.
func (s *Store) SetUserActive(id uint, active bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&User{}).Where("id = ?", id).Update("active", active)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		if active {
			return nil
		}
		return deleteOtherUserSessions(tx, id, credential{})
	})
}

// SetUserAdmin changes a user's administrator role without allowing the last
// active administrator to be removed.
func (s *Store) SetUserAdmin(id uint, admin bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := tx.First(&user, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if user.Admin == admin {
			return nil
		}

		if !admin && user.Active {
			var activeAdmins int64
			if err := tx.Model(&User{}).Where("admin = ? AND active = ?", true, true).Count(&activeAdmins).Error; err != nil {
				return err
			}
			if activeAdmins <= 1 {
				return ErrLastAdmin
			}
		}

		res := tx.Model(&User{}).Where("id = ?", id).Update("admin", admin)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// SetUserPassword updates the password hash for the identified user and revokes
// all of their sessions and API tokens except keep. Both happen or neither does,
// so a changed password never leaves anything else signed in.
func (s *Store) SetUserPassword(id uint, passwordHash string, keep credential) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&User{}).Where("id = ?", id).Update("password_hash", passwordHash)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return deleteOtherUserSessions(tx, id, keep)
	})
}

func (s *Store) UserByEmail(email string) (*User, error) {
	var users []User
	err := s.db.Where("LOWER(email) = ?", normalizeEmail(email)).Limit(2).Find(&users).Error
	if err != nil {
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

// UserByOIDCIdentity finds a user by the issuer-scoped OIDC subject.
func (s *Store) UserByOIDCIdentity(issuer, subject string) (*User, error) {
	var u User
	err := s.db.Where("oidc_issuer = ? AND oidc_subject = ?", issuer, subject).First(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// LinkOIDCIdentity attaches a verified OIDC identity to an existing active
// local user. It never creates local accounts and will not overwrite an
// identity that has already been linked.
func (s *Store) LinkOIDCIdentity(issuer, subject, email string) (*User, error) {
	email = strings.TrimSpace(email)
	if strings.TrimSpace(issuer) == "" || strings.TrimSpace(subject) == "" || email == "" {
		return nil, ErrNotFound
	}

	var linked User
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// A concurrent callback may have linked this identity since the caller's
		// initial lookup. Resolve that identity before attempting an email link.
		var existing User
		err := tx.Where("oidc_issuer = ? AND oidc_subject = ?", issuer, subject).First(&existing).Error
		if err == nil {
			linked = existing
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		var matches []User
		if err := tx.Where("LOWER(email) = LOWER(?)", email).Limit(2).Find(&matches).Error; err != nil {
			return err
		}
		if len(matches) == 0 {
			return ErrNotFound
		}
		if len(matches) > 1 {
			return ErrAmbiguousEmail
		}

		user := matches[0]
		if !user.Active {
			return ErrNotFound
		}
		if user.OIDCIssuer != nil || user.OIDCSubject != nil {
			return ErrOIDCIdentityConflict
		}

		res := tx.Model(&User{}).
			Where("id = ? AND oidc_issuer IS NULL AND oidc_subject IS NULL", user.ID).
			Updates(map[string]any{"oidc_issuer": issuer, "oidc_subject": subject})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrOIDCIdentityConflict
		}
		user.OIDCIssuer = &issuer
		user.OIDCSubject = &subject
		linked = user
		return nil
	})
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		// A simultaneous login can win the unique issuer/subject index. Accept
		// that result only if it resolved to an active user.
		user, lookupErr := s.UserByOIDCIdentity(issuer, subject)
		if lookupErr == nil && user.Active {
			return user, nil
		}
		return nil, ErrOIDCIdentityConflict
	}
	if err != nil {
		return nil, err
	}
	if !linked.Active {
		return nil, ErrNotFound
	}
	return &linked, nil
}

func (s *Store) UserByID(id uint) (*User, error) {
	var u User
	err := s.db.First(&u, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) ListUsers() ([]User, error) {
	var users []User
	err := s.db.Order("created_at asc").Find(&users).Error
	return users, err
}

func (s *Store) ListUsersWithCards() ([]User, error) {
	var users []User
	err := s.db.Preload("Cards").Order("created_at asc").Find(&users).Error
	return users, err
}

type userListFilter struct {
	Search string // part of the email
	Email  string // the whole email
	Status string
	Role   string
	Access string
}

func (s *Store) ListUsersWithCardsFiltered(filter userListFilter) ([]User, error) {
	var users []User
	err := s.filteredUsers(filter).Preload("Cards").Order("created_at asc").Find(&users).Error
	return users, err
}

// ListUsersPage is ListUsersWithCardsFiltered for one page. It also returns the
// total count for the filter.
func (s *Store) ListUsersPage(filter userListFilter, limit, offset int) ([]User, int64, error) {
	var total int64
	if err := s.filteredUsers(filter).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var users []User
	err := s.filteredUsers(filter).Preload("Cards").Order("created_at asc, id asc").
		Limit(limit).Offset(offset).Find(&users).Error
	return users, total, err
}

func (s *Store) filteredUsers(filter userListFilter) *gorm.DB {
	q := s.db.Model(&User{})
	if filter.Search != "" {
		// Not LIKE, which would treat _ and % in an email as wildcards.
		q = q.Where("INSTR(LOWER(email), ?) > 0", strings.ToLower(filter.Search))
	}
	if filter.Email != "" {
		q = q.Where("LOWER(email) = ?", normalizeEmail(filter.Email))
	}
	switch filter.Status {
	case "active":
		q = q.Where("active = ?", true)
	case "inactive":
		q = q.Where("active = ?", false)
	}
	switch filter.Role {
	case "admin":
		q = q.Where("admin = ?", true)
	case "user":
		q = q.Where("admin = ?", false)
	}
	switch filter.Access {
	case "always":
		q = q.Where("permanent_access = ?", true)
	case "scheduled":
		q = q.Where("permanent_access = ?", false)
	}
	return q
}

func (s *Store) CardsByUser(userID uint) ([]Card, error) {
	var cards []Card
	err := s.db.Where("user_id = ?", userID).Order("created_at asc").Find(&cards).Error
	return cards, err
}

// UserCard returns a card only if it belongs to the given user.
func (s *Store) UserCard(userID, cardID uint) (*Card, error) {
	var card Card
	err := s.db.Where("id = ? AND user_id = ?", cardID, userID).First(&card).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &card, nil
}

// CreateCard inserts a card. The raw UID is normalized, hashed for lookups,
// kept in CardUIDPlain for the controller sync, and given its safe display
// prefix before it reaches the database.
func (s *Store) CreateCard(c *Card) error {
	prepareCardUID(c)
	err := s.db.Create(c).Error
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return ErrDuplicate
	}
	return err
}

func prepareCardUID(c *Card) {
	normalized := normalizeCardUID(c.CardUID)
	hash, prefix := cardUIDHashAndPrefix(normalized)
	c.CardUID = hash
	c.CardUIDPrefix = prefix
	c.CardUIDPlain = &normalized
}

// BackfillCardPlainUID stores the normalized UID on a card that matches its
// hash but was saved before plaintext UIDs were kept. Cards that already have
// a plaintext UID are left unchanged.
func (s *Store) BackfillCardPlainUID(uid string) (bool, error) {
	normalized := normalizeCardUID(uid)
	res := s.db.Model(&Card{}).
		Where("card_uid = ? AND card_uid_plain IS NULL", hashCardUID(normalized)).
		Update("card_uid_plain", normalized)
	return res.RowsAffected > 0, res.Error
}

// ControllerCard is one card that belongs in the controller's localDB. UID is
// nil when the card's plaintext UID has not been captured yet.
type ControllerCard struct {
	Hash string
	UID  *string
}

// ControllerCards returns every card that is permanently allowed to open the
// door: an active card owned by an active, always-allowed user. Time-limited
// users are excluded because the controller cannot evaluate their windows.
func (s *Store) ControllerCards() ([]ControllerCard, error) {
	var cards []ControllerCard
	err := s.db.Model(&Card{}).
		Select("cards.card_uid AS hash, cards.card_uid_plain AS uid").
		Joins("JOIN users ON users.id = cards.user_id").
		Where("cards.active = ? AND cards.admin_suspended = ? AND users.active = ? AND users.permanent_access = ?", true, false, true, true).
		Order("cards.id").
		Scan(&cards).Error
	return cards, err
}

// UserCardPlainUIDs returns the known plaintext UIDs of all of a user's cards.
func (s *Store) UserCardPlainUIDs(userID uint) ([]string, error) {
	var uids []string
	err := s.db.Model(&Card{}).
		Where("user_id = ? AND card_uid_plain IS NOT NULL", userID).
		Order("id").
		Pluck("card_uid_plain", &uids).Error
	return uids, err
}

// CardOwner returns the card matching the given UID after normalization and the
// user it is assigned to, or ErrNotFound. It also finds suspended cards and
// deactivated users, so it does not mean that the card may open the door.
func (s *Store) CardOwner(uid string) (*Card, *User, error) {
	var c Card
	err := s.db.Where("card_uid = ?", hashCardUID(uid)).First(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	u, err := s.UserByID(c.UserID)
	if err != nil {
		return nil, nil, err
	}
	return &c, u, nil
}

// DeleteUserCard removes a card only if it belongs to the given user and
// returns the removed card. Returns ErrNotFound if the card does not exist or
// is owned by someone else.
func (s *Store) DeleteUserCard(userID, cardID uint) (*Card, error) {
	var card Card
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ? AND user_id = ?", cardID, userID).First(&card).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		res := tx.Where("id = ? AND user_id = ?", cardID, userID).Delete(&Card{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &card, nil
}

// DeleteOwnedUserCard removes a card at the user's request unless an admin
// suspension is in force, and returns the removed card. This prevents a user
// from unpairing and re-pairing a blocked card to bypass the suspension.
func (s *Store) DeleteOwnedUserCard(userID, cardID uint) (*Card, error) {
	var card Card
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ? AND user_id = ?", cardID, userID).First(&card).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if card.AdminSuspended {
			return ErrCardSuspendedByAdmin
		}
		res := tx.Where("id = ? AND user_id = ? AND admin_suspended = ?", cardID, userID, false).Delete(&Card{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &card, nil
}

// SetUserCardActive lets the owner suspend or reactivate their own card, but
// never override an administrator suspension. It returns the affected card.
func (s *Store) SetUserCardActive(userID, cardID uint, active bool) (*Card, error) {
	return s.setCardActive(userID, cardID, active, false)
}

// SetAdminUserCardActive lets an administrator suspend or reactivate a card
// belonging to the specified user. It returns the affected card.
func (s *Store) SetAdminUserCardActive(userID, cardID uint, active bool) (*Card, error) {
	return s.setCardActive(userID, cardID, active, true)
}

// setCardActive returns ErrCardLimitReached if reactivating the card would
// exceed the account's active-card limit, no matter who asks.
func (s *Store) setCardActive(userID, cardID uint, active, byAdmin bool) (*Card, error) {
	var card Card
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ? AND user_id = ?", cardID, userID).First(&card).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if card.AdminSuspended && !byAdmin {
			return ErrCardSuspendedByAdmin
		}
		adminSuspended := byAdmin && !active
		if card.Active == active && card.AdminSuspended == adminSuspended {
			return nil
		}
		if active {
			if err := (&Store{db: tx}).checkCardLimit(userID); err != nil {
				return err
			}
		}
		return tx.Model(&card).Updates(map[string]any{
			"active":          active,
			"admin_suspended": adminSuspended,
		}).Error
	})
	if err != nil {
		return nil, err
	}
	return &card, nil
}

// RelabelUserCard updates a card's label only if it belongs to the given user.
func (s *Store) RelabelUserCard(userID, cardID uint, label string) error {
	res := s.db.Model(&Card{}).
		Where("id = ? AND user_id = ?", cardID, userID).
		Update("label", label)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CountUsers() (int64, error) {
	var n int64
	err := s.db.Model(&User{}).Count(&n).Error
	return n, err
}

// CardReadView is a cardRead log row joined with the resolved user's email.
// It intentionally contains only the safe UID prefix, never the stored hash.
type CardReadView struct {
	ID            uint
	UserID        *uint // nil if the card was unknown
	CardUIDPrefix string
	Email         string // empty if the card was unknown
	Accepted      bool
	Source        string
	CreatedAt     time.Time
}

// EntryView is an entry log row joined with the opener's email.
// CardUIDPrefix is nil for remote and manual opens.
type EntryView struct {
	ID            uint
	UserID        *uint  // nil if the person is not known
	Email         string // empty if the person is not known
	CardUIDPrefix *string
	Source        string
	APIClientID   *uint   // set if an API client opened the door for the user
	APIClient     *string // the client's name, set with APIClientID
	CreatedAt     time.Time
}

// logFilter selects entry and card-read log rows. Zero fields do not filter.
type logFilter struct {
	UserID uint
	From   time.Time // inclusive
	Until  time.Time // exclusive
	Result string    // "accepted" or "denied"; card reads only
}

func (f logFilter) active() bool { return f != logFilter{} }

// validRange reports whether the end, if there is one, is later than the start.
func (f logFilter) validRange() bool {
	return f.From.IsZero() || f.Until.IsZero() || f.Until.After(f.From)
}

// where applies the filters that both log tables share. Timestamps are stored
// as UTC text, so the bounds must be UTC for the comparison to be correct.
func (f logFilter) where(q *gorm.DB, table string) *gorm.DB {
	if f.UserID != 0 {
		q = q.Where(table+".user_id = ?", f.UserID)
	}
	if !f.From.IsZero() {
		q = q.Where(table+".created_at >= ?", f.From.UTC())
	}
	if !f.Until.IsZero() {
		q = q.Where(table+".created_at < ?", f.Until.UTC())
	}
	return q
}

func (s *Store) cardReadLog(filter logFilter) *gorm.DB {
	q := filter.where(s.db.Model(&CardRead{}), "card_reads")
	switch filter.Result {
	case "accepted":
		q = q.Where("card_reads.accepted = ?", true)
	case "denied":
		q = q.Where("card_reads.accepted = ?", false)
	}
	return q
}

func (s *Store) entryLog(filter logFilter) *gorm.DB {
	return filter.where(s.db.Model(&Entry{}), "entries")
}

func scanCardReads(q *gorm.DB) ([]CardReadView, error) {
	var views []CardReadView
	err := q.
		Select("card_reads.id AS id, card_reads.user_id AS user_id, card_reads.card_uid_prefix AS card_uid_prefix, card_reads.accepted AS accepted, card_reads.source AS source, card_reads.created_at AS created_at, users.email AS email").
		Joins("LEFT JOIN users ON users.id = card_reads.user_id").
		Scan(&views).Error
	return views, err
}

func scanEntries(q *gorm.DB) ([]EntryView, error) {
	var views []EntryView
	err := q.
		Select("entries.id AS id, entries.user_id AS user_id, entries.card_uid_prefix AS card_uid_prefix, entries.source AS source, entries.api_client_id AS api_client_id, entries.api_client AS api_client, entries.created_at AS created_at, users.email AS email").
		Joins("LEFT JOIN users ON users.id = entries.user_id").
		Scan(&views).Error
	return views, err
}

// ListCardReads returns matching cardRead log rows newest-first, paginated. It
// also returns the total count for the filter so the caller can paginate.
func (s *Store) ListCardReads(filter logFilter, limit, offset int) ([]CardReadView, int64, error) {
	var total int64
	if err := s.cardReadLog(filter).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	views, err := scanCardReads(s.cardReadLog(filter).
		Order("card_reads.created_at DESC, card_reads.id DESC").
		Limit(limit).Offset(offset))
	return views, total, err
}

// ListEntries returns matching entry log rows newest-first, paginated, with the
// total count for the filter.
func (s *Store) ListEntries(filter logFilter, limit, offset int) ([]EntryView, int64, error) {
	var total int64
	if err := s.entryLog(filter).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	views, err := scanEntries(s.entryLog(filter).
		Order("entries.created_at DESC, entries.id DESC").
		Limit(limit).Offset(offset))
	return views, total, err
}

// CardReadsBefore returns up to limit matching card reads that follow the row
// beforeID in the log's newest-first order. A beforeID of 0 starts from the top.
// Exports use it to walk the whole log in short queries: rows logged meanwhile
// do not shift the batches, and no read lock is held while a client downloads.
func (s *Store) CardReadsBefore(filter logFilter, beforeID uint, limit int) ([]CardReadView, error) {
	q := s.cardReadLog(filter)
	if beforeID != 0 {
		q = q.Where("(card_reads.created_at, card_reads.id) < (SELECT created_at, id FROM card_reads WHERE id = ?)", beforeID)
	}
	return scanCardReads(q.Order("card_reads.created_at DESC, card_reads.id DESC").Limit(limit))
}

// EntriesBefore is CardReadsBefore for the entry log.
func (s *Store) EntriesBefore(filter logFilter, beforeID uint, limit int) ([]EntryView, error) {
	q := s.entryLog(filter)
	if beforeID != 0 {
		q = q.Where("(entries.created_at, entries.id) < (SELECT created_at, id FROM entries WHERE id = ?)", beforeID)
	}
	return scanEntries(q.Order("entries.created_at DESC, entries.id DESC").Limit(limit))
}

// SeedAdmin creates an initial admin user if the users table is empty. It
// returns true if a user was created. The password is hashed with bcrypt.
func (s *Store) SeedAdmin(email, password string) (bool, error) {
	n, err := s.CountUsers()
	if err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	hash, err := HashPassword(password)
	if err != nil {
		return false, err
	}
	admin := &User{Email: email, PasswordHash: hash, Admin: true, Active: true}
	if err := s.CreateUser(admin); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) CreateSession(sess *Session) error {
	return s.db.Create(sess).Error
}

// SessionUser returns the user for a valid, unexpired session whose owner is
// still active. Any failure (missing, expired, inactive) returns ErrNotFound.
func (s *Store) SessionUser(sessionID string) (*User, error) {
	var sess Session
	err := s.db.First(&sess, "id = ?", sessionID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if time.Now().After(sess.ExpiresAt) {
		return nil, ErrNotFound
	}

	u, err := s.UserByID(sess.UserID)
	if err != nil {
		return nil, err
	}
	if !u.Active {
		return nil, ErrNotFound
	}
	return u, nil
}

func (s *Store) DeleteSession(sessionID string) error {
	return s.db.Delete(&Session{}, "id = ?", sessionID).Error
}

// credential identifies what a request was made with: a web session or an API
// token. The zero value is neither.
type credential struct {
	sessionID string
	tokenID   uint
}

// DeleteOtherUserSessions revokes all of the user's sessions and API tokens
// except keep.
func (s *Store) DeleteOtherUserSessions(userID uint, keep credential) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		return deleteOtherUserSessions(tx, userID, keep)
	})
}

func deleteOtherUserSessions(tx *gorm.DB, userID uint, keep credential) error {
	if err := tx.Delete(&Session{}, "user_id = ? AND id <> ?", userID, keep.sessionID).Error; err != nil {
		return err
	}
	return tx.Delete(&APIToken{}, "user_id = ? AND id <> ?", userID, keep.tokenID).Error
}

func (s *Store) CreateCardRead(r *CardRead) error {
	hash, prefix := cardUIDHashAndPrefix(r.CardUID)
	r.CardUID = hash
	r.CardUIDPrefix = prefix
	return s.db.Create(r).Error
}

func (s *Store) CreateEntry(e *Entry) error {
	if e.CardUID == nil {
		e.CardUIDPrefix = nil
		return s.db.Create(e).Error
	}

	hash, prefix := cardUIDHashAndPrefix(*e.CardUID)
	e.CardUID = &hash
	e.CardUIDPrefix = &prefix
	return s.db.Create(e).Error
}

// SaveReportedEvents logs events that the controller handled on its own. Either
// all of them are saved or none. It skips events that are already in the log,
// because MQTT may deliver a message again, and returns the others.
func (s *Store) SaveReportedEvents(events []ReportedEvent) ([]ReportedEvent, error) {
	var saved []ReportedEvent
	err := s.db.Transaction(func(tx *gorm.DB) error {
		txStore := &Store{db: tx}
		for _, event := range events {
			if event.ControllerTime {
				if known, err := txStore.reportedEventSaved(event); err != nil {
					return err
				} else if known {
					continue
				}
			}
			if err := txStore.saveReportedEvent(event); err != nil {
				return err
			}
			saved = append(saved, event)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return saved, nil
}

func (s *Store) saveReportedEvent(event ReportedEvent) error {
	if event.Type == EntryManual {
		return s.CreateEntry(&Entry{Source: event.Type, CreatedAt: event.At})
	}

	// The card may have been unpaired since, so an accepted card can have no
	// owner. The opening still happened and is logged without a person.
	var userID *uint
	if _, user, err := s.CardOwner(event.Card); err == nil {
		userID = &user.ID
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := s.CreateCardRead(&CardRead{
		CardUID:   event.Card,
		UserID:    userID,
		Accepted:  event.Accepted,
		Source:    event.Type,
		CreatedAt: event.At,
	}); err != nil {
		return err
	}
	if !event.Accepted {
		return nil
	}
	return s.CreateEntry(&Entry{
		UserID:    userID,
		CardUID:   &event.Card,
		Source:    event.Type,
		CreatedAt: event.At,
	})
}

func (s *Store) reportedEventSaved(event ReportedEvent) (bool, error) {
	q := s.db.Model(&Entry{})
	if event.Type != EntryManual {
		q = s.db.Model(&CardRead{}).
			Where("card_uid = ? AND accepted = ?", hashCardUID(event.Card), event.Accepted)
	}
	var count int64
	err := q.Where("source = ? AND created_at = ?", event.Type, event.At).Count(&count).Error
	return count > 0, err
}
