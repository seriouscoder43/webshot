//go:build integration

package integration

import (
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/sql"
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

func TestCaptureDeadlinesMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pending, running, unstaged := uuid.New(), uuid.New(), uuid.New()
	db, _ := databaseWithSeed(t, func(path string, conn *pgx.Conn) {
		if path != "schema/shared_state_db/migrations/V0008__capture_deadlines.sql" {
			return
		}
		if _, err := conn.Exec(ctx, `
			insert into crawl_job (id, link, status)
			values ($1, 'example.com/a', 'pending'), ($2, 'example.com/b', 'running'),
			       ($3, 'example.com/c', 'pending')`, pending, running, unstaged); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `
			insert into capture_attempt (job_id, token, pod_uid, deadline)
			values ($1, 'first', 'pending-pod', null),
			       ($2, 'second', 'running-pod', now() + interval '20 seconds')`, pending, running); err != nil {
			t.Fatal(err)
		}
	})
	for _, id := range []uuid.UUID{pending, unstaged} {
		job, err := db.Job(ctx, id)
		if err != nil || job == nil || !job.Deadline.Equal(job.CreatedAt.Add(time.Minute)) {
			t.Fatalf("pending job after migration: %+v, %v", job, err)
		}
	}
	for _, id := range []uuid.UUID{pending, running} {
		a, err := db.Attempt(ctx, id)
		if err != nil || a.AttemptID != id || a.Replacing || a.PodUID != a.Status+"-pod" {
			t.Fatalf("migrated attempt %s has UUID %s and Pod %q: %v", id, a.AttemptID, a.PodUID, err)
		}
		if id == pending && !a.Deadline.IsZero() || id == running && !a.Deadline.Equal(a.JobDeadline) {
			t.Fatalf("job %s has deadline %v and attempt deadline %v", id, a.JobDeadline, a.Deadline)
		}
	}
}

func TestPrefixTreeMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	chunk := strings.Repeat("a", 127)
	// Historical rows include empty segments that new captures collapse.
	historical := func(path string) link.Link {
		return link.Link{Host: "example.com", Path: path, Key: "example.com" + strings.TrimSuffix(path, "/")}
	}
	joined := historical("/a.b//" + chunk + chunk + "tail//")
	split := historical("/a.b//" + chunk + "/" + chunk + "/tail//")

	// Both links had the same tree. Only prefix_key retained the separators.
	oldTree := "h.x636f6d.x6578616d706c65.p.x612e62.x" +
		strings.Repeat(".x"+strings.Repeat("61", 127), 2) + ".x7461696c.x"
	rows := map[uuid.UUID]link.Link{uuid.New(): joined, uuid.New(): split}
	db, _ := databaseWithSeed(t, func(path string, conn *pgx.Conn) {
		switch path {
		case "schema/capture_meta_db/migrations/V0003__prefix_tree.sql":
			for id, l := range rows {
				if _, err := conn.Exec(
					ctx,
					sql.Query("insert_capture"),
					id,
					l.Key,
					l.Prefix(),
					oldTree,
					make([]byte, 32),
					l.URL(true),
				); err != nil {
					t.Fatal(err)
				}
			}
		case "schema/shared_state_db/migrations/V0006__prefix_tree.sql":
			for _, name := range []string{"insert_allowlist_prefix", "insert_denylist_prefix"} {
				if _, err := conn.Exec(ctx, sql.Query(name), joined.Prefix(), oldTree, "test"); err != nil {
					t.Fatal(err)
				}
			}
		}
	})

	for id, l := range rows {
		ids, err := db.PurgeIDs(ctx, l.Prefix(), 10)
		if err != nil || len(ids) != 1 || ids[0] != id {
			t.Fatalf("migrated purge selected %v, want only %v: %v", ids, id, err)
		}
	}
	for _, allow := range []bool{false, true} {
		if listed, err := db.Listed(ctx, joined, allow); err != nil || !listed {
			t.Fatalf("migrated policy missing: %v", err)
		}
		if listed, err := db.Listed(ctx, split, allow); err != nil || listed {
			t.Fatalf("migrated policy matched a different path: %v", err)
		}
	}
}
