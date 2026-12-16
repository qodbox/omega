package main

import (
	"strings"
	"testing"
)

// A generated notification broadcasts on the account's own channel, never on
// a shared, hand-built name every listener could hear.
func TestRgNotificationStubUsesTheUserChannel(t *testing.T) {
	raw, err := stubs.ReadFile("stubs/notification.stub")
	if err != nil {
		t.Fatal(err)
	}
	stub := string(raw)
	if !strings.Contains(stub, "policies.UserChannel(n.UserID)") || !strings.Contains(stub, "UserID uint") {
		t.Errorf("the notification stub does not broadcast on policies.UserChannel:\n%s", stub)
	}
	if strings.Contains(stub, `return "notifications"`) {
		t.Error("the notification stub still broadcasts on a shared channel")
	}
}
