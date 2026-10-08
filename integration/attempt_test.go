//go:build integration

package integration

import (
	"sync"
	"testing"
	"time"
)

func TestGlobalCaptureReservations(t *testing.T) {
	db, _ := database(t)

	for range 8 {
		if _, _, err := db.CreateJob(t.Context(), "example.com", 0); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup

	for range 16 {
		wg.Go(func() {
			if _, err := db.Claim(t.Context(), 2, time.Minute); err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()
	ids, err := db.Active(t.Context())
	if err != nil || len(ids) != 2 {
		t.Fatalf("reservations: %v %v", ids, err)
	}

	for _, id := range ids {
		if err := db.Finish(t.Context(), id, nil, "crawler_failed", "test"); err != nil {
			t.Fatal(err)
		}
	}

	if j, err := db.Claim(t.Context(), 2, time.Minute); err != nil || j != nil {
		t.Fatalf(
			"terminal job released unconfirmed process: %v %v",
			j,
			err,
		)
	}

	if err := db.Release(t.Context(), ids[0]); err != nil {
		t.Fatal(err)
	}

	if j, err := db.Claim(t.Context(), 2, time.Minute); err != nil || j == nil {
		t.Fatalf(
			"confirmed termination did not release capacity: %v %v",
			j,
			err,
		)
	}
}
