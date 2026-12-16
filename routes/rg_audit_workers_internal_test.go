package routes

import (
	"context"
	"testing"
	"time"

	"omega/app/models"
	"omega/app/services/privacy"
	"omega/internal/audit"
)

func TestRgAnonymizeAndPruneTasks(t *testing.T) {
	app := bootWorkers(t)
	ctx := context.Background()

	user := models.User{Name: "Long Gone", Email: "gone@workers.test", Password: "x", Role: models.RoleUser}
	if err := app.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	if err := app.DB.Delete(&user).Error; err != nil {
		t.Fatal(err)
	}
	if err := app.DB.Unscoped().Model(&models.User{}).Where("id = ?", user.ID).
		UpdateColumn("deleted_at", time.Now().AddDate(0, 0, -31)).Error; err != nil {
		t.Fatal(err)
	}
	stale := audit.Log{Action: "probe", CreatedAt: time.Now().AddDate(-2, 0, 0)}
	if err := app.DB.Create(&stale).Error; err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"anonymize-deleted-users", "prune-audit-logs"} {
		if err := app.Scheduler.RunTask(ctx, name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	var got models.User
	app.DB.Unscoped().First(&got, user.ID)
	if got.Email != privacy.AnonymousEmail(user.ID) || got.Name != privacy.AnonymousName {
		t.Errorf("the task left the account as %q / %q", got.Name, got.Email)
	}
	var left int64
	app.DB.Model(&audit.Log{}).Where("id = ?", stale.ID).Count(&left)
	if left != 0 {
		t.Error("an audit entry older than the retention survived the prune")
	}
}

func TestRgAnonymizeAndPruneCanBeTurnedOff(t *testing.T) {
	t.Setenv("AUTH_ANONYMIZE_AFTER_DAYS", "0")
	t.Setenv("AUDIT_RETENTION_DAYS", "0")
	app := bootWorkers(t)
	ctx := context.Background()

	user := models.User{Name: "Kept", Email: "kept@workers.test", Password: "x", Role: models.RoleUser}
	app.DB.Create(&user)
	app.DB.Unscoped().Model(&models.User{}).Where("id = ?", user.ID).
		UpdateColumn("deleted_at", time.Now().AddDate(-1, 0, 0))
	stale := audit.Log{Action: "probe", CreatedAt: time.Now().AddDate(-5, 0, 0)}
	app.DB.Create(&stale)

	for _, name := range []string{"anonymize-deleted-users", "prune-audit-logs"} {
		if err := app.Scheduler.RunTask(ctx, name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var got models.User
	app.DB.Unscoped().First(&got, user.ID)
	if got.Email != "kept@workers.test" {
		t.Errorf("anonymised although turned off: %q", got.Email)
	}
	var left int64
	app.DB.Model(&audit.Log{}).Where("id = ?", stale.ID).Count(&left)
	if left != 1 {
		t.Error("pruned although turned off")
	}
}
