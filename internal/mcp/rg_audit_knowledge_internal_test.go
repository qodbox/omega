package mcp

import (
	"strings"
	"testing"
)

// The overview an agent reads teaches the per-account channel helper, not a
// hand-built channel name.
func TestRgOverviewTeachesTheUserChannel(t *testing.T) {
	overview := Overview("test")
	if !strings.Contains(overview, "policies.UserChannel(") {
		t.Error("the overview does not mention policies.UserChannel")
	}
	if strings.Contains(overview, `Publish("channel"`) {
		t.Error("the overview still shows a hand-built channel name")
	}
}
