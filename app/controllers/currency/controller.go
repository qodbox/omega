package currency

import (
	"errors"

	"github.com/gofiber/fiber/v3"

	"omega/app/models"
	presenter "omega/app/presenters/currency"
	request "omega/app/requests/currency"
	service "omega/app/services/currency"
	jwt "omega/internal/auth"
	"omega/internal/currency"
	"omega/internal/validation"
)

type Controller struct {
	choices  *service.Service
	exchange *currency.Exchange
	guard    *jwt.Guard
}

func NewController(choices *service.Service, exchange *currency.Exchange, guard *jwt.Guard) *Controller {
	return &Controller{choices: choices, exchange: exchange, guard: guard}
}

// Catalogue answers with what may be chosen and the day's rates. It is public:
// a price list is shown before anyone signs in, and the rates are a central
// bank's, not ours to keep.
func (currencyc *Controller) Catalogue(c fiber.Ctx) error {
	return c.JSON(fiber.Map{"data": presenter.NewCatalogue(c.Context(), currencyc.exchange)})
}

// Choose records the currency the caller reads amounts in.
func (currencyc *Controller) Choose(c fiber.Ctx) error {
	body, err := validation.Bind[request.Choose](c)
	if err != nil {
		return err
	}

	user, err := currencyc.caller(c)
	if err != nil {
		return err
	}

	choice, err := currencyc.choices.Choose(c.Context(), user, body.Currency)
	if errors.Is(err, service.ErrNotOffered) {
		return validation.Failed("currency", "This currency is not one of those on offer.")
	}
	if err != nil {
		return err
	}

	return c.JSON(fiber.Map{"data": presenter.Choice{
		Currency: choice.Currency,
		Base:     choice.Base,
		Rate:     choice.Rate,
	}})
}

func (currencyc *Controller) caller(c fiber.Ctx) (*models.User, error) {
	user, ok := currencyc.guard.User(c).(*models.User)
	if !ok {
		return nil, fiber.NewError(fiber.StatusUnauthorized, "Authentication required.")
	}
	return user, nil
}
