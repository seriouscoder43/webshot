//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/store"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
)

type purgeObjects struct {
	*objects
	beforeDelete func(context.Context, uuid.UUID) error
}

func (o *purgeObjects) Delete(ctx context.Context, id uuid.UUID) error {
	if err := o.beforeDelete(ctx, id); err != nil {
		return err
	}
	return o.objects.Delete(ctx, id)
}

func seedPurge(t *testing.T, db *store.Store, count int) (link.Link, *objects) {
	t.Helper()
	ctx := t.Context()
	l, err := link.Parse("example.com/edition")
	if err != nil {
		t.Fatal(err)
	}

	obj := &objects{data: make(map[uuid.UUID][]byte)}
	for range count {
		id := uuid.New()
		if _, err := db.Insert(
			ctx,
			id,
			l,
			make([]byte, 32),
			l.URL(true),
			false,
		); err != nil {
			t.Fatal(err)
		}
		if err := obj.Put(ctx, id, []byte("archive")); err != nil {
			t.Fatal(err)
		}
	}
	return l, obj
}

func TestPurgeRequest(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)

	// A failure to persist the request must roll back the deny rule too.
	if _, err := db.Shared.Exec(ctx, `
		alter table purge_request add constraint reject_request check (false)
	`); err != nil {
		t.Fatal(err)
	}
	rejected := mustLink(t, "example.com/rejected")
	if err := db.RequestPurge(ctx, rejected); err == nil {
		t.Fatal("accepted a purge that could not be queued")
	}
	if listed, err := db.Listed(ctx, rejected, false); err != nil || listed {
		t.Fatalf("deny rule after rejected purge: listed=%v err=%v", listed, err)
	}
	if _, err := db.Shared.Exec(ctx, "alter table purge_request drop constraint reject_request"); err != nil {
		t.Fatal(err)
	}

	// A new request for the same prefix can arrive as a replica finishes
	// its scan. The old acknowledgement must leave the new request intact.
	l := mustLink(t, "example.com/news")
	if err := db.RequestPurge(ctx, l); err != nil {
		t.Fatal(err)
	}
	first, err := db.ClaimPurge(ctx, c.Purge.Timeout)
	if err != nil || first == nil {
		t.Fatalf("first purge: %v %v", first, err)
	}
	if err := db.RequestPurge(ctx, l); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishPurge(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	second, err := db.ClaimPurge(ctx, c.Purge.Timeout)
	if err != nil || second == nil || second.ID == first.ID || second.Prefix != l.Prefix() {
		t.Fatalf("second purge: %v %v", second, err)
	}
}

func TestSlowPurgeProgress(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	c.Purge.Timeout = time.Second
	c.Purge.DeleteBatchSize = 5
	l, archives := seedPurge(t, db, 5)

	var calls atomic.Int32
	started := make(chan uuid.UUID, 1)
	obj := &purgeObjects{
		objects: archives,
		beforeDelete: func(ctx context.Context, id uuid.UUID) error {
			if calls.Add(1) == 1 {
				started <- id
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(400 * time.Millisecond):
				return nil
			}
		},
	}

	s := service.New(
		ctx,
		c,
		db,
		obj,
		testCrawler{db: db},
		noop.NewTracerProvider().Tracer("test"),
	)
	defer s.Stop()
	if err := s.Deny(ctx, l); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-started:
		if row, err := db.ByID(ctx, id); err != nil || row != nil {
			t.Errorf("pending deletion still visible: %+v %v", row, err)
		}
		if row, err := db.ByHash(ctx, l, make([]byte, 32)); err != nil || row != nil {
			t.Errorf("pending deletion available for reuse: %+v %v", row, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("purge did not start")
	}
	waitForPurge(t, db)
	if obj.count() != 0 || calls.Load() != 5 {
		t.Fatalf("remaining archives=%d, delete calls=%d", obj.count(), calls.Load())
	}
}

func TestPurgeRetriesOnlyUnfinishedArchives(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	c.Purge.Timeout = time.Second
	c.Purge.DeleteBatchSize = 2
	l, archives := seedPurge(t, db, 4)

	// Complete one delete, let the next exhaust its deadline, and require
	// progress through the rest of the prefix without another admin request.
	var timedOut uuid.UUID
	calls := make(map[uuid.UUID]int)
	obj := &purgeObjects{
		objects: archives,
		beforeDelete: func(ctx context.Context, id uuid.UUID) error {
			calls[id]++
			if len(calls) == 2 && calls[id] == 1 {
				<-ctx.Done()
				timedOut = id
				return ctx.Err()
			}
			return nil
		},
	}
	s := service.New(
		ctx,
		c,
		db,
		obj,
		testCrawler{db: db},
		noop.NewTracerProvider().Tracer("test"),
	)
	defer s.Stop()
	if err := s.Deny(ctx, l); err != nil {
		t.Fatal(err)
	}
	waitForPurge(t, db)
	s.Stop()

	if archives.count() != 0 || len(calls) != 4 || calls[timedOut] != 2 {
		t.Fatalf("remaining archives=%d, timed out=%v, delete calls=%v", archives.count(), timedOut, calls)
	}
	for id, n := range calls {
		if id != timedOut && n != 1 {
			t.Errorf("successfully deleted archive %v was retried %d times", id, n-1)
		}
	}
}

func TestPurgeResumesAfterRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	c.Purge.Timeout = time.Second
	l, archives := seedPurge(t, db, 1)
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())
	tracer := provider.Tracer("test")

	// Simulate a webshotd replica stopping just after it claims a purge request.
	request, span := tracer.Start(ctx, "deny")
	err := db.RequestPurge(request, l)
	span.End()
	if err != nil {
		t.Fatal(err)
	}
	if p, err := db.ClaimPurge(ctx, c.Purge.Timeout); err != nil || p == nil {
		t.Fatalf("claim purge: %v %v", p, err)
	}

	// Stop the next replica while S3 is busy. The archive key must survive
	// even though the capture can no longer be looked up.
	started := make(chan uuid.UUID, 1)
	obj := &purgeObjects{
		objects: archives,
		beforeDelete: func(ctx context.Context, id uuid.UUID) error {
			started <- id
			<-ctx.Done()
			return ctx.Err()
		},
	}
	s := service.New(ctx, c, db, obj, testCrawler{db: db}, tracer)
	defer s.Stop()
	select {
	case id := <-started:
		s.Stop()
		if row, err := db.ByID(ctx, id); err != nil || row != nil || archives.count() != 1 {
			t.Fatalf("interrupted deletion: row=%v objects=%d err=%v", row, archives.count(), err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned purge was not resumed")
	}
	if err := s.Deny(ctx, l); !errors.Is(err, service.ErrStopping) {
		t.Fatalf("deny after shutdown: %v", err)
	}

	other := openTestStore(t, c)
	next := service.New(ctx, c, other, archives, testCrawler{db: other}, tracer)
	defer next.Stop()
	waitForPurge(t, other)
	next.Stop()
	if archives.count() != 0 {
		t.Fatal("archive survived restart")
	}
	for _, ended := range recorder.Ended() {
		if ended.Name() == "capture.delete_archive" && ended.Status().Code != codes.Error &&
			ended.SpanContext().TraceID() == span.SpanContext().TraceID() {
			return
		}
	}
	t.Fatal("resumed deletion lost the request trace")
}

func TestLongSegmentPurgeAndPolicy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	for _, width := range []int{139, 255, 256, 257, 4096} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			const start = "example.com/"
			base := start + urlPart(width-len(start))
			parent := mustLink(t, base)
			child := mustLink(t, base+"/child")
			longer := mustLink(t, base+"child")
			childID, longerID := uuid.New(), uuid.New()
			for id, l := range map[uuid.UUID]link.Link{childID: child, longerID: longer} {
				if _, err := db.Insert(ctx, id, l, make([]byte, 32), l.URL(true), c.AllowlistOnly); err != nil {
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
					t.Errorf("purge selected %v, want only %v: %v", ids, tc.want, err)
				}
			}
			for _, allow := range []bool{false, true} {
				if err := db.AddPrefix(ctx, parent, allow); err != nil {
					t.Fatal(err)
				}
				if listed, err := db.Listed(ctx, child, allow); err != nil || !listed {
					t.Fatalf("child missed parent policy: %v", err)
				}
				if listed, err := db.Listed(ctx, longer, allow); err != nil || listed {
					t.Fatalf("longer segment inherited parent policy: %v", err)
				}
				for _, l := range []link.Link{child, longer} {
					if err := db.AddPrefix(ctx, l, allow); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestPolicyAndPurgeBoundaries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _ := database(t)
	tests := []struct {
		raw        string
		host, path bool
	}{
		{"example.com", true, false},
		{"example.com/news/?q=1", true, true},
		{"example.com/news/a.b", true, true},
		{"example.com/news.html", true, false},
		{"example.com/News", true, false},
		{"example.com/news%2Fchild", true, false},
		{"a.b.example.com/news", true, false},
		{"badexample.com/news", false, false},
		{"example.com.org/news", false, false},
	}
	ids := make([]uuid.UUID, len(tests))
	for i, tc := range tests {
		l := mustLink(t, tc.raw)
		ids[i] = uuid.New()
		if _, err := db.Insert(ctx, ids[i], l, make([]byte, 32), l.URL(true), false); err != nil {
			t.Fatal(err)
		}
	}

	for _, raw := range []string{"example.com/news/?ignored", "example.com/"} {
		rule := mustLink(t, raw)
		if err := db.AddPrefix(ctx, rule, true); err != nil {
			t.Fatal(err)
		}
		purge, err := db.PurgeIDs(ctx, rule.Prefix(), len(tests))
		if err != nil {
			t.Fatal(err)
		}
		for i, tc := range tests {
			want := tc.path
			if rule.PolicyPath() == "" {
				want = tc.host
			}
			listed, err := db.Listed(ctx, mustLink(t, tc.raw), true)
			selected := slices.Contains(purge, ids[i])
			if err != nil || listed != want || selected != want {
				t.Errorf("rule %s for %s: listed=%v purge=%v want %v: %v", raw, tc.raw, listed, selected, want, err)
			}
		}
		if err := db.RemoveAllow(ctx, rule); err != nil {
			t.Fatal(err)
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
		prefix := "example.com/news/daily/2026/12/19/region/city"
		testPurgeDuringPublication(t, prefix+"/article", prefix, true)
	})
	t.Run("long prefix", func(t *testing.T) {
		prefix := "example.com/" + urlPart(3521)
		testPurgeDuringPublication(t, prefix+"/article", prefix, true)
	})
}

func testPurgeDuringPublication(t *testing.T, target, prefix string, atCommit bool) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	f := newFixtureWithStore(t, db, c, nil)

	// Pause the capture insert either before INSERT runs or during COMMIT,
	// after webshotd has checked policy for the last time.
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
	other := openTestStore(t, c)
	admin := service.New(
		ctx,
		c,
		other,
		f.objects,
		f.svc.Crawler,
		noop.NewTracerProvider().Tracer("test"),
	)
	defer admin.Stop()
	deny := func(raw string) {
		t.Helper()
		parent, err := link.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := admin.Deny(ctx, parent); err != nil {
			t.Fatal(err)
		}
	}

	// A stalled commit must not consume the purge timeout of a sibling path.
	deny("example.com/sports")
	waitForPurge(t, db)

	deny(prefix)
	if atCommit {
		waitForBlockedSession(t, db, writer)
	} else {
		waitForPurge(t, db)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if atCommit {
		waitForPurge(t, db)
	}

	done := terminal(t, f, job.Uuid)
	f.svc.Stop()
	stored, err := db.ByID(ctx, job.Uuid)
	if err != nil {
		t.Fatal(err)
	}
	if stored != nil || f.objects.count() != 0 {
		t.Fatalf("capture survived purge: job=%s stored=%v objects=%d", done.Status, stored != nil, f.objects.count())
	}
	if atCommit && done.Status != "succeeded" {
		t.Fatalf("capture metadata did not commit: %+v", done)
	}
	if !atCommit && (done.Error == nil || done.Error.Error.Message != "link matches a denylist rule") {
		t.Fatalf("expected the new policy to block the capture insert: %+v", done)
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

// Either replica can claim work. Check purge requests first because the
// archive deletion queue can be empty before a purge scan starts.
func waitForPurge(t *testing.T, db *store.Store) {
	t.Helper()
	ctx := t.Context()
	const requests = "select exists (select from purge_request)"
	const deletions = "select exists (select from archive_deletion)"

	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		var pending bool
		if err := db.Shared.QueryRow(ctx, requests).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if !pending {
			if err := db.Capture.QueryRow(ctx, deletions).Scan(&pending); err != nil {
				t.Fatal(err)
			}
		}
		if !pending {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("purge did not finish")
}
