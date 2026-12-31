//go:build integration

package integration

import (
	"crypto/sha256"
	"math/rand/v2"
	"net/url"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/api"
	"github.com/seriouscoder43/webshot/internal/api/common"
)

// Repeated characters can compress enough to fit even in the old link index.
func urlPart(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	r := rand.New(rand.NewPCG(1234, 5678))
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.IntN(len(alphabet))]
	}
	return string(b)
}

func TestLongCaptureLinks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, nil)
	const base = "https://example.com/"
	const limit = 32768
	longest := base + urlPart(limit-len(base))
	deep := base + strings.Repeat("x/", (limit-len(base))/2)
	for _, raw := range []string{
		longest[:2658],
		longest[:3521],
		longest,
		base + "?q=" + urlPart(limit-len(base)-3),
		deep,
	} {
		l := mustLink(t, raw)
		j := create(t, f, raw)
		done := terminal(t, f, j.Uuid)
		if done.Status != "succeeded" || done.Result == nil || done.Link != l.Key {
			t.Fatalf("%d-byte job: %s, %+v", len(raw), done.Status, done.Error)
		}
		if again := create(t, f, raw); again.Uuid != j.Uuid {
			t.Fatalf("%d-byte link was queued twice", len(raw))
		}
		sum := sha256.Sum256([]byte(l.Key))
		c, err := f.db.ByHash(ctx, l, sum[:])
		if err != nil || c == nil || c.ID != done.Result.ID {
			t.Fatalf("%d-byte content lookup: %v", len(raw), err)
		}
		stored, err := f.db.ByID(ctx, c.ID)
		if err != nil || stored == nil || stored.Link != l.Key || stored.ReplayURL != raw {
			t.Fatalf("%d-byte capture did not round trip: %v", len(raw), err)
		}
		page := getPublic[api.PagedFindCapturesByLinkResponse](t, f.public.URL, "/v1/capture?link="+url.QueryEscape(raw))
		if len(page.Items) != 1 || page.Items[0].Uuid != c.ID {
			t.Fatalf("%d-byte exact search: %+v", len(raw), page)
		}
	}

	request(t, publicAPI, f.public.URL, "POST", "/v1/capture", api.CreateCaptureJSONRequestBody{Link: longest + "a"}, 400)
	for _, raw := range []string{longest, deep} {
		body := common.LinkRequest{Link: raw}
		request(t, adminAPI, f.admin.URL, "POST", "/v1/allowlist/add", body, 204)
		request(t, adminAPI, f.admin.URL, "POST", "/v1/allowlist/check", body, 204)
		request(t, adminAPI, f.admin.URL, "POST", "/v1/allowlist/remove", body, 204)
		request(t, adminAPI, f.admin.URL, "POST", "/v1/denylist/deny-and-purge", body, 202)
		request(t, publicAPI, f.public.URL, "POST", "/v1/capture", body, 403)
	}
	waitForPurge(t, f.db)
	if got := f.objects.count(); got != 3 {
		t.Errorf("after purging two long links, got %d archives, want 3", got)
	}
}

func TestLongLinkPagination(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _ := database(t)
	base := "example.com/" + urlPart(4000)
	prefix := mustLink(t, base+"a")
	// The whole set shares one indexed URI. The two outside the search
	// prefix must be filtered out before counting the page size.
	suffixes := []string{"a", "a/", "a/?", "a?", "a?q=1", "a?q=2"}
	ids := make(map[string]uuid.UUID)
	hash := make([]byte, 32)
	for _, suffix := range append([]string{"0", "b"}, suffixes...) {
		l := mustLink(t, base+suffix)
		ids[suffix] = uuid.New()
		if _, err := db.Insert(ctx, ids[suffix], l, hash, l.URL(true), false); err != nil {
			t.Fatal(err)
		}
	}
	var token string
	for i, suffix := range suffixes {
		l := mustLink(t, base+suffix)
		c, err := db.ByHash(ctx, l, hash)
		if err != nil || c == nil || c.ID != ids[suffix] {
			t.Fatalf("content lookup for %q: %v", suffix, err)
		}
		page, err := db.PrefixPage(ctx, prefix, token, 1, 1)
		if err != nil || len(page.Items) != 1 || page.Items[0].Link != l.Key || page.Items[0].ID != c.ID {
			t.Fatalf("page %d: %v", i, err)
		}
		if i > 0 {
			back, err := db.PrefixPage(ctx, prefix, page.Previous, 1, 1)
			if err != nil || len(back.Items) != 1 || back.Items[0].ID != ids[suffixes[i-1]] {
				t.Fatalf("previous page from %d: %v", i, err)
			}
		}
		token = page.Next
	}
	if token != "" {
		t.Fatal("unexpected continuation past the last matching link")
	}
}

func TestConcurrentLongRules(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _ := database(t)
	base := "example.com/" + urlPart(4000)
	var writes sync.WaitGroup
	for _, suffix := range []string{"a", "b"} {
		l := mustLink(t, base+suffix)
		for range 6 {
			writes.Go(func() {
				if err := db.AddPrefix(ctx, l, true); err != nil {
					t.Error(err)
				}
				if err := db.RequestPurge(ctx, l); err != nil {
					t.Error(err)
				}
			})
		}
	}
	writes.Wait()
	for _, table := range []string{"host_allowlist", "host_denylist", "purge_request"} {
		var count int
		err := db.Shared.QueryRow(ctx, "select count(*) from "+table).Scan(&count)
		if err != nil || count != 2 {
			t.Errorf("%s has %d rows, want two: %v", table, count, err)
		}
	}
}
