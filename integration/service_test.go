//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/api"
	"github.com/seriouscoder43/webshot/internal/api/common"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/testsupport"
	"go.opentelemetry.io/otel/trace/noop"
)

type captureFunc func(context.Context, link.Link) (archive.Result, error)

func (f captureFunc) Capture(
	ctx context.Context,
	l link.Link,
) (archive.Result, error) {
	return f(ctx, l)
}

type testCrawler struct {
	captureFunc
	db       *store.Store
	lifetime time.Duration
}

func (testCrawler) UploadsWaiting() int64 { return 0 }

func (c testCrawler) Reconcile(ctx context.Context, reservations []store.Reservation) ([]uuid.UUID, error) {
	ids := make([]uuid.UUID, 0, len(reservations))
	for _, a := range reservations {
		if a.Status == "pending" {
			if err := startTestAttempt(ctx, c.db, a.JobID, time.Now().Add(c.lifetime)); err != nil {
				return ids, err
			}
		}
		ids = append(ids, a.JobID)
	}
	return ids, nil
}

func (testCrawler) Cleanup(context.Context, uuid.UUID) (bool, error) {
	return true, nil
}

type objects struct {
	mu   sync.Mutex
	data map[uuid.UUID][]byte
	fail bool
}

func (o *objects) Put(
	_ context.Context,
	id uuid.UUID,
	b []byte,
) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.fail {
		return errors.New("upload unavailable")
	}

	o.data[id] = b

	return nil
}

func (o *objects) Delete(_ context.Context, id uuid.UUID) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	delete(o.data, id)

	return nil
}

func (o *objects) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()

	return len(o.data)
}

type fixture struct {
	db            *store.Store
	svc           *service.Service
	public, admin *httptest.Server
	objects       *objects
}

func newFixture(t *testing.T, crawl captureFunc) *fixture {
	t.Helper()
	db, c := database(t)
	return newFixtureWithStore(t, db, c, crawl)
}

func newFixtureWithStore(
	t *testing.T,
	db *store.Store,
	c config.Config,
	crawl captureFunc,
) *fixture {
	t.Helper()
	obj := &objects{data: make(map[uuid.UUID][]byte)}

	if crawl == nil {
		crawl = func(_ context.Context, l link.Link) (archive.Result, error) {
			sum := sha256.Sum256([]byte(l.Key))

			return archive.Result{
				WACZ:      []byte("archive"),
				Hash:      sum[:],
				ReplayURL: l.URL(true),
			}, nil
		}
	}

	s := service.New(
		t.Context(),
		c,
		db,
		obj,
		testCrawler{crawl, db, c.Crawler.JobTimeout()},
		noop.NewTracerProvider().Tracer("test"),
	)
	t.Cleanup(s.Stop)
	p, a := s.Handlers()
	pub, adm := httptest.NewServer(p), httptest.NewServer(a)
	t.Cleanup(pub.Close)
	t.Cleanup(adm.Close)

	return &fixture{
		db,
		s,
		pub,
		adm,
		obj,
	}
}

// Pass a nil contract only for requests outside OpenAPI, such as a metrics
// scrape or a route deliberately sent to the wrong listener.
func request(
	t *testing.T,
	c contract,
	base, method, path string,
	body any,
	status int,
) []byte {
	t.Helper()
	reader, raw := body.(io.Reader)
	if body != nil && !raw {
		b, e := json.Marshal(body)
		if e != nil {
			t.Fatal(e)
		}

		reader = bytes.NewReader(b)
	}

	r, e := http.NewRequest(
		method,
		base+path,
		reader,
	)
	if e != nil {
		t.Fatal(e)
	}

	r.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	if c != nil {
		client.Transport = validatingTransport{http.DefaultTransport, c}
	}
	resp, e := client.Do(r)
	if e != nil {
		t.Fatal(e)
	}

	defer resp.Body.Close()

	b, e := io.ReadAll(resp.Body)
	if e != nil {
		t.Fatal(e)
	}

	if resp.StatusCode != status {
		t.Fatalf(
			"%s %s: status %d want %d: %s",
			method,
			path,
			resp.StatusCode,
			status,
			b,
		)
	}

	return b
}

func decode[T any](t *testing.T, body []byte) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func getPublic[T any](t *testing.T, base, path string) T {
	t.Helper()
	return decode[T](t, request(t, publicAPI, base, "GET", path, nil, http.StatusOK))
}

func create(t *testing.T, f *fixture, raw string) api.CaptureJob {
	t.Helper()
	return submitCapture(t, f.public.URL, raw)
}

func submitCapture(t *testing.T, base, raw string) api.CaptureJob {
	t.Helper()
	body := request(t, publicAPI, base, "POST", "/v1/capture",
		api.CreateCaptureJSONRequestBody{Link: raw}, http.StatusAccepted)
	return decode[api.CaptureJob](t, body)
}

func terminal(
	t *testing.T,
	f *fixture,
	id uuid.UUID,
) *store.Job {
	t.Helper()
	until := time.Now().Add(5 * time.Second)

	for time.Now().Before(until) {
		j, e := f.db.Job(t.Context(), id)
		if e != nil {
			t.Fatal(e)
		}

		if j.Status == "succeeded" || j.Status == "failed" {
			return j
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("job did not finish")

	return nil
}

func TestRoutes(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)

	for _, tc := range []struct {
		method, path string
		body         any
		status       int
		message      string
	}{
		{
			"GET",
			"/v1/capture",
			nil,
			400,
			"link: missing parameter",
		},
		{
			"GET",
			"/v1/capture/prefix",
			nil,
			400,
			"prefix: missing parameter",
		},
		{
			"GET",
			"/v1/capture?link=example.com./news",
			nil,
			400,
			"link: invalid parameter",
		},
		{
			"GET",
			"/v1/capture?link=example.com&page_token=bad",
			nil,
			400,
			"invalid page token",
		},
		{
			"GET",
			"/v1/capture/not-a-uuid",
			nil,
			400,
			"uuid: invalid parameter",
		},
		{
			"GET",
			"/v1/capture/" + uuid.New().String(),
			nil,
			404,
			"capture not found",
		},
		{
			"GET",
			"/v1/capture/jobs/not-a-uuid",
			nil,
			400,
			"uuid: invalid parameter",
		},
		{
			"GET",
			"/v1/capture/jobs/" + uuid.New().String(),
			nil,
			404,
			"job not found",
		},
		{
			"POST",
			"/v1/capture",
			map[string]string{},
			400,
			"invalid request body",
		},
		{
			"POST",
			"/v1/capture",
			map[string]string{"link": "https://example.com./news"},
			400,
			"invalid parameter",
		},
		{
			"POST",
			"/v1/capture",
			map[string]string{"link": "127.0.0.1"},
			400,
			"invalid parameter",
		},
		{
			"POST",
			"/v1/capture",
			map[string]string{
				"link":  "example.com",
				"extra": "no",
			},
			400,
			"invalid request body",
		},
	} {
		t.Run(
			tc.method+tc.path,
			func(t *testing.T) {
				b := request(
					t,
					publicAPI, f.public.URL,
					tc.method,
					tc.path,
					tc.body,
					tc.status,
				)
				e := decode[common.ErrorEnvelope](t, b)

				if e.Error.Message != tc.message {
					t.Fatalf("%s", b)
				}
			},
		)
	}

	request(
		t,
		nil, f.public.URL,
		"POST",
		"/v1/allowlist/add",
		api.AddAllowlistPrefixJSONRequestBody{Link: "example.com"},
		404,
	)
	request(
		t,
		nil, f.admin.URL,
		"POST",
		"/v1/capture",
		api.CreateCaptureJSONRequestBody{Link: "example.com"},
		404,
	)
}

func TestCaptureLinkIdentity(t *testing.T) {
	t.Parallel()
	// Identical content should only be reused for the same capture key.
	f := newFixture(t, func(_ context.Context, l link.Link) (archive.Result, error) {
		return archive.Result{WACZ: []byte("archive"), Hash: make([]byte, 32), ReplayURL: l.URL(true)}, nil
	})
	ids := map[string]uuid.UUID{}
	for _, tc := range []struct{ raw, key string }{
		{"example.com/news//", "example.com/news/"},
		{"example.com/news", "example.com/news"},
		{"example.com//a///b//?next=/a/", "example.com/a/b/?next=/a/"},
		{"example.com/a/b/?next=/a", "example.com/a/b/?next=/a"},
		{"example.com/a/b/?next=/a//", "example.com/a/b/?next=/a//"},
	} {
		j := create(t, f, tc.raw)
		finished := terminal(t, f, j.Uuid)
		if finished.Status != "succeeded" || finished.Result == nil {
			t.Fatalf("%q: %+v", tc.raw, finished)
		}
		id := finished.Result.ID
		job := getPublic[api.CaptureJob](t, f.public.URL, "/v1/capture/jobs/"+j.Uuid.String())
		details := getPublic[api.CaptureDetails](t, f.public.URL, "/v1/capture/"+id.String())
		wantURL := f.svc.Config.S3.PublicBaseURL + "/" + id.String() + ".wacz"
		if details.Uuid != id || details.Link != tc.key || details.StorageUrl != wantURL {
			t.Fatalf("%q: capture details: %+v", tc.raw, details)
		}
		stored, err := f.db.ByID(t.Context(), id)
		if err != nil || stored == nil || stored.Link != tc.key || stored.ReplayURL != "https://"+tc.key ||
			j.Link != tc.key || job.Result == nil || job.Result.Link != tc.key || job.Result.Uuid != id {
			t.Fatalf("%q: job=%+v capture=%+v err=%v", tc.raw, job, stored, err)
		}
		for _, raw := range []string{tc.raw, tc.key} {
			page := getPublic[api.PagedFindCapturesByLinkResponse](t, f.public.URL, "/v1/capture?link="+url.QueryEscape(raw))
			if len(page.Items) != 1 || page.Items[0].Uuid != id {
				t.Fatalf("exact search for %q: %+v", raw, page)
			}
		}
		if again := create(t, f, tc.key); again.Uuid != j.Uuid {
			t.Fatalf("%q and %q produced different jobs", tc.raw, tc.key)
		}
		ids[tc.key] = id
	}
	if f.objects.count() != len(ids) {
		t.Fatal("distinct keys shared an archive")
	}
	page := getPublic[api.PagedFindCapturesByPrefixResponse](t, f.public.URL, "/v1/capture/prefix?prefix="+url.QueryEscape("example.com/news//"))
	if len(page.Items) != 1 || page.Items[0].Link != "example.com/news/" || page.Items[0].Uuid != ids["example.com/news/"] {
		t.Fatalf("prefix search: %+v", page)
	}
}

func TestConcurrentRateLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	var wg sync.WaitGroup
	ids := make(chan uuid.UUID, 12)

	for range 12 {
		wg.Go(
			func() {
				j := create(
					t,
					f,
					"https://example.com/same",
				)
				ids <- j.Uuid
			},
		)
	}

	wg.Wait()
	close(ids)
	var first uuid.UUID

	for id := range ids {
		if first == uuid.Nil() {
			first = id
		}

		if id != first {
			t.Errorf("different job: %s", id)
		}
	}

	if j := terminal(
		t,
		f,
		first,
	); j.Status != "succeeded" {
		t.Fatalf("%+v", j)
	}

	var count int

	if e := f.db.Shared.QueryRow(t.Context(), "select count(*) from crawl_job").Scan(
		&count,
	); e != nil || count != 1 {
		t.Fatalf(
			"jobs %d: %v",
			count,
			e,
		)
	}
}

func TestCaptureDurationWithClockSkew(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)

	// Both jobs start an hour ahead of webshotd's clock. Only the failed job
	// sees the database clock move back before it finishes.
	_, err := f.db.Shared.Exec(t.Context(), `
		create function skew_job_clock() returns trigger language plpgsql as $$
		begin
			if new.status = 'running' then
				new.started_at := now() + interval '1 hour';
			elsif new.status = 'succeeded' then
				new.finished_at := new.started_at + interval '1234 milliseconds';
			end if;
			return new;
		end $$;
		create trigger skew_job_clock before update of status on crawl_job
		for each row execute function skew_job_clock();
	`)
	if err != nil {
		t.Fatal(err)
	}

	if j := terminal(t, f, create(t, f, "example.com/first").Uuid); j.Status != "succeeded" {
		t.Fatalf("first job: %+v", j)
	}

	f.objects.mu.Lock()
	f.objects.fail = true
	f.objects.mu.Unlock()
	if j := terminal(t, f, create(t, f, "example.com/second").Uuid); j.Status != "failed" ||
		j.StartedAt == nil || j.FinishedAt == nil || !j.StartedAt.After(*j.FinishedAt) {
		t.Fatalf("second job: %+v", j)
	}

	// The final job status is visible before webshotd updates its metrics.
	f.svc.Stop()
	metrics := request(t, nil, f.admin.URL, "GET", "/service/monitor", nil, http.StatusOK)
	for _, sample := range []string{
		`capture_jobs_finished_total{result="succeeded"} 1`,
		`capture_jobs_finished_total{result="failed"} 1`,
		`capture_captures_total{result="succeeded"} 1`,
		`capture_duration_ms_sum{result="succeeded"} 1234`,
		`capture_captures_total{result="failed"} 1`,
		`capture_duration_ms_sum{result="failed"} 0`,
	} {
		if !bytes.Contains(metrics, []byte(sample+"\n")) {
			t.Errorf("missing metric %s", sample)
		}
	}
}

func TestJobFailures(t *testing.T) {
	for _, tc := range []struct {
		name           string
		err            error
		upload, insert bool
		message        string
	}{
		{
			"crawler",
			errors.New("browser crashed: https://user:password@private.internal/?token=secret"),
			false,
			false,
			"capture failed",
		},
		{
			"size",
			fmt.Errorf("body: %w", capture.ErrSizeLimit),
			false,
			false,
			"capture size limit exceeded",
		},
		{
			"timeout",
			fmt.Errorf("private endpoint: %w", context.DeadlineExceeded),
			false,
			false,
			"capture timed out",
		},
		{
			"canceled",
			context.Canceled,
			false,
			false,
			"capture was canceled",
		},
		{
			"memory",
			&capture.Failure{Code: "memory_limit", Cause: errors.New("private container ID")},
			false,
			false,
			"capture exceeded RAM limit",
		},
		{
			"scratch",
			fmt.Errorf("write /private/work: %w", syscall.ENOSPC),
			false,
			false,
			"capture exceeded temporary storage limit",
		},
		{
			"navigation",
			&capture.Failure{Code: "navigation_failed", Detail: "navigation: net::ERR_NAME_NOT_RESOLVED"},
			false,
			false,
			"navigation: net::ERR_NAME_NOT_RESOLVED",
		},
		{
			"http-status",
			&capture.Failure{Code: "navigation_failed", Detail: "navigation: HTTP 404"},
			false,
			false,
			"navigation: HTTP 404",
		},
		{
			"unsafe-navigation",
			&capture.Failure{Code: "navigation_failed", Detail: "navigation: https://user:password@private.internal/?token=secret"},
			false,
			false,
			"page navigation failed",
		},
		{
			"startup",
			&capture.Failure{Code: "browser_start_failed", Cause: errors.New("exec /private/browser")},
			false,
			false,
			"browser could not start",
		},
		{
			"policy",
			capture.PolicyFailure("link matches a denylist rule"),
			false,
			false,
			"link matches a denylist rule",
		},
		{
			"upload",
			nil,
			true,
			false,
			"internal server error",
		},
		{
			"insert",
			nil,
			false,
			true,
			"internal server error",
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				f := newFixture(
					t,
					func(context.Context, link.Link) (archive.Result, error) {
						return archive.Result{
							WACZ:      []byte("x"),
							Hash:      make([]byte, 32),
							ReplayURL: "https://example.com",
						}, tc.err
					},
				)
				f.objects.fail = tc.upload

				if tc.insert {
					if _, e := f.db.Capture.Exec(
						t.Context(),
						"alter table capture add constraint force_failure check (false)",
					); e != nil {
						t.Fatal(e)
					}
				}

				j := terminal(
					t,
					f,
					create(
						t,
						f,
						"example.com",
					).Uuid,
				)
				if j.Status != "failed" || j.Error == nil ||
					j.Error.Error.Message != tc.message {
					t.Fatalf("%+v", j)
				}

				public := getPublic[api.CaptureJob](t, f.public.URL, "/v1/capture/jobs/"+j.ID.String())
				if public.Error == nil || public.Error.Error.Message != tc.message {
					t.Fatalf("public error: %+v", public.Error)
				}

				cached := create(t, f, "example.com")
				if cached.Uuid != j.ID || cached.Error == nil || cached.Error.Error.Message != tc.message {
					t.Fatalf("reused job: %+v", cached)
				}

				if f.objects.count() != 0 {
					t.Fatal("orphaned upload")
				}
			},
		)
	}
}

func TestPolicyUnicode(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	for _, invalid := range []string{"\xff", `\ud800`} {
		body := `{"link":"example.com/` + invalid + `"}`
		request(t, adminAPI, f.admin.URL, "POST", "/v1/denylist/check", strings.NewReader(body), 400)
		request(t, publicAPI, f.public.URL, "POST", "/v1/capture", strings.NewReader(body), 400)
	}

	request(t, adminAPI, f.admin.URL, "POST", "/v1/denylist/deny-and-purge",
		strings.NewReader(`{"link":"example.com/cafe\u0301"}`), 202)
	for _, path := range []string{"café", "cafe\u0301"} {
		body := common.LinkRequest{Link: "example.com/" + path}
		request(t, adminAPI, f.admin.URL, "POST", "/v1/denylist/check", body, 403)
		request(t, publicAPI, f.public.URL, "POST", "/v1/capture", body, 403)
	}
}

func TestPolicyAndPurge(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	for _, tc := range []struct {
		action, raw string
		status      int
	}{
		{"add", "example.com/img//logo.svg", 204},
		{"check", "example.com/img//logo.svg?size=2", 204},
		{"check", "example.com/img/logo.svg", 204},
		{"check", "example.com./img/logo.svg", 400},
	} {
		request(t, adminAPI, f.admin.URL, "POST", "/v1/allowlist/"+tc.action, common.LinkRequest{Link: tc.raw}, tc.status)
	}
	j := terminal(
		t,
		f,
		create(
			t,
			f,
			"example.com/path",
		).Uuid,
	)
	if j.Result == nil {
		t.Fatal(j)
	}

	request(
		t,
		adminAPI, f.admin.URL,
		"POST",
		"/v1/denylist/deny-and-purge",
		api.DenyAndPurgePrefixJSONRequestBody{Link: "example.com/path"},
		202,
	)
	request(
		t,
		publicAPI, f.public.URL,
		"POST",
		"/v1/capture",
		api.CreateCaptureJSONRequestBody{Link: "example.com/path/child"},
		403,
	)
	request(
		t,
		adminAPI, f.admin.URL,
		"POST",
		"/v1/denylist/check",
		api.CheckDenylistJSONRequestBody{Link: "example.com/pathology"},
		204,
	)
	request(
		t,
		adminAPI, f.admin.URL,
		"POST",
		"/v1/allowlist/add",
		api.AddAllowlistPrefixJSONRequestBody{Link: "example.com/path/allowed"},
		204,
	)
	request(
		t,
		adminAPI, f.admin.URL,
		"POST",
		"/v1/allowlist/check",
		api.CheckAllowlistJSONRequestBody{Link: "example.com/path/allowed"},
		204,
	)

	if j := terminal(
		t,
		f,
		create(
			t,
			f,
			"example.com/path/allowed",
		).Uuid,
	); j.Status != "succeeded" {
		t.Fatal(j)
	}

	until := time.Now().Add(3 * time.Second)

	for time.Now().Before(until) {
		c, e := f.db.ByID(t.Context(), j.Result.ID)
		if e != nil {
			t.Fatal(e)
		}

		if c == nil {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("purge did not finish")
}

func TestDeduplication(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	first := terminal(
		t,
		f,
		create(
			t,
			f,
			"example.com/news//",
		).Uuid,
	)

	if _, e := f.db.Shared.Exec(
		t.Context(),
		"update crawl_job set created_at=created_at-interval '2 minutes'",
	); e != nil {
		t.Fatal(e)
	}

	second := terminal(
		t,
		f,
		create(
			t,
			f,
			"example.com/news/",
		).Uuid,
	)
	if first.Result == nil || second.Result == nil ||
		first.Result.ID != second.Result.ID {
		t.Fatalf(
			"%+v %+v",
			first,
			second,
		)
	}

	// A rate-limited submission reads the latest job by link. Its reused
	// capture has a different UUID and predates that job.
	again := create(t, f, "example.com/news/")
	if again.Uuid != second.ID || again.Result == nil || again.Result.Uuid != first.Result.ID ||
		again.ResultCreatedAt == nil || !again.ResultCreatedAt.Equal(first.Result.CreatedAt) ||
		!again.Result.CreatedAt.Equal(first.Result.CreatedAt) {
		t.Fatalf("latest job lost its capture: %+v", again)
	}

	if f.objects.count() != 1 {
		t.Fatal("dedup uploaded another archive")
	}
}

func gateDatabase(t *testing.T, dsn *string) *testsupport.Gate {
	t.Helper()
	upstream, err := url.Parse(*dsn)
	if err != nil {
		t.Fatal(err)
	}

	gate, err := testsupport.NewGate(t.Context(), upstream.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gate.Close)

	upstream.Host = gate.Address()
	*dsn = upstream.String()
	return gate
}

func TestJobDeadlineDuringCaptureInsert(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, c := database(t)
	c.Crawler.RunTimeout = time.Second
	c.Crawler.Overhead = time.Second
	f := newFixtureWithStore(t, db, c, nil)

	// Allow the deduplication lookup and upload, then hold the metadata
	// insert until the original job deadline has passed.
	tx, err := db.Capture.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "lock table capture in share mode"); err != nil {
		t.Fatal(err)
	}
	job := create(t, f, "example.com/slow-insert")
	waitForBlockedSession(t, db, tx.Conn().PgConn().PID())
	if f.objects.count() != 1 {
		t.Fatal("expected an uploaded archive before the metadata write")
	}
	deadline := job.CreatedAt.Add(c.Crawler.JobTimeout())
	time.Sleep(time.Until(deadline.Add(100 * time.Millisecond)))
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	done := terminal(t, f, job.Uuid)
	f.svc.Stop() // Wait for cleanup after the publication check.
	if !done.Deadline.Equal(deadline) || done.Status != "failed" ||
		done.Error == nil || done.Error.Error.Message != "capture timed out" {
		t.Fatalf("capture insert past deadline: %+v", done)
	}
	stored, err := db.ByID(ctx, job.Uuid)
	if err != nil || stored != nil || f.objects.count() != 0 {
		t.Fatalf("timed out capture: stored=%v objects=%d err=%v", stored, f.objects.count(), err)
	}
}

func TestCaptureInsertLostReply(t *testing.T) {
	t.Run("committed", func(t *testing.T) {
		testCaptureInsertLostReply(t, false)
	})
	t.Run("verification unavailable", func(t *testing.T) {
		testCaptureInsertLostReply(t, true)
	})
}

func testCaptureInsertLostReply(t *testing.T, unavailable bool) {
	t.Parallel()
	db, c := database(t)
	c.LinkRatelimit = 0
	gate := gateDatabase(t, &c.PG.CaptureDSN)
	writer := openTestStore(t, c)
	f := newFixtureWithStore(t, writer, c, nil)

	const key = "example.com/lost-reply"

	// Read the committed row through a separate pool while the COMMIT reply
	// is in transit. Drop only the connection that sent COMMIT.
	gate.Delay(0, 250*time.Millisecond)
	job := create(t, f, key)

	var stored *store.Capture
	for until := time.Now().Add(10 * time.Second); time.Now().Before(until); {
		var err error
		stored, err = db.ByID(t.Context(), job.Uuid)
		if err != nil {
			t.Fatal(err)
		}
		if stored != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if stored == nil {
		t.Fatal("capture insert did not commit")
	}
	gate.Refuse(unavailable)
	gate.Disconnect()
	gate.Delay(0, 0)

	first := terminal(t, f, job.Uuid)
	if unavailable {
		if first.Status != "failed" || first.Result != nil {
			t.Fatalf("unverified capture reported as published: %+v", first)
		}
		gate.Refuse(false)
	} else if first.Result == nil || first.Result.ID != stored.ID ||
		!first.Result.CreatedAt.Equal(stored.CreatedAt) {
		t.Fatalf("committed capture not recovered: %+v", first)
	}

	if f.objects.count() != 1 {
		t.Fatal("committed archive deleted after lost reply")
	}

	second := terminal(t, f, create(t, f, key).Uuid)
	if second.ID == first.ID || second.Result == nil || second.Result.ID != stored.ID || f.objects.count() != 1 {
		t.Fatalf("deduplication after lost reply: job=%+v, objects=%d", second, f.objects.count())
	}
}

func TestPaginationRoundTrip(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	// One link per prefix page exercises continuation within a link and across links.
	f.svc.Config.Captures.LinksPerPageMax = 1

	for _, path := range []string{
		"a",
		"b",
		"c",
	} {
		for range 5 {
			l, _ := link.Parse("example.com/" + path)

			if _, e := f.db.Insert(
				t.Context(),
				uuid.New(),
				l,
				make([]byte, 32),
				l.URL(true),
				f.svc.Config.AllowlistOnly,
			); e != nil {
				t.Fatal(e)
			}
		}
	}

	// The first link spans several pages at one timestamp. Only the UUID
	// can distinguish its captures when moving in either direction.
	if _, err := f.db.Capture.Exec(t.Context(), "update capture set created_at = now() where link = 'example.com/a'"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, endpoint string
		want           int
	}{
		{"link", "/v1/capture?link=example.com/a", 5},
		{"prefix", "/v1/capture/prefix?prefix=example.com", 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := tc.name == "prefix"
			page := func(token string) ([]uuid.UUID, *string, *string) {
				t.Helper()
				path := tc.endpoint + "&page_token=" + url.QueryEscape(token)
				var ids []uuid.UUID
				if prefix {
					p := getPublic[api.PagedFindCapturesByPrefixResponse](t, f.public.URL, path)
					for _, item := range p.Items {
						ids = append(ids, item.Uuid)
					}
					return ids, p.PreviousPageToken, p.NextPageToken
				}
				p := getPublic[api.PagedFindCapturesByLinkResponse](t, f.public.URL, path)
				for _, item := range p.Items {
					ids = append(ids, item.Uuid)
				}
				return ids, p.PreviousPageToken, p.NextPageToken
			}

			var previous []uuid.UUID
			token := ""
			seen := map[uuid.UUID]bool{}
			for range 12 {
				ids, prev, next := page(token)
				if !prefix && !slices.IsSortedFunc(slices.Concat(previous, ids), uuid.UUID.Compare) {
					t.Fatalf("out-of-order UUIDs at equal timestamps: %v then %v", previous, ids)
				}
				for _, id := range ids {
					if seen[id] {
						t.Fatal("duplicate across pages")
					}
					seen[id] = true
				}

				// Prefix cursors summarize earlier links from their newest captures.
				// They do not remember a short final page from the preceding link.
				if previous != nil && (!prefix || len(previous) == 2) {
					if prev == nil {
						t.Fatal("missing previous page token")
					}
					back, _, _ := page(*prev)
					if !slices.Equal(back, previous) {
						t.Fatalf("reverse page %v, want %v", back, previous)
					}
				}
				if next == nil {
					if len(seen) != tc.want {
						t.Fatalf("saw %d captures, want %d", len(seen), tc.want)
					}
					return
				}
				previous, token = ids, *next
			}
			t.Fatal("pagination loop")
		})
	}
}

func TestDatabaseFaultRecovery(t *testing.T) {
	t.Parallel()
	_, c := database(t)
	gate := gateDatabase(t, &c.PG.CaptureDSN)
	faulted := openTestStore(t, c)
	gate.Delay(time.Second, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	l := mustLink(t, "example.com")
	started := time.Now()
	_, e := faulted.LinkPage(
		ctx,
		l,
		"",
		2,
	)
	if e == nil || time.Since(started) > time.Second {
		t.Fatalf("query ignored deadline: %v", e)
	}

	gate.Delay(0, 0)
	gate.Disconnect()
	until := time.Now().Add(3 * time.Second)

	for time.Now().Before(until) {
		if _, e = faulted.LinkPage(
			t.Context(),
			l,
			"",
			2,
		); e == nil {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatal(e)
}
