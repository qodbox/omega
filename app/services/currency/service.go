// Package currency records the currency an account reads amounts in.
package currency

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"omega/app/models"
	"omega/internal/currency"
)

// ErrNotOffered refuses a currency that is not in the catalogue: a code nobody
// quotes converts nothing, so storing it would leave the account reading
// figures that never change.
var ErrNotOffered = errors.New("services: this currency is not one of those on offer")

// Choice is the preference as it now stands.
type Choice struct {
	Currency string
	Base     string
	Rate     float64
}

type Service struct {
	db       *gorm.DB
	exchange *currency.Exchange
}

func NewService(db *gorm.DB, exchange *currency.Exchange) *Service {
	return &Service{db: db, exchange: exchange}
}

// Choose stores the normalised code on the account and answers it with the
// day's rate against the base currency.
func (s *Service) Choose(ctx context.Context, user *models.User, code string) (Choice, error) {
	if !s.exchange.Supports(code) {
		return Choice{}, ErrNotOffered
	}

	chosen := s.exchange.Normalise(code)
	if err := s.db.WithContext(ctx).
		Model(&models.User{}).
		Where("id = ?", user.ID).
		Update("currency", chosen).Error; err != nil {
		return Choice{}, err
	}
	user.Currency = chosen

	// A missing rate is not an error: the preference is stored and the rate
	// shows once the provider quotes it.
	rate, _ := s.exchange.Rate(ctx, chosen)
	return Choice{Currency: chosen, Base: s.exchange.Base(), Rate: rate}, nil
}
