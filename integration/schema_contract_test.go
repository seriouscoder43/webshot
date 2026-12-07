//go:build integration

package integration

import (
	"github.com/seriouscoder43/webshot/internal/store"
	"go.opentelemetry.io/otel/trace/noop"
	"testing"
)

func TestSchemaContractRefusesIncompatibleDatabase(t *testing.T) {
	db, c := database(t)

	if _, err := db.Shared.Exec(
		t.Context(),
		"UPDATE webshot_schema_contract SET version=1",
	); err != nil {
		t.Fatal(err)
	}

	reopened, err := store.Open(
		t.Context(),
		c,
		noop.NewTracerProvider().Tracer("schema-test"),
	)
	if err == nil {
		reopened.Close()
		t.Fatal("daemon accepted incompatible shared schema")
	}

	if _, err := db.Shared.Exec(t.Context(), "DROP TABLE webshot_schema_contract"); err != nil {
		t.Fatal(err)
	}

	if err := store.CheckSchema(t.Context(), db.Shared, store.SharedSchemaVersion); err == nil {
		t.Fatal("daemon accepted unmigrated schema")
	}
}
