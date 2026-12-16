package privacy

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"gorm.io/gorm"

	"omega/app/models"
	_ "omega/database/migrations"
	"omega/internal/audit"
	"omega/internal/database"
	"omega/internal/database/dbtest"
)

// rgPrivacyEngines yields a migrated, audited database: SQLite always, MySQL
// and PostgreSQL when their test DSN is set.
func rgPrivacyEngines(t *testing.T) map[string]*gorm.DB {
	t.Helper()
	engines := map[string]*gorm.DB{}

	lite, err := database.Open(database.Connection{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "privacy.db")},
		zerolog.New(io.Discard), "silent", 0)
	if err != nil {
		t.Fatal(err)
	}
	engines["sqlite"] = lite

	suffix := time.Now().UnixNano()
	if dsn := os.Getenv(database.PostgresTestEnv); dsn != "" {
		db, drop, err := dbtest.OpenPostgresSchema(dsn, fmt.Sprintf("privacy_%d", suffix))
		if err != nil {
			t.Fatalf("postgres: %v", err)
		}
		t.Cleanup(drop)
		engines["postgres"] = db
	}
	if dsn := os.Getenv(database.MySQLTestEnv); dsn != "" {
		db, drop, err := dbtest.OpenMySQLDatabase(dsn, fmt.Sprintf("privacy_%d", suffix))
		if err != nil {
			t.Fatalf("mysql: %v", err)
		}
		t.Cleanup(drop)
		engines["mysql"] = db
	}

	for name, db := range engines {
		if err := database.Up(db); err != nil {
			t.Fatalf("%s: migrate: %v", name, err)
		}
		if err := audit.Watch(db, "users"); err != nil {
			t.Fatalf("%s: watch: %v", name, err)
		}
	}
	return engines
}

func rgUser(t *testing.T, db *gorm.DB, ctx context.Context, email string, deletedAgo time.Duration) models.User {
	t.Helper()
	user := models.User{Name: "Person " + email, Email: email, Password: "$2a$hash-of-" + email, Role: models.RoleUser}
	if err := db.WithContext(ctx).Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	if deletedAgo > 0 {
		if err := db.WithContext(ctx).Delete(&user).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Unscoped().Model(&models.User{}).Where("id = ?", user.ID).
			UpdateColumn("deleted_at", time.Now().Add(-deletedAgo)).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		token := models.RefreshToken{ID: fmt.Sprintf("%s-%d", strings.Split(email, "@")[0], i), Subject: user.Key(),
			Family: "f", ExpiresAt: time.Now().Add(time.Hour)}
		if err := db.Create(&token).Error; err != nil {
			t.Fatal(err)
		}
	}
	return user
}

// rgAssertAnonymized checks the old account lost its identity and its
// sessions, and that the recent and live accounts were left alone.
func rgAssertAnonymized(t *testing.T, db *gorm.DB, old models.User, untouched ...models.User) {
	t.Helper()
	var got models.User
	if err := db.Unscoped().First(&got, old.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.Name != AnonymousName || got.Email != AnonymousEmail(old.ID) || got.Password != "" ||
		got.TokenVersion != old.TokenVersion+1 || !got.DeletedAt.Valid {
		t.Errorf("old account = %+v", got)
	}
	for _, kept := range untouched {
		var row models.User
		db.Unscoped().First(&row, kept.ID)
		if row.Email != kept.Email || row.Name != kept.Name {
			t.Errorf("%s was changed: %+v", kept.Email, row)
		}
	}
}

// rgAssertTokensRevoked checks no refresh token of the old account survived
// while the 4 of the other accounts did.
func rgAssertTokensRevoked(t *testing.T, db *gorm.DB, old models.User) {
	t.Helper()
	var tokens []models.RefreshToken
	db.Order("id").Find(&tokens)
	for _, token := range tokens {
		if token.Subject == old.Key() {
			t.Errorf("refresh token %s of the anonymised account survived", token.ID)
		}
	}
	if len(tokens) != 4 {
		t.Errorf("tokens left = %d, want the 4 of the other accounts", len(tokens))
	}
}

// rgCheckScrubbedEntry flags an entry that still holds the old identity or
// address, and reports whether it is the old account's anonymisation entry.
func rgCheckScrubbedEntry(t *testing.T, entry audit.Log, oldKey string) bool {
	t.Helper()
	blob := entry.IP
	if entry.Changes != nil {
		blob += *entry.Changes
	}
	if strings.Contains(blob, "old@privacy.test") || strings.Contains(blob, "Person old") {
		t.Errorf("entry %d (%s) still holds the old identity: %s", entry.ID, entry.Action, blob)
	}
	isOld := entry.SubjectID == oldKey || (entry.UserID != nil && *entry.UserID == oldKey)
	if isOld && entry.IP != "" {
		t.Errorf("entry %d keeps the account's address %q", entry.ID, entry.IP)
	}
	return entry.Action == audit.UserAnonymized && entry.SubjectID == oldKey
}

// rgAssertTrailScrubbed checks the whole audit trail through
// rgCheckScrubbedEntry and that exactly one anonymisation was recorded.
func rgAssertTrailScrubbed(t *testing.T, db *gorm.DB, old models.User) {
	t.Helper()
	var entries []audit.Log
	db.Order("id").Find(&entries)
	anonymized := 0
	oldKey := strconv.FormatUint(uint64(old.ID), 10)
	for _, entry := range entries {
		if rgCheckScrubbedEntry(t, entry, oldKey) {
			anonymized++
		}
	}
	if anonymized != 1 {
		t.Errorf("users.anonymized entries = %d, want 1", anonymized)
	}
}

func TestRgPrivacyAnonymizesAccountsDeletedLongAgo(t *testing.T) {
	for name, db := range rgPrivacyEngines(t) {
		t.Run(name, func(t *testing.T) {
			ctx := audit.WithActor(context.Background(), audit.Actor{ID: "999", IP: "203.0.113.50"})
			old := rgUser(t, db, ctx, "old@privacy.test", 40*24*time.Hour)
			recent := rgUser(t, db, ctx, "recent@privacy.test", 5*24*time.Hour)
			live := rgUser(t, db, ctx, "live@privacy.test", 0)

			// A sign-in by the old account, from its address.
			if err := audit.Record(context.Background(), db, audit.Entry{Action: audit.LoginSucceeded,
				Actor: old.Key(), SubjectType: "users", SubjectID: old.Key(), IP: "198.51.100.7"}); err != nil {
				t.Fatal(err)
			}

			anonymizer := NewAnonymizer(db)
			done, err := anonymizer.Run(context.Background(), time.Now().AddDate(0, 0, -30), 0)
			if err != nil || done != 1 {
				t.Fatalf("run = %d, %v; want 1", done, err)
			}

			rgAssertAnonymized(t, db, old, recent, live)
			rgAssertTokensRevoked(t, db, old)
			rgAssertTrailScrubbed(t, db, old)

			again, err := anonymizer.Run(context.Background(), time.Now().AddDate(0, 0, -30), 0)
			if err != nil || again != 0 {
				t.Errorf("second run = %d, %v; want 0", again, err)
			}
		})
	}
}

func TestRgPrivacyRunHonoursTheLimit(t *testing.T) {
	db := rgPrivacyEngines(t)["sqlite"]
	for i := range 3 {
		rgUser(t, db, context.Background(), fmt.Sprintf("gone%d@privacy.test", i), 60*24*time.Hour)
	}
	done, err := NewAnonymizer(db).Run(context.Background(), time.Now().AddDate(0, 0, -30), 2)
	if err != nil || done != 2 {
		t.Fatalf("run = %d, %v; want 2", done, err)
	}
	done, err = NewAnonymizer(db).Run(context.Background(), time.Now().AddDate(0, 0, -30), 2)
	if err != nil || done != 1 {
		t.Fatalf("second run = %d, %v; want 1", done, err)
	}
}
