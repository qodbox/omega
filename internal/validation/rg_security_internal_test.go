package validation

import (
	"errors"
	"fmt"
	"testing"
)

type rgSecuritySubject struct {
	Name string `validate:"required"`
}

// A custom rule or a caller that wraps the validator's error used to turn
// every field failure into an empty *Error: the type assertions did not
// unwrap.
func TestFromValidatorUnwrapsTheValidatorErrors(t *testing.T) {
	raw := validate.Struct(rgSecuritySubject{})
	if raw == nil {
		t.Fatal("an empty required field passed")
	}

	var failure *Error
	if !errors.As(fromValidator(fmt.Errorf("rule: %w", raw)), &failure) {
		t.Fatal("a wrapped validation failure is not an *Error")
	}
	if failure.Fields["Name"] == "" {
		t.Fatalf("the field message was lost: %v", failure.Fields)
	}

	invalid := validate.Struct(42)
	if invalid == nil {
		t.Fatal("a non-struct value was validated")
	}
	if errors.As(fromValidator(fmt.Errorf("caller: %w", invalid)), &failure) {
		t.Fatal("a wrapped misuse was reported as field failures")
	}
}
