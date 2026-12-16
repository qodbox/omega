package models

import "omega/internal/auth"

// LoginAttempt is declared by the framework (internal/auth), which writes the
// rows; the alias keeps models.LoginAttempt for the application.
type LoginAttempt = auth.LoginAttempt
