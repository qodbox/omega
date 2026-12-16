package unit

import (
	"testing"

	"golang.org/x/crypto/bcrypt"

	"omega/app/models"
)

func init() {
	// bcrypt at the production cost takes seconds under the race detector;
	// the suite tests the logic, not the work factor.
	models.PasswordCost = bcrypt.MinCost + 1
}

// The lowered cost must reach the hashes the suite makes, and a hash made at
// it must still verify and be seen as up to date: otherwise every sign-in in
// the suite would rehash and the tests would measure the wrong path.
func TestSuiteHashesAtTheLoweredCost(t *testing.T) {
	user := models.User{}
	if err := user.SetPassword("correct-horse-battery"); err != nil {
		t.Fatal(err)
	}
	cost, err := bcrypt.Cost([]byte(user.Password))
	if err != nil {
		t.Fatal(err)
	}
	if cost != bcrypt.MinCost+1 {
		t.Fatalf("cost = %d, want %d", cost, bcrypt.MinCost+1)
	}
	if !user.CheckPassword("correct-horse-battery") || user.CheckPassword("wrong") {
		t.Error("the hash does not verify as it should")
	}
	if user.NeedsRehash() {
		t.Error("a hash at the current cost is reported as needing a rehash")
	}

	// A hash made below the cost in force is upgraded on the next sign-in.
	weak, err := bcrypt.GenerateFromPassword([]byte("x"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if stale := (models.User{Password: string(weak)}); !stale.NeedsRehash() {
		t.Error("a hash below the cost in force is not reported for rehash")
	}
}
