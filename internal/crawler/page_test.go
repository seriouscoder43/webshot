package crawler

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/chromedp/cdproto/runtime"
)

func TestPageQuietWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		load := pageLoad{world: 7}
		report := func(world runtime.ExecutionContextID, payload string) {
			t.Helper()
			if err := load.progress(runtime.EventBindingCalled{
				Name: "webshotProgress", ExecutionContextID: world, Payload: payload,
			}); err != nil {
				t.Fatal(err)
			}
		}
		report(6, "scrolled")
		if load.scrolled {
			t.Fatal("accepted progress from another document")
		}
		report(7, "scrolled")
		if load.ready(0) != nil {
			t.Fatal("ready before the main body")
		}
		load.mainReady = true
		if load.ready(0) == nil {
			t.Fatal("no quiet window after scrolling")
		}
		time.Sleep(quietWindow / 2)
		if load.ready(1) != nil {
			t.Fatal("still counting quiet time with an outstanding request")
		}
		time.Sleep(4 * time.Second)
		load.ready(0)
		time.Sleep(quietWindow / 2)
		report(7, "change")
		start := time.Now()
		ready := load.ready(0)
		time.Sleep(quietWindow / 2)
		report(6, "change")
		if load.ready(0) != ready {
			t.Fatal("unrelated event restarted the quiet window")
		}
		<-ready
		if elapsed := time.Since(start); elapsed != quietWindow {
			t.Fatalf("ready %s after the last change, want %s", elapsed, quietWindow)
		}
	})
}
