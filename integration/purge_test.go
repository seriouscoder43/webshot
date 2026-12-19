//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/store"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestLongSegmentPurgeAndPolicy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	base := "example.com/" + strings.Repeat("a", 127)
	parse := func(raw string) link.Link {
		t.Helper()
		l, err := link.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	parent := parse(base)
	child := parse(base + "/child")
	longer := parse(base + "child")
	childID, longerID := uuid.New(), uuid.New()
	for id, l := range map[uuid.UUID]link.Link{childID: child, longerID: longer} {
		if _, err := db.Insert(
			ctx,
			id,
			l,
			make([]byte, 32),
			l.URL(true),
			c.AllowlistOnly,
		); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		prefix link.Link
		want   uuid.UUID
	}{
		{parent, childID},
		{child, childID},
		{longer, longerID},
	} {
		ids, err := db.PurgeIDs(ctx, tc.prefix.Prefix(), 10)
		if err != nil || len(ids) != 1 || ids[0] != tc.want {
			t.Errorf("purge for %q selected %v, want only %v: %v", tc.prefix.Key, ids, tc.want, err)
		}
	}

	for _, allow := range []bool{false, true} {
		if err := db.AddPrefix(ctx, parent.Prefix(), allow); err != nil {
			t.Fatal(err)
		}
		if listed, err := db.Listed(ctx, child.Prefix(), allow); err != nil || !listed {
			t.Fatalf("child missed parent policy: %v", err)
		}
		if listed, err := db.Listed(ctx, longer.Prefix(), allow); err != nil || listed {
			t.Fatalf("longer segment inherited parent policy: %v", err)
		}
		for _, l := range []link.Link{child, longer} {
			if err := db.AddPrefix(ctx, l.Prefix(), allow); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestPurgeDuringPublication(t *testing.T) {
	const article = "example.com/news/daily/2026/12/19/article?edition=2"
	t.Run("blocked insert", func(t *testing.T) {
		testPurgeDuringPublication(t, article, "example.com/news", false)
	})
	t.Run("blocked commit", func(t *testing.T) {
		testPurgeDuringPublication(t, article, "example.com/news", true)
	})
	t.Run("parent domain", func(t *testing.T) {
		testPurgeDuringPublication(t, "edition."+article, "example.com", true)
	})
	t.Run("deep prefix", func(t *testing.T) {
		testPurgeDuringPublication(t, article, "example.com/news/daily/2026/12/19", true)
	})
}

func testPurgeDuringPublication(t *testing.T, target, prefix string, atCommit bool) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	f := newFixtureWithStore(t, db, c, nil)

	// Stop publication either before INSERT can run or during COMMIT,
	// after the writer has made its last policy decision.
	block := "lock table capture in share mode"
	if atCommit {
		_, err := db.Capture.Exec(ctx, `
			create function pause_commit() returns trigger language plpgsql as $$
			begin
				perform pg_advisory_xact_lock(123);
				return new;
			end $$;
			create constraint trigger pause_commit after insert on capture
			deferrable initially deferred for each row execute function pause_commit();
		`)
		if err != nil {
			t.Fatal(err)
		}
		block = "select pg_advisory_xact_lock(123)"
	}

	tx, err := db.Capture.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, block); err != nil {
		t.Fatal(err)
	}
	job := create(t, f, target)
	writer := waitForBlockedSession(t, db, tx.Conn().PgConn().PID())

	// Deny the parent path through a second replica with independent pools.
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())
	other := openTestStore(t, c)
	admin := service.New(
		ctx,
		c,
		other,
		f.objects,
		f.svc.Crawler,
		provider.Tracer("test"),
	)
	defer admin.Stop()
	deny := func(raw string) {
		t.Helper()
		parent, err := link.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := admin.Deny(ctx, parent.Prefix()); err != nil {
			t.Fatal(err)
		}
	}

	// A stalled commit must not consume the purge timeout of a sibling path.
	deny("example.com/sports")
	waitForPurge(t, recorder)
	recorder.Reset()

	deny(prefix)
	if atCommit {
		waitForBlockedSession(t, db, writer)
	} else {
		waitForPurge(t, recorder)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if atCommit {
		waitForPurge(t, recorder)
	}

	done := terminal(t, f, job.ID)
	f.svc.Stop()
	stored, err := db.ByID(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored != nil || f.objects.count() != 0 {
		t.Fatalf("capture survived purge: job=%s stored=%v objects=%d", done.Status, stored != nil, f.objects.count())
	}
	if atCommit && done.Status != "succeeded" {
		t.Fatalf("publication did not commit: %+v", done)
	}
	if !atCommit && (done.Error == nil || done.Error.Error.Message != "link prefix in denylist") {
		t.Fatalf("expected the new policy to prevent publication: %+v", done)
	}
}

func waitForBlockedSession(t *testing.T, db *store.Store, blocker uint32) uint32 {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		var pid uint32
		err := db.Capture.QueryRow(t.Context(), `
			select coalesce(min(pid), 0) from pg_stat_activity
			where datname = current_database() and $1 = any(pg_blocking_pids(pid))
		`, blocker).Scan(&pid)
		if err != nil {
			t.Fatal(err)
		}
		if pid != 0 {
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no session waited for PostgreSQL backend %d", blocker)
	return 0
}

func waitForPurge(t *testing.T, recorder *tracetest.SpanRecorder) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		for _, span := range recorder.Ended() {
			if span.Name() == "capture.purge" {
				if span.Status().Code == codes.Error {
					t.Fatal("purge failed")
				}
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("purge did not finish")
}
