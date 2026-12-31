package crawler

import (
	"strings"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
	"github.com/seriouscoder43/webshot/internal/archive"
)

// Network IDs are scoped to the session that intercepts the request.
type requestKey struct {
	fetchSession string
	id           network.RequestID
}

// requestState combines Network metadata with the body collected by Fetch.
// bodyReady also covers responses that legitimately have an empty body.
type requestState struct {
	response       archive.Response
	networkSession string
	main           bool
	received       bool
	bodyReady      bool
	frame          cdp.FrameID
	waiting        bool
	poll           string
}

func eventStream(e fetch.EventRequestPaused) bool {
	if e.ResourceType == network.ResourceTypeEventSource {
		return true
	}
	for _, h := range e.ResponseHeaders {
		if strings.EqualFold(h.Name, "Content-Type") {
			kind, _, _ := strings.Cut(h.Value, ";")
			return strings.EqualFold(strings.TrimSpace(kind), "text/event-stream")
		}
	}
	return false
}

// Completed bodies can remain in active for later Network metadata. Only
// requests still waiting for a body contribute to the readiness check.
type requestTracker struct {
	active        map[requestKey]*requestState
	workerParents map[string]string
	polled        map[string]bool
	pending       int
}

func newRequestTracker() *requestTracker {
	return &requestTracker{
		active:        make(map[requestKey]*requestState),
		workerParents: make(map[string]string),
		polled:        make(map[string]bool),
	}
}

// Dedicated workers emit Network events on their own session, while
// Chromium intercepts their requests on the owning page or iframe.
func (t *requestTracker) fetchSession(sid string) string {
	if parent, ok := t.workerParents[sid]; ok {
		return parent
	}
	return sid
}

// The initial script or document starts in the parent session and
// finishes in the newly attached one. It still counts as a single request.
func (t *requestTracker) attach(parent, sid string, info *target.Info) {
	switch info.Type {
	case "worker":
		owner := t.fetchSession(parent)
		t.workerParents[sid] = owner
		if q := t.active[requestKey{owner, network.RequestID(info.TargetID)}]; q != nil {
			q.networkSession = sid
		}
	case "iframe":
		for key, q := range t.active {
			if q.networkSession == parent && !q.main && q.frame == cdp.FrameID(info.TargetID) &&
				q.response.ResourceType == string(network.ResourceTypeDocument) {
				delete(t.active, key)
				q.networkSession = sid
				t.active[requestKey{sid, key.id}] = q
			}
		}
	}
}

func (t *requestTracker) detach(sid string, out *archive.Exchange) {
	delete(t.workerParents, sid)
	for key, q := range t.active {
		if q.networkSession == sid {
			t.take(key)
			if !q.main && q.bodyReady {
				out.Resources = append(out.Resources, q.response)
			}
		}
	}
}

func (t *requestTracker) start(key requestKey, q *requestState, e *network.EventRequestWillBeSent) {
	if q.main {
		clear(t.polled)
	}
	q.waiting = true
	switch e.Type {
	case network.ResourceTypeEventSource, network.ResourceTypeWebSocket, network.ResourceTypePing:
		q.waiting = false
	case network.ResourceTypeFetch, network.ResourceTypeXHR:
		// Record repeated polls but only wait for the first response.
		// Requests with bodies may ask for different data at the same URL.
		if !e.Request.HasPostData {
			q.poll = q.networkSession + ":" + e.Request.Method + ":" + e.Request.URL
			q.waiting = !t.polled[q.poll]
		}
	}
	t.active[key] = q
	if q.waiting {
		t.pending++
	}
}

func (t *requestTracker) stopWaiting(q *requestState) {
	if q.waiting {
		q.waiting = false
		t.pending--
	}
}

func (t *requestTracker) take(key requestKey) *requestState {
	q := t.active[key]
	if q != nil {
		delete(t.active, key)
		t.stopWaiting(q)
	}
	return q
}
