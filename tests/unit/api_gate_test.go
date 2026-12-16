package unit

import (
	"context"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"omega/internal/api"
)

// Un registre sans gate refuse tout : c'est le defaut voulu en production, parce
// qu'un schema GraphQL monte sans policies servait auparavant chaque table a
// n'importe quel appelant authentifie. Les cas qui couvrent la mecanique des
// resolvers, et non l'autorisation, passent par ici pour dire explicitement
// qu'ils travaillent gate ouvert.
func openGate(registry *api.Registry) *api.Registry {
	registry.Protect(
		func(context.Context, any, string, ...any) bool { return true },
		func(context.Context) any { return unitActor{} },
	)
	return registry
}

type unitActor struct{}

func (unitActor) Role() string { return "admin" }

type gatedRow struct {
	ID    uint   `json:"id"`
	Label string `json:"label"`
}

func (gatedRow) TableName() string { return "gated" }

// Without a gate the GraphQL resolvers refuse every read (REST is guarded by
// the Authorize middleware instead); openGate is what lets the resolver tests
// through. Both halves are checked, so a registry that stopped refusing by
// default would fail here instead of going unnoticed behind openGate.
func TestAGraphQLSchemaWithoutAGateRefusesAndOpenGateServes(t *testing.T) {
	db := apiCovOpen(t)
	if err := db.Exec(`CREATE TABLE gated (id INTEGER PRIMARY KEY, label TEXT)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO gated (label) VALUES ('derriere la porte')`).Error; err != nil {
		t.Fatal(err)
	}

	query := func(registry *api.Registry) *graphql.Result {
		t.Helper()
		api.Register[gatedRow](registry, "gated", "gated_row")
		schema, err := registry.Schema()
		if err != nil {
			t.Fatal(err)
		}
		return graphql.Do(graphql.Params{Schema: schema, RequestString: `{ gated { id label } }`, Context: context.Background()})
	}

	closed := query(api.NewRegistry(db))
	if rows := gqlList(closed, "gated"); len(rows) != 0 || len(closed.Errors) == 0 {
		t.Fatalf("no gate: rows = %v, errors = %v, want a refusal", rows, closed.Errors)
	}
	if strings.Contains(closed.Errors[0].Message, "Cannot query field") {
		t.Fatalf("no gate: the field is missing from the schema, not refused: %v", closed.Errors)
	}

	open := query(openGate(api.NewRegistry(db)))
	rows := gqlList(open, "gated")
	if len(open.Errors) > 0 || len(rows) != 1 || rows[0]["label"] != "derriere la porte" {
		t.Fatalf("open gate: rows = %v, errors = %v", rows, open.Errors)
	}
}
