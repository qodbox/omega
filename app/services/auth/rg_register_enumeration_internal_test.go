package auth

import (
	"context"
	"testing"

	"omega/app/models"
	request "omega/app/requests/auth"
)

// A taken address gets the same nil as a new one, and nothing about the
// existing account changes: not its password, name, role or count.
func TestRegisterATakenAddressChangesNothing(t *testing.T) {
	s, db := newService(t, 5)
	ctx := context.Background()

	if err := s.Register(ctx, request.Register{Name: "Owner", Email: "owner@rg.test", Password: "correct-horse-battery"}); err != nil {
		t.Fatal(err)
	}
	var before models.User
	if err := db.Where("email = ?", "owner@rg.test").Take(&before).Error; err != nil {
		t.Fatal(err)
	}

	err := s.Register(ctx, request.Register{Name: "Squatter", Email: " OWNER@rg.test ", Password: "another-long-passphrase"})
	if err != nil {
		t.Fatalf("a taken address must be answered like a new one, got %v", err)
	}

	var count int64
	db.Model(&models.User{}).Where("email = ?", "owner@rg.test").Count(&count)
	if count != 1 {
		t.Fatalf("accounts for the address = %d, want 1", count)
	}
	var after models.User
	if err := db.Where("email = ?", "owner@rg.test").Take(&after).Error; err != nil {
		t.Fatal(err)
	}
	if after.Password != before.Password || after.Name != before.Name || after.Role != before.Role ||
		after.TokenVersion != before.TokenVersion {
		t.Fatalf("the existing account changed: %+v -> %+v", before, after)
	}
	if !after.CheckPassword("correct-horse-battery") || after.CheckPassword("another-long-passphrase") {
		t.Fatal("the owner's password must still be the only one that works")
	}
}
