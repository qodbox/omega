package routes

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"

	"omega"
	"omega/app/models"
	"omega/app/policies"
	"omega/internal/auth"
	"omega/internal/broadcast"
)

// recheckTimeout bounds one review's queries: a slow database delays the
// review, never pins the connection.
const recheckTimeout = 5 * time.Second

// channelGrant decides what a stream or a socket may hear: the caller's own
// channel when it names none, and any channel the broadcast.listen policy
// allows. The grant is asked again while the connection stays open, against
// the account as it is stored then: a demotion, a deleted account, a sign-out
// everywhere or the expiry of the token the connection opened with ends what
// it may hear.
func channelGrant(app *omega.App, guard *auth.Guard) func(c fiber.Ctx) broadcast.Grant {
	return func(c fiber.Ctx) broadcast.Grant {
		user, ok := guard.User(c).(*models.User)
		claims, signed := auth.ClaimsOf(c)
		if !ok || user == nil || user.ID == 0 || !signed {
			return broadcast.Grant{}
		}

		id := user.ID
		version := claims.Version
		var expires time.Time
		if claims.ExpiresAt != nil {
			expires = claims.ExpiresAt.Time
		}

		current := func() *models.User {
			ctx, cancel := context.WithTimeout(context.Background(), recheckTimeout)
			defer cancel()
			var fresh models.User
			if err := app.DB.WithContext(ctx).Where("id = ?", id).Take(&fresh).Error; err != nil {
				return nil
			}
			return &fresh
		}

		return broadcast.Grant{
			Channels: []string{policies.UserChannel(id)},
			Owner:    policies.UserChannel(id),
			Allow: func(channel string) bool {
				fresh := current()
				return fresh != nil && app.Policy.Allows(context.Background(), fresh, policies.AbilityListen, channel)
			},
			Alive: func() bool {
				if !expires.IsZero() && !time.Now().Before(expires) {
					return false
				}
				fresh := current()
				return fresh != nil && fresh.TokenVersion == version
			},
		}
	}
}
