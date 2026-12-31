package crawler

import (
	"context"
	"fmt"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
)

// Use Chromium's idle interval, but start a fresh observation after scrolling
// and after each burst of work. Chromium's networkIdle only covers the initial load.
const quietWindow = 500 * time.Millisecond

// The binding exists only in our isolated world. Schedule each step in the
// renderer so the collector can keep servicing Fetch pauses between frames.
// Measure the bottom once, before scrolling can extend an infinite feed.
const scrollScript = `(async () => {
    const root = document.scrollingElement;
    const step = Math.max(1, root ? root.clientHeight : window.innerHeight);
    const bottom = root ? Math.max(0, root.scrollHeight - step) : 0;

    for (const img of document.images) {
        // Native lazy images in collapsed sections never intersect the viewport.
        if (img.loading === "lazy") img.loading = "eager";
    }

    for (let top = 0; ; top = Math.min(top + step, bottom)) {
        window.scrollTo({top, behavior: "instant"});
        await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        if (top === bottom) break;
    }

    // Watch structural changes and new resource references. Ignore clocks,
    // style animations and other changes to existing text and attributes.
    let queued = false;
    new MutationObserver(records => {
        if (queued || !records.some(r => r.type === "attributes" ||
            Array.prototype.some.call(r.addedNodes, n => n.nodeType === Node.ELEMENT_NODE))) return;
        queued = true;
        requestAnimationFrame(() => {
            queued = false;
            webshotProgress("change");
        });
    }).observe(document, {subtree: true, childList: true, attributeFilter: ["src", "srcset", "href", "poster"]});
    webshotProgress("scrolled");
})().catch(() => webshotProgress("failed"))`

type pageLoad struct {
	loader    cdp.LoaderID
	world     runtime.ExecutionContextID
	mainReady bool
	scrolled  bool
	quiet     <-chan time.Time
}

func (l *pageLoad) scroll(ctx context.Context, frame cdp.FrameID) error {
	// Chromium can activate its startup tab after we create the capture tab.
	// Hidden tabs suspend animation frames and viewport observers.
	if err := page.BringToFront().Do(ctx); err != nil {
		return err
	}
	world, err := page.CreateIsolatedWorld(frame).WithWorldName("webshot").Do(ctx)
	if err != nil {
		return err
	}
	l.world = world
	_, exception, err := runtime.Evaluate(scrollScript).WithContextID(world).Do(ctx)
	if err != nil {
		return err
	}
	if exception != nil {
		return fmt.Errorf("start scrolling: %s", exception.Text)
	}
	return nil
}

func (l *pageLoad) progress(e runtime.EventBindingCalled) error {
	if l.world == 0 || e.ExecutionContextID != l.world || e.Name != "webshotProgress" {
		return nil
	}
	switch e.Payload {
	case "scrolled":
		l.scrolled = true
	case "change":
		l.quiet = nil
	case "failed":
		return fmt.Errorf("scrolling failed")
	}
	return nil
}

func (l *pageLoad) ready(pending int) <-chan time.Time {
	if !l.mainReady || !l.scrolled || pending != 0 {
		l.quiet = nil
	} else if l.quiet == nil {
		l.quiet = time.After(quietWindow)
	}
	return l.quiet
}
