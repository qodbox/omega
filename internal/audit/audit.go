// Package audit keeps the audit trail: who changed which row, who signed in
// and who failed to. Rows go to the audit_logs table, which the framework
// writes alone and API discovery never publishes (internal/api, internalTable).
//
// The actor comes from the context. The authentication guard puts the
// signed-in account there (WithActor) for every authenticated request, so a
// service that passes its ctx down to GORM gets its writes attributed without
// doing anything. Writes on watched tables (Watch) are recorded by GORM
// callbacks, whatever issued them: a service, the generated REST and GraphQL
// handlers, a job or the CLI.
package audit

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Table is where the trail is kept.
const Table = "audit_logs"

// Actions recorded by the framework. Row changes are named after their table
// ("users.created", "users.updated", "users.deleted", "users.restored").
const (
	Created  = "created"
	Updated  = "updated"
	Deleted  = "deleted"
	Restored = "restored"

	LoginSucceeded = "auth.login"
	LoginFailed    = "auth.login_failed"
	LoginThrottled = "auth.login_throttled"
	UserAnonymized = "users.anonymized"

	// Session events. None of them stores a token, a token id or a login
	// family: the account, the action and the client address only.
	Logout          = "auth.logout"           // one login signed out (its refresh token family revoked)
	LogoutAll       = "auth.logout_all"       // every session revoked and the token version bumped
	RefreshReused   = "auth.refresh_reused"   // a rotated refresh token replayed: its family revoked
	PasswordChanged = "auth.password_changed" // by the account holder; every other session revoked
	SessionsRevoked = "auth.sessions_revoked" // by the framework (an unverified account reclaimed through a provider)
)

// Log is one row of the trail. UserID is the actor (who did it), empty for an
// anonymous or system action; SubjectType and SubjectID name what it was done
// to. Changes is a JSON object of the columns that changed, secret columns
// reduced to {"redacted": true}.
type Log struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	UserID      *string   `gorm:"size:64;index" json:"user_id,omitempty"`
	Action      string    `gorm:"size:64;not null;index" json:"action"`
	SubjectType string    `gorm:"size:64;index:idx_audit_logs_subject" json:"subject_type,omitempty"`
	SubjectID   string    `gorm:"size:64;index:idx_audit_logs_subject" json:"subject_id,omitempty"`
	Changes     *string   `gorm:"type:text" json:"changes,omitempty"`
	IP          string    `gorm:"size:45" json:"ip,omitempty"`
	CreatedAt   time.Time `gorm:"not null;index" json:"created_at"`
}

func (Log) TableName() string { return Table }

// Actor is who acts in a context: the account id and the client address.
type Actor struct {
	ID string
	IP string
}

// ActorKey is the context key the actor is stored under. It is also the key
// of the request's Fiber Locals: fasthttp answers ctx.Value from its user
// values, so handlers that only see the request context (the GraphQL
// resolvers behind the net/http adaptor) find the actor too.
var ActorKey any = actorKey{}

type actorKey struct{}

type skipKey struct{}

type clientIPKey struct{}

// WithActor returns a context carrying the actor.
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, ActorKey, actor)
}

// ActorFrom returns the actor the context carries, if any.
func ActorFrom(ctx context.Context) (Actor, bool) {
	if ctx == nil {
		return Actor{}, false
	}
	actor, ok := ctx.Value(ActorKey).(Actor)
	return actor, ok && actor.ID != ""
}

// WithClientIP returns a context carrying the client address of a request
// that has no signed-in actor yet (an OAuth callback): Record uses it when
// the entry names no IP and the context no actor.
func WithClientIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, clientIPKey{}, ip)
}

func clientIPFrom(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPKey{}).(string)
	return ip
}

// Skip returns a context whose writes the callbacks do not record: for a
// caller that records a more precise entry itself (anonymisation).
func Skip(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipKey{}, true)
}

func skipped(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	skip, _ := ctx.Value(skipKey{}).(bool)
	return skip
}

// Entry is what Record writes. Actor overrides the context's actor when set
// (a failed login has none; a successful one is its own actor).
type Entry struct {
	Action      string
	Actor       string
	SubjectType string
	SubjectID   string
	IP          string
	Changes     map[string]any
}

// Record writes one entry with the actor taken from ctx. Secret columns in
// Changes are redacted before anything is stored.
func Record(ctx context.Context, db *gorm.DB, entry Entry) error {
	if ctx == nil {
		ctx = context.Background()
	}
	row := Log{
		Action:      entry.Action,
		SubjectType: entry.SubjectType,
		SubjectID:   entry.SubjectID,
		IP:          entry.IP,
		CreatedAt:   time.Now(),
	}

	actor, known := ActorFrom(ctx)
	switch {
	case entry.Actor != "":
		row.UserID = &entry.Actor
	case known:
		id := actor.ID
		row.UserID = &id
	}
	if row.IP == "" && known {
		row.IP = actor.IP
	}
	if row.IP == "" {
		row.IP = clientIPFrom(ctx)
	}

	if len(entry.Changes) > 0 {
		encoded, err := json.Marshal(redact(entry.Changes))
		if err != nil {
			return err
		}
		text := string(encoded)
		row.Changes = &text
	}

	return db.Session(&gorm.Session{NewDB: true, SkipHooks: true, Context: Skip(ctx)}).
		Create(&row).Error
}

// Prune removes the entries older than before and answers how many went.
func Prune(ctx context.Context, db *gorm.DB, before time.Time) (int64, error) {
	result := db.WithContext(Skip(ctx)).Where("created_at < ?", before).Delete(&Log{})
	return result.RowsAffected, result.Error
}

// Secret reports a column whose value never enters the trail: passwords,
// secrets, tokens, hashes and keys, by name.
func Secret(column string) bool {
	name := strings.ToLower(column)
	return strings.Contains(name, "password") ||
		strings.Contains(name, "secret") ||
		strings.Contains(name, "token") ||
		strings.HasSuffix(name, "_hash") ||
		strings.HasSuffix(name, "_key") ||
		name == "hash" || name == "key"
}

var redacted = map[string]any{"redacted": true}

func redact(changes map[string]any) map[string]any {
	out := make(map[string]any, len(changes))
	for column, value := range changes {
		if Secret(column) {
			out[column] = redacted
			continue
		}
		out[column] = value
	}
	return out
}
