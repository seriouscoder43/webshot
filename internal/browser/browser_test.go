package browser

import (
	"testing"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
)

func TestStartupDurations(t *testing.T) {
	start := time.Now()
	s := Startup{
		start:         start,
		endpointReady: start.Add(700 * time.Millisecond),
	}
	got := s.Durations(start.Add(810 * time.Millisecond))
	want := capture.BrowserStartup{Chromium: .7, Devtools: .11}
	if got != want {
		t.Fatalf("startup durations %+v, want %+v", got, want)
	}
}
