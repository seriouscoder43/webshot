//go:build integration

package integration

import (
	"testing"

	"github.com/seriouscoder43/webshot/internal/store"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestSchemaContractRefusesIncompatibleDatabase(t *testing.T) {
	db, c := database(t)
	ctx := t.Context()
	checkRejected := func(name string) {
		t.Helper()
		reopened, err := store.Open(ctx, c, noop.NewTracerProvider().Tracer("schema-test"))
		if err == nil {
			reopened.Close()
			t.Fatalf("webshotd accepted incompatible %s schema", name)
		}
	}

	if _, err := db.Capture.Exec(ctx, "update webshot_schema_contract set version = version - 1"); err != nil {
		t.Fatal(err)
	}
	checkRejected("capture")
	if _, err := db.Capture.Exec(ctx, "update webshot_schema_contract set version = version + 1"); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Shared.Exec(ctx, "update webshot_schema_contract set version = version - 1"); err != nil {
		t.Fatal(err)
	}
	checkRejected("shared")

	if _, err := db.Shared.Exec(ctx, "drop table webshot_schema_contract"); err != nil {
		t.Fatal(err)
	}

	if err := store.CheckSchema(ctx, db.Shared, store.SharedSchemaVersion); err == nil {
		t.Fatal("webshotd accepted unmigrated schema")
	}
}
