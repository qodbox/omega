package kernel

import (
	"errors"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/rs/zerolog"
)

// RequestIDKey is the Locals key an id set by hand is read from. The request id
// middleware keeps its own value, reached through requestid.FromContext.
const RequestIDKey = "requestid"

func RequestLogger(log zerolog.Logger, pretty bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		start := time.Now()
		err := c.Next()

		elapsed := time.Since(start)

		status := c.Response().StatusCode()
		if err != nil {
			status = fiber.StatusInternalServerError
			var fiberErr *fiber.Error
			if errors.As(err, &fiberErr) {
				status = fiberErr.Code
			}
		}

		event := log.Info()
		switch {
		case status >= fiber.StatusInternalServerError:
			event = log.Error()
		case status >= fiber.StatusBadRequest:
			event = log.Warn()
		}

		if pretty {
			event.Msg(requestLine(c.Method(), loggedURL(c), status, elapsed))
			return err
		}

		event.
			Str("method", c.Method()).
			// The query is logged with its credentials redacted (RedactURL).
			Str("path", loggedURL(c)).
			Int("status", status).
			Dur("duration", elapsed).
			Str("ip", c.IP()).
			Str("request_id", requestID(c)).
			Str("user_id", actorOf(c)).
			Msg("request")

		return err
	}
}

func RequestID() fiber.Handler {
	return requestid.New()
}

func requestID(c fiber.Ctx) string {
	if id := requestid.FromContext(c); id != "" {
		return id
	}
	if id, ok := c.Locals(RequestIDKey).(string); ok {
		return id
	}
	return ""
}
