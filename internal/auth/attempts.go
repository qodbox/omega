package auth

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
)

var ErrTooManyAttempts = errors.New("auth: too many failed attempts for this account")

// LoginAttempt is one failed sign-in, kept for the throttle window. The
// framework owns the row; app/models re-exports it as models.LoginAttempt.
type LoginAttempt struct {
	ID         uint      `gorm:"primarykey" json:"id"`
	Identifier string    `gorm:"size:255;not null;index:idx_login_attempts_identifier" json:"identifier"`
	Address    string    `gorm:"size:64;not null" json:"address"`
	CreatedAt  time.Time `gorm:"not null;index" json:"created_at"`
}

func (LoginAttempt) TableName() string { return "login_attempts" }

type Attempts struct {
	db     *gorm.DB
	max    int
	window time.Duration
}

// A project upgraded from an earlier version does not have the table yet.
// Better to disable ourselves out loud than to fail every sign-in.
func NewAttempts(db *gorm.DB, max int, window time.Duration) *Attempts {
	if window <= 0 {
		window = 15 * time.Minute
	}
	if db != nil && max > 0 && !db.Migrator().HasTable(&LoginAttempt{}) {
		db.Logger.Warn(context.Background(),
			"auth: table login_attempts absente, limite par compte desactivee — lancez omega migrate")
		return &Attempts{db: nil, max: max, window: window}
	}
	return &Attempts{db: db, max: max, window: window}
}

func (a *Attempts) enabled() bool { return a != nil && a.db != nil && a.max > 0 }

// Allow counts the failures recorded against an identifier from every
// address. Use it where whoever fails already proved something; a password
// check goes through AllowSpread, so strangers cannot lock the owner out.
func (a *Attempts) Allow(ctx context.Context, identifier string) error {
	return a.AllowFrom(ctx, identifier, "")
}

// AllowFrom counts the failures recorded against an identifier from one
// address only. Keyed on the account alone, a handful of wrong passwords sent
// from anywhere would lock the real owner out: keyed on account and address,
// the one who fails is the one who waits. An empty address counts every
// address.
func (a *Attempts) AllowFrom(ctx context.Context, identifier, address string) error {
	if !a.enabled() {
		return nil
	}

	query := a.db.WithContext(ctx).Model(&LoginAttempt{}).
		Where("identifier = ? AND created_at > ?", normalise(identifier), time.Now().Add(-a.window))
	if address != "" {
		query = query.Where("address = ?", address)
	}

	var failures int64
	if err := query.Count(&failures).Error; err != nil {
		return err
	}
	if failures >= int64(a.max) {
		return ErrTooManyAttempts
	}
	return nil
}

// Past the spread ceiling an account is slowed, not locked: each failure from
// any address doubles the wait before the next attempt, from BackoffBase up to
// BackoffCap. A hard lock would hand anyone who can send wrong passwords from
// enough addresses a way to keep the owner out for good.
const (
	BackoffBase = time.Second
	BackoffCap  = 2 * time.Minute
)

// AllowSpread is AllowFrom with a ceiling over every address as well: one
// address gets max failures, all of them together max*spread before the
// account is slowed down. Past that ceiling an attempt waits a delay that
// doubles with every further failure, capped at BackoffCap: a guesser spread
// over many addresses gets one try per delay, and the owner waits at most
// BackoffCap instead of the whole window.
func (a *Attempts) AllowSpread(ctx context.Context, identifier, address string, spread int) error {
	if err := a.AllowFrom(ctx, identifier, address); err != nil || !a.enabled() {
		return err
	}
	if spread < 1 {
		spread = 1
	}

	since := time.Now().Add(-a.window)
	var failures int64
	if err := a.db.WithContext(ctx).Model(&LoginAttempt{}).
		Where("identifier = ? AND created_at > ?", normalise(identifier), since).
		Count(&failures).Error; err != nil {
		return err
	}
	ceiling := int64(a.max * spread)
	if failures < ceiling {
		return nil
	}

	var latest LoginAttempt
	if err := a.db.WithContext(ctx).
		Where("identifier = ? AND created_at > ?", normalise(identifier), since).
		Order("created_at DESC").Take(&latest).Error; err != nil {
		return err
	}
	if time.Since(latest.CreatedAt) < Backoff(failures-ceiling) {
		return ErrTooManyAttempts
	}
	return nil
}

// Backoff is the wait imposed after excess failures past the spread ceiling:
// BackoffBase doubled for each, never more than BackoffCap.
func Backoff(excess int64) time.Duration {
	if excess < 0 {
		excess = 0
	}
	delay := BackoffBase
	for i := int64(0); i < excess; i++ {
		delay *= 2
		if delay >= BackoffCap {
			return BackoffCap
		}
	}
	return delay
}

func (a *Attempts) Record(ctx context.Context, identifier, address string) error {
	if !a.enabled() {
		return nil
	}
	return a.db.WithContext(ctx).Create(&LoginAttempt{
		Identifier: normalise(identifier),
		Address:    address,
	}).Error
}

func (a *Attempts) Clear(ctx context.Context, identifier string) error {
	if !a.enabled() {
		return nil
	}
	return a.db.WithContext(ctx).
		Where("identifier = ?", normalise(identifier)).
		Delete(&LoginAttempt{}).Error
}

func (a *Attempts) Purge(ctx context.Context, before time.Time) (int64, error) {
	if !a.enabled() {
		return 0, nil
	}
	result := a.db.WithContext(ctx).Where("created_at < ?", before).Delete(&LoginAttempt{})
	return result.RowsAffected, result.Error
}

func normalise(identifier string) string {
	return strings.ToLower(strings.TrimSpace(identifier))
}
