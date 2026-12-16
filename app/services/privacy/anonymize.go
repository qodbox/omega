// Package privacy holds the retention rules for personal data.
package privacy

import (
	"context"
	"strconv"
	"time"

	"gorm.io/gorm"

	"omega/app/models"
	"omega/internal/audit"
)

// AnonymousName replaces the name of an anonymised account.
const AnonymousName = "Deleted user"

// anonymousDomain marks an anonymised address. .invalid is reserved (RFC
// 2606): nothing is ever delivered there.
const anonymousDomain = "@anonymized.invalid"

// AnonymousEmail is the address an anonymised account keeps: unique per id,
// and identifying no one.
func AnonymousEmail(id uint) string {
	return "anonymized-" + strconv.FormatUint(uint64(id), 10) + anonymousDomain
}

// Anonymizer overwrites the personal data of accounts deleted long ago. A
// soft delete keeps the row so that what referenced it still holds; after the
// grace period nothing about the person is kept but the id.
type Anonymizer struct {
	db *gorm.DB
}

func NewAnonymizer(db *gorm.DB) *Anonymizer { return &Anonymizer{db: db} }

// Run anonymises up to limit accounts soft-deleted before the cutoff and
// answers how many it changed. Running it again changes nothing.
//
// For each account, in one transaction: the name and the address are
// replaced, the password hash emptied (no password ever matches it) and the
// token version bumped; its refresh tokens are deleted; its audit entries
// lose their client addresses and the values recorded for its row; one
// users.anonymized entry is written.
func (s *Anonymizer) Run(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit <= 0 {
		limit = 500
	}

	var ids []uint
	if err := s.db.WithContext(ctx).Unscoped().Model(&models.User{}).
		Where("deleted_at IS NOT NULL AND deleted_at < ?", before).
		Where("email NOT LIKE ?", "anonymized-%"+anonymousDomain).
		Order("id").Limit(limit).
		Pluck("id", &ids).Error; err != nil {
		return 0, err
	}

	done := 0
	for _, id := range ids {
		if err := s.anonymize(ctx, id); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}

func (s *Anonymizer) anonymize(ctx context.Context, id uint) error {
	key := strconv.FormatUint(uint64(id), 10)
	// The overwrite itself is not recorded by the callbacks: their entry
	// would keep the very values being erased, as "from".
	quiet := audit.Skip(ctx)

	return s.db.WithContext(quiet).Transaction(func(tx *gorm.DB) error {
		if err := tx.Unscoped().Model(&models.User{}).Where("id = ?", id).Updates(map[string]any{
			"name":              AnonymousName,
			"email":             AnonymousEmail(id),
			"password":          "",
			"email_verified_at": nil,
			"token_version":     gorm.Expr("token_version + 1"),
		}).Error; err != nil {
			return err
		}

		if err := tx.Where("subject = ?", key).Delete(&models.RefreshToken{}).Error; err != nil {
			return err
		}

		if err := tx.Model(&audit.Log{}).
			Where("subject_type = ? AND subject_id = ?", models.User{}.TableName(), key).
			Update("changes", nil).Error; err != nil {
			return err
		}
		if err := tx.Model(&audit.Log{}).
			Where("user_id = ? OR (subject_type = ? AND subject_id = ?)", key, models.User{}.TableName(), key).
			Update("ip", "").Error; err != nil {
			return err
		}

		return audit.Record(ctx, tx, audit.Entry{
			Action: audit.UserAnonymized, SubjectType: models.User{}.TableName(), SubjectID: key,
		})
	})
}
