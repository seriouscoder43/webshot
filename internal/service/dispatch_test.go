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
	for range 2 * dispatchBatchSize {
		active = append(active, store.Reservation{Status: "running"})
	}
	check := func(waiting int64, wantLimit, wantAvailable int) {
		t.Helper()
		limit, available := podCapacity(active, waiting)
		if limit != wantLimit || available != wantAvailable {
			t.Fatalf("limit %d, available %d, want %d and %d", limit, available, wantLimit, wantAvailable)
		}
	}
	check(0, dispatchBatchSize, dispatchBatchSize)
	check(1, 0, 0)
	check(0, dispatchBatchSize, dispatchBatchSize)

	active = append(active,
		store.Reservation{Status: "pending", PodUID: "pod"},
		store.Reservation{Status: "pending", CreationRequested: true},
		store.Reservation{Status: "pending", Replacing: true},
	)
	check(0, dispatchBatchSize, dispatchBatchSize-3)
	for range dispatchBatchSize + 1 {
		active = append(active, store.Reservation{Status: "running", HasResult: true})
	}
	check(0, 0, 0)
	for remaining := 0; remaining <= dispatchBatchSize; remaining++ {
		active = active[:len(active)-1]
		check(0, remaining, max(0, remaining-3))
	}
}
