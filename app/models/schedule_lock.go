package models

import "omega/internal/scheduler"

// ScheduleLock is declared by the framework scheduler (internal/scheduler) so
// that the framework never imports app/; this alias keeps the models API.
type ScheduleLock = scheduler.ScheduleLock
