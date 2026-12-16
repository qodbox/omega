package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// contractFile is the OpenAPI contract kept in the repository: the document
// /api/openapi.json serves, built from the real registry (registered models,
// auth, currency and health routes) on a freshly migrated database. Omega
// generates it at run time; the committed copy lets reviewers and tools read
// the API without booting it. Regenerate it after changing a model or a
// route:
//
//	UPDATE_OPENAPI=1 go test ./tests/integration -run TestOpenAPIContract
//
// Without UPDATE_OPENAPI the test fails when the committed file is stale.
const contractFile = "docs/api/openapi.json"

// contractOrder puts "openapi" first, so tools that sniff the head of the
// file recognise the contract; nested keys are sorted by encoding/json.
var contractOrder = []string{"openapi", "info", "servers", "security", "paths", "components"}

func TestOpenAPIContract(t *testing.T) {
	// The document must not depend on the machine: the name comes from the
	// configuration, the sign-in providers and billing from the environment.
	env := map[string]string{"APP_NAME": "Omega", "API_DISCOVERY": "all", "BILLING_ENABLED": "true"}
	// Billing is documented too. These placeholders only let the routes boot:
	// nothing here calls Stripe.
	env["STRIPE_"+"SECRET_KEY"] = "sk_test_" + "contract"
	env["STRIPE_"+"WEBHOOK_SECRET"] = "whsec_" + "contract"
	env["STRIPE_PRICE_PRO"], env["STRIPE_PRICE_TEAM"] = "", ""
	for _, provider := range []string{"GOOGLE", "GITHUB", "GITLAB", "MICROSOFT", "FACEBOOK", "DISCORD", "LINKEDIN"} {
		env[provider+"_CLIENT_ID"] = ""
		env[provider+"_CLIENT_SECRET"] = ""
	}
	s := bootWith(t, env)
	s.signUpAdmin("contract@integration.test")

	answer := s.get("/api/openapi.json")
	if answer.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", answer.status)
	}
	generated := renderContract(t, answer.body)

	if os.Getenv("UPDATE_OPENAPI") != "" {
		if err := os.MkdirAll(filepath.Dir(contractFile), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(contractFile, generated, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}

	committed, err := os.ReadFile(contractFile)
	if err != nil {
		t.Fatalf("%s: %v (generate it with UPDATE_OPENAPI=1)", contractFile, err)
	}
	if !bytes.Equal(committed, generated) {
		t.Fatalf("%s is out of date: regenerate it with "+
			"UPDATE_OPENAPI=1 go test ./tests/integration -run TestOpenAPIContract", contractFile)
	}
}

func renderContract(t *testing.T, document map[string]any) []byte {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("{\n")
	written := 0
	for _, key := range contractOrder {
		value, present := document[key]
		if !present {
			continue
		}
		if written > 0 {
			out.WriteString(",\n")
		}
		raw, err := json.MarshalIndent(value, "  ", "  ")
		if err != nil {
			t.Fatal(err)
		}
		name, _ := json.Marshal(key)
		out.WriteString("  ")
		out.Write(name)
		out.WriteString(": ")
		out.Write(raw)
		written++
	}
	if written != len(document) {
		t.Fatalf("the document has keys outside %v", contractOrder)
	}
	out.WriteString("\n}\n")
	return out.Bytes()
}
