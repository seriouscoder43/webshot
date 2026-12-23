package service

import (
	"testing"

	"github.com/seriouscoder43/webshot/internal/store"
)

func TestPodCapacity(t *testing.T) {
	active := []store.Reservation{
		{Status: "pending"}, // No request yet. Dispatch will count it if admitted.
		{Status: "succeeded", HasResult: true},
		{Status: "failed", HasResult: true},
	}
	for range 2 * maxUnfinishedResults {
		active = append(active, store.Reservation{Status: "running"})
	}
	check := func(waiting int64, wantLimit, wantAvailable int) {
		t.Helper()
		limit, available := podCapacity(active, waiting)
		if limit != wantLimit || available != wantAvailable {
			t.Fatalf("limit %d, available %d, want %d and %d", limit, available, wantLimit, wantAvailable)
		}
	}
	check(0, 1, 1)
	check(1, 0, 0)
	check(0, 1, 1)

	for _, pending := range []store.Reservation{
		{Status: "pending", PodUID: "pod"},
		{Status: "pending", CreationRequested: true},
		{Status: "pending", Replacing: true},
	} {
		active = append(active, pending)
		check(0, 1, 0)
		active = active[:len(active)-1]
	}
	for range maxUnfinishedResults - 1 {
		active = append(active, store.Reservation{Status: "running", HasResult: true})
		check(0, 1, 1)
	}
	active = append(active, store.Reservation{Status: "running", HasResult: true})
	check(0, 0, 0)
	active = active[:len(active)-1]
	check(0, 1, 1)
}
