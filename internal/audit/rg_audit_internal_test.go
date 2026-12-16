package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"gorm.io/gorm"

	"omega/internal/database"
	"omega/internal/database/dbtest"
)

type member struct {
	ID        uint `gorm:"primaryKey"`
	Name      string
	Email     string
	Password  string
	APIKey    string
	DeletedAt gorm.DeletedAt
}

func (member) TableName() string { return "members" }

// rgAuditDBs yields, per engine, a database with the members table and the
// callbacks watching it: SQLite always, PostgreSQL when OMEGA_TEST_POSTGRES_DSN
// is set and MySQL when OMEGA_TEST_MYSQL_DSN is, each in a schema or database
// of its own dropped at the end. migrate creates audit_logs too.
func rgAuditDBs(t *testing.T, migrate bool) map[string]*gorm.DB {
	t.Helper()
	engines := map[string]*gorm.DB{}

	path := filepath.Join(t.TempDir(), "audit.db")
	lite, err := database.Open(database.Connection{Driver: "sqlite", DSN: path}, zerolog.New(io.Discard), "silent", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := lite.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	engines["sqlite"] = lite

	name := fmt.Sprintf("audit_%d", time.Now().UnixNano())
	if dsn := os.Getenv(database.PostgresTestEnv); dsn != "" {
		db, drop, err := dbtest.OpenPostgresSchema(dsn, name)
		if err != nil {
			t.Fatalf("postgres: %v", err)
		}
		t.Cleanup(drop)
		engines["postgres"] = db
	}
	if dsn := os.Getenv(database.MySQLTestEnv); dsn != "" {
		db, drop, err := dbtest.OpenMySQLDatabase(dsn, name)
		if err != nil {
			t.Fatalf("mysql: %v", err)
		}
		t.Cleanup(drop)
		engines["mysql"] = db
	}

	for engine, db := range engines {
		if err := db.AutoMigrate(&member{}); err != nil {
			t.Fatalf("%s: %v", engine, err)
		}
		if migrate {
			if err := db.AutoMigrate(&Log{}); err != nil {
				t.Fatalf("%s: %v", engine, err)
			}
		}
		if err := Watch(db, "members"); err != nil {
			t.Fatalf("%s: %v", engine, err)
		}
	}
	return engines
}

// rgOnEveryEngine runs check on each engine rgAuditDBs yields.
func rgOnEveryEngine(t *testing.T, migrate bool, check func(t *testing.T, db *gorm.DB)) {
	t.Helper()
	for engine, db := range rgAuditDBs(t, migrate) {
		t.Run(engine, func(t *testing.T) { check(t, db) })
	}
}

func rgEntries(t *testing.T, db *gorm.DB) []Log {
	t.Helper()
	var rows []Log
	if err := db.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func rgChanges(t *testing.T, row Log) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	if row.Changes == nil {
		return out
	}
	if err := json.Unmarshal([]byte(*row.Changes), &out); err != nil {
		t.Fatalf("changes %q: %v", *row.Changes, err)
	}
	return out
}

// rgMemberLifecycle creates, updates, soft-deletes, restores and finally
// hard-deletes one member as the actor carried by ctx.
func rgMemberLifecycle(t *testing.T, db *gorm.DB, ctx context.Context) {
	t.Helper()
	// Fixture values, not credentials: the test checks they never reach the trail.
	row := member{Name: "Ada", Email: "ada@example.test", Password: "hash-must-not-leak", APIKey: "key-must-not-leak"} // #nosec G101
	if err := db.WithContext(ctx).Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.WithContext(ctx).Model(&row).Updates(map[string]any{"name": "Ada L.", "password": "new-hash-must-not-leak"}).Error; err != nil { // #nosec G101
		t.Fatal(err)
	}
	if err := db.WithContext(ctx).Delete(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.WithContext(ctx).Unscoped().Model(&member{}).Where("id = ?", row.ID).Update("deleted_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.WithContext(ctx).Unscoped().Delete(&member{}, row.ID).Error; err != nil {
		t.Fatal(err)
	}
}

// rgAssertLifecycleEntries checks each entry's action, actor, subject and that
// no secret value reached it.
func rgAssertLifecycleEntries(t *testing.T, entries []Log, want []string) {
	t.Helper()
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v, want %v", entries, want)
	}
	for i, entry := range entries {
		if entry.Action != want[i] {
			t.Errorf("entry %d action = %q, want %q", i, entry.Action, want[i])
		}
		if entry.UserID == nil || *entry.UserID != "42" || entry.IP != "203.0.113.9" {
			t.Errorf("entry %d actor = %v %q, want 42 from 203.0.113.9", i, entry.UserID, entry.IP)
		}
		if entry.SubjectType != "members" || entry.SubjectID != "1" {
			t.Errorf("entry %d subject = %s/%s", i, entry.SubjectType, entry.SubjectID)
		}
		if entry.Changes != nil && (strings.Contains(*entry.Changes, "must-not-leak")) {
			t.Errorf("entry %d stores a secret: %s", i, *entry.Changes)
		}
	}
}

// rgAssertLifecycleDiffs checks the recorded diffs of the create, the update
// and the hard delete.
func rgAssertLifecycleDiffs(t *testing.T, entries []Log) {
	t.Helper()
	created := rgChanges(t, entries[0])
	if created["email"]["to"] != "ada@example.test" {
		t.Errorf("created changes = %v", created)
	}
	if created["password"]["redacted"] != true || created["api_key"]["redacted"] != true {
		t.Errorf("secret columns not redacted on create: %v", created)
	}
	updated := rgChanges(t, entries[1])
	if updated["name"]["from"] != "Ada" || updated["name"]["to"] != "Ada L." {
		t.Errorf("updated changes = %v", updated)
	}
	if updated["password"]["redacted"] != true {
		t.Errorf("password change not marked: %v", updated)
	}
	if _, ok := updated["email"]; ok {
		t.Errorf("an unchanged column is in the diff: %v", updated)
	}
	if entries[4].Changes != nil {
		t.Errorf("a hard delete has no after-state: %s", *entries[4].Changes)
	}
}

func TestRgAuditRecordsEveryWriteWithTheActor(t *testing.T) {
	rgOnEveryEngine(t, true, func(t *testing.T, db *gorm.DB) {
		ctx := WithActor(context.Background(), Actor{ID: "42", IP: "203.0.113.9"})
		rgMemberLifecycle(t, db, ctx)

		entries := rgEntries(t, db)
		want := []string{"members.created", "members.updated", "members.deleted", "members.restored", "members.deleted"}
		rgAssertLifecycleEntries(t, entries, want)
		rgAssertLifecycleDiffs(t, entries)
	})
}

func TestRgAuditMapWritesWithoutModelAreRecorded(t *testing.T) {
	rgOnEveryEngine(t, true, func(t *testing.T, db *gorm.DB) {

		payload := map[string]any{"name": "Grace", "email": "grace@example.test", "password": "x"}
		if err := db.Table("members").Create(payload).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Table("members").Where("email = ?", "grace@example.test").
			Updates(map[string]any{"name": "Grace H."}).Error; err != nil {
			t.Fatal(err)
		}

		entries := rgEntries(t, db)
		if len(entries) != 2 || entries[0].Action != "members.created" || entries[1].Action != "members.updated" {
			t.Fatalf("entries = %+v", entries)
		}
		if entries[0].SubjectID != "1" || entries[1].SubjectID != "1" {
			t.Errorf("subjects = %q, %q", entries[0].SubjectID, entries[1].SubjectID)
		}
		if entries[0].UserID != nil {
			t.Errorf("a write without an actor is attributed to %q", *entries[0].UserID)
		}
	})
}

func TestRgAuditSkipsUnwatchedTablesSkippedContextsAndNoOps(t *testing.T) {
	rgOnEveryEngine(t, true, func(t *testing.T, db *gorm.DB) {

		row := member{Name: "Quiet"}
		if err := db.WithContext(Skip(context.Background())).Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		// Nothing matches: no row changed, nothing to record.
		if err := db.Model(&member{}).Where("id = ?", 999).Update("name", "x").Error; err != nil {
			t.Fatal(err)
		}
		// Same value: a write that changes nothing is not an event.
		if err := db.Model(&row).Update("name", "Quiet").Error; err != nil {
			t.Fatal(err)
		}
		if entries := rgEntries(t, db); len(entries) != 0 {
			t.Fatalf("entries = %+v, want none", entries)
		}

		// Watch twice registers nothing more.
		if err := Watch(db, "members"); err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&row).Update("name", "Loud").Error; err != nil {
			t.Fatal(err)
		}
		if entries := rgEntries(t, db); len(entries) != 1 {
			t.Fatalf("entries = %d, want 1", len(entries))
		}
	})
}

func TestRgAuditWithoutTheTableWritesStillWork(t *testing.T) {
	rgOnEveryEngine(t, false, func(t *testing.T, db *gorm.DB) {
		if err := db.Create(&member{Name: "Before migrations"}).Error; err != nil {
			t.Fatalf("a write before audit_logs exists failed: %v", err)
		}
	})
}

func TestRgAuditFailureUndoesTheChange(t *testing.T) {
	rgOnEveryEngine(t, true, func(t *testing.T, db *gorm.DB) {
		row := member{Name: "Kept"}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}

		// The trail can no longer be written: the change must not stay.
		rgRefuseAuditInserts(t, db)
		if err := db.Model(&row).Update("name", "Lost").Error; err == nil {
			t.Fatal("the update succeeded without its audit entry")
		}
		var current member
		if err := db.First(&current, row.ID).Error; err != nil {
			t.Fatal(err)
		}
		if current.Name != "Kept" {
			t.Errorf("name = %q, the change outlived its failed audit entry", current.Name)
		}

		// Inside the caller's transaction, the caller's transaction is used.
		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Model(&row).Update("name", "Lost again").Error
		})
		if err == nil {
			t.Fatal("the transaction committed without its audit entry")
		}
	})
}

func TestRgAuditRecordAndPrune(t *testing.T) {
	rgOnEveryEngine(t, true, func(t *testing.T, db *gorm.DB) {
		ctx := WithActor(context.Background(), Actor{ID: "7", IP: "198.51.100.1"})

		if err := Record(ctx, db, Entry{Action: LoginFailed, SubjectType: "users", SubjectID: "7",
			Changes: map[string]any{"refresh_token": "raw", "provider": "github"}}); err != nil {
			t.Fatal(err)
		}
		if err := Record(ctx, db, Entry{Action: LoginSucceeded, Actor: "8", IP: "192.0.2.1"}); err != nil {
			t.Fatal(err)
		}
		entries := rgEntries(t, db)
		if len(entries) != 2 {
			t.Fatalf("entries = %+v", entries)
		}
		if *entries[0].UserID != "7" || entries[0].IP != "198.51.100.1" {
			t.Errorf("context actor not used: %+v", entries[0])
		}
		if strings.Contains(*entries[0].Changes, "raw") || !strings.Contains(*entries[0].Changes, "github") {
			t.Errorf("changes = %s", *entries[0].Changes)
		}
		if *entries[1].UserID != "8" || entries[1].IP != "192.0.2.1" {
			t.Errorf("explicit actor not used: %+v", entries[1])
		}

		if err := db.Model(&Log{}).Where("id = ?", entries[0].ID).
			Update("created_at", time.Now().AddDate(-2, 0, 0)).Error; err != nil {
			t.Fatal(err)
		}
		removed, err := Prune(context.Background(), db, time.Now().AddDate(-1, 0, 0))
		if err != nil || removed != 1 {
			t.Fatalf("prune = %d, %v", removed, err)
		}
		if left := rgEntries(t, db); len(left) != 1 || left[0].Action != LoginSucceeded {
			t.Errorf("left = %+v", left)
		}
	})
}

func TestRgAuditActorFromAndSecret(t *testing.T) {
	if _, ok := ActorFrom(context.Background()); ok {
		t.Error("an empty context has an actor")
	}
	if _, ok := ActorFrom(WithActor(context.Background(), Actor{})); ok {
		t.Error("an actor without an id counts")
	}
	for _, column := range []string{"password", "remember_token", "client_secret", "password_hash", "api_key", "token_version"} {
		if !Secret(column) {
			t.Errorf("%s is not secret", column)
		}
	}
	for _, column := range []string{"name", "email", "role", "deleted_at"} {
		if Secret(column) {
			t.Errorf("%s is secret", column)
		}
	}
}

// rgRefuseAuditInserts installs a trigger that makes every insert into
// audit_logs fail, in the dialect of the engine.
func rgRefuseAuditInserts(t *testing.T, db *gorm.DB) {
	t.Helper()
	var statements []string
	switch db.Name() {
	case "sqlite":
		statements = []string{"CREATE TRIGGER audit_refuse BEFORE INSERT ON audit_logs BEGIN SELECT RAISE(ABORT, 'refused'); END"}
	case "postgres":
		statements = []string{
			"CREATE FUNCTION audit_refuse() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'refused'; END; $$ LANGUAGE plpgsql",
			"CREATE TRIGGER audit_refuse BEFORE INSERT ON audit_logs FOR EACH ROW EXECUTE FUNCTION audit_refuse()",
		}
	case "mysql":
		statements = []string{"CREATE TRIGGER audit_refuse BEFORE INSERT ON audit_logs FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'refused'"}
	default:
		t.Fatalf("no trigger for %s", db.Name())
	}
	// On the raw connection: MySQL refuses CREATE TRIGGER as a prepared
	// statement, which the dbtest connections use.
	raw, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range statements {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatalf("%s: %v", db.Name(), err)
		}
	}
}

// The client address from WithClientIP fills an entry that names none and
// has no actor; an explicit IP and a signed-in actor's address come first.
func TestRgAuditClientIPFallback(t *testing.T) {
	rgOnEveryEngine(t, true, func(t *testing.T, db *gorm.DB) {
		ctx := WithClientIP(context.Background(), "203.0.113.77")
		if err := Record(ctx, db, Entry{Action: Logout, Actor: "5"}); err != nil {
			t.Fatal(err)
		}
		if err := Record(ctx, db, Entry{Action: Logout, Actor: "5", IP: "192.0.2.5"}); err != nil {
			t.Fatal(err)
		}
		signed := WithActor(ctx, Actor{ID: "6", IP: "198.51.100.6"})
		if err := Record(signed, db, Entry{Action: LogoutAll}); err != nil {
			t.Fatal(err)
		}
		entries := rgEntries(t, db)
		want := []string{"203.0.113.77", "192.0.2.5", "198.51.100.6"}
		if len(entries) != len(want) {
			t.Fatalf("entries = %+v", entries)
		}
		for i, ip := range want {
			if entries[i].IP != ip {
				t.Errorf("entry %d ip = %q, want %q", i, entries[i].IP, ip)
			}
		}
	})
}
