package models

import "omega/internal/queue"

// Job is declared by the framework queue (internal/queue) so that the
// framework never imports app/; these aliases keep the models.Job API.
type Job = queue.Job

const (
	JobPending = queue.JobPending
	JobRunning = queue.JobRunning
	JobFailed  = queue.JobFailed
)
