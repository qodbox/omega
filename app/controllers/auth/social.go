package auth

import (
	"github.com/gofiber/fiber/v3"

	service "omega/app/services/auth"
	"omega/internal/audit"
	oauth "omega/internal/auth"
)

type SocialController struct {
	auth      *service.Service
	guard     *oauth.Guard
	providers []string
}

func NewSocialController(service *service.Service, providers []string) *SocialController {
	return &SocialController{auth: service, providers: providers}
}

// WithGuard lets the callback answer in cookies, like a local sign-in.
func (s *SocialController) WithGuard(guard *oauth.Guard) *SocialController {
	s.guard = guard
	return s
}

func (s *SocialController) Providers(c fiber.Ctx) error {
	names := s.providers
	if names == nil {
		names = []string{}
	}
	return c.JSON(fiber.Map{"data": names})
}

func (s *SocialController) Redirect(c fiber.Ctx) error {
	if !s.knows(c.Params("provider")) {
		return fiber.NewError(fiber.StatusNotFound, "This provider is not enabled.")
	}
	if s.guard == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Social sign-in is not configured.")
	}
	target, err := s.guard.BeginOAuth(c, c.Params("provider"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "This provider cannot start a sign-in.")
	}
	return c.Redirect().Status(fiber.StatusTemporaryRedirect).To(target)
}

func (s *SocialController) Callback(c fiber.Ctx) error {
	if !s.knows(c.Params("provider")) {
		return fiber.NewError(fiber.StatusNotFound, "This provider is not enabled.")
	}

	if s.guard == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Social sign-in is not configured.")
	}
	external, err := s.guard.CompleteOAuth(c, c.Params("provider"))
	if err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "The provider refused the sign-in.")
	}

	session, err := s.auth.SignInWithProvider(audit.WithClientIP(c.Context(), c.IP()), external)
	if err != nil {
		return translate(err)
	}
	// The callback is a top-level navigation: it cannot echo the CSRF cookie,
	// and the signed state already ties it to the browser that started.
	if s.guard.BrowserMode(c) {
		if err := s.guard.SetSession(c, session.Tokens); err != nil {
			return err
		}
		return c.JSON(cookieBody(s.guard, session))
	}
	return c.JSON(sessionResponse(session))
}

func (s *SocialController) knows(name string) bool {
	for _, provider := range s.providers {
		if provider == name {
			return true
		}
	}
	return false
}
