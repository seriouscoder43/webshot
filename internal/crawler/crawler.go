package crawler

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"
	"uuid"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/browser"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel/trace"
)

const (
	cdpHandshakeTimeout = 10 * time.Second
	cdpCommandTimeout   = 10 * time.Second
)

type Runner struct {
	ProxyURL, Token, CAFile string
	Tracer                  trace.Tracer
	Config                  config.Config
	Policy                  Policy
}

type collection struct {
	*Runner
	startups []capture.BrowserStartup
}

type navigationError struct {
	detail     string
	noResponse bool
}

func (e *navigationError) Error() string {
	return "navigation: " + e.detail
}

func (e *navigationError) Unwrap() error {
	return &capture.Failure{Code: "navigation_failed", Detail: e.Error()}
}

// Collect runs in captured. egressd and Kubernetes independently enforce
// network policy and resource limits even if captured is compromised.
func (r *Runner) Collect(
	ctx context.Context,
	l link.Link,
) (capture.Result, error) {
	run := collection{Runner: r}
	exchange, err := run.attempt(ctx, l.URL(true))
	var nav *navigationError
	// Retry over HTTP only for navigation failures marked as having no usable
	// response. Both browser runs share the attempt deadline.
	if !r.Config.HTTPSOnly && errors.As(err, &nav) && nav.noResponse {
		exchange, err = run.attempt(ctx, l.URL(false))
	}

	return capture.Result{Exchange: exchange, Startups: run.startups}, err
}

func (r *collection) attempt(
	parent context.Context,
	seed string,
) (archive.Exchange, error) {
	c := r.Config
	ctx, cancel := context.WithTimeout(parent, c.Crawler.RunTimeout)
	defer cancel()

	dir, err := os.MkdirTemp(c.StateDir, "browser-")
	if err != nil {
		return archive.Exchange{}, err
	}

	defer os.RemoveAll(dir)

	b, err := browser.Start(ctx, c, dir, r.ProxyURL, r.CAFile)
	if err != nil {
		if ctx.Err() != nil {
			return archive.Exchange{}, ctx.Err()
		}

		if code, _ := capture.PublicFailure(err); code == "crawler_failed" {
			err = &capture.Failure{Code: "browser_start_failed", Cause: err}
		}

		return archive.Exchange{}, err
	}

	defer b.Close()

	client, err := dialCDPTCP(
		ctx,
		b.Websocket,
		c.Crawler.SizeLimitBytes*2+65536,
		cdpHandshakeTimeout,
	)
	if err != nil {
		if code, _ := capture.PublicFailure(err); code != "crawler_failed" {
			return archive.Exchange{}, err
		}

		return archive.Exchange{}, &capture.Failure{Code: "browser_disconnected", Cause: err}
	}

	defer client.Close()

	return r.collect(
		ctx,
		client,
		&proxy{
			config: c,
			policy: r.Policy,
		},
		seed,
		b.Startup,
	)
}

func responseHeaders(h network.Headers) map[string]string {
	out := map[string]string{}

	for k, v := range h {
		out[strings.ToLower(k)] = fmt.Sprint(v)
	}

	return out
}

func (r *Runner) applyResponse(s *requestState, v *network.Response) {
	s.received = true
	s.response.Status = int64(v.Status)
	s.response.StatusText = v.StatusText
	s.response.Headers = responseHeaders(v.Headers)

	if loc := s.response.Headers["location"]; loc != "" {
		canonical := loc
		u, e := url.Parse(canonical)
		base, be := url.Parse(s.response.URL)
		if e == nil && be == nil && u.Scheme == base.Scheme && u.Host == base.Host {
			canonical = u.RequestURI()
		}

		s.response.Headers["location"] = canonical
	}
}

// collect joins CDP events into a main response, its redirect chain, and the
// captured subresources. The event loop owns all in-progress request state.
func (r *collection) collect(
	ctx context.Context,
	client *cdpClient,
	p *proxy,
	seed string,
	startup browser.Startup,
) (out archive.Exchange, err error) {
	ctx, span := r.Tracer.Start(ctx, "browser.collect")
	defer func() {
		telemetry.End(span, err)
	}()

	out = archive.Exchange{
		SeedURL: seed,
		PageID:  uuid.New().String(),
	}
	root := cdp.WithExecutor(ctx, session{client: client})
	id, err := target.CreateTarget("about:blank").Do(root)
	if err != nil {
		return out, err
	}

	sessionID, err := target.AttachToTarget(id).WithFlatten(true).Do(root)
	if err != nil {
		return out, err
	}

	mainSession := string(sessionID)
	command := func(sid string) (context.Context, context.CancelFunc) {
		timeout, cancel := context.WithTimeout(
			ctx,
			cdpCommandTimeout,
		)

		return cdp.WithExecutor(
			timeout,
			session{
				client: client,
				id:     sid,
			},
		), cancel
	}
	requests := newRequestTracker()
	// Install interception before resuming auto-attached targets so their
	// first requests can be captured too.
	initialize := func(sid string) error {
		c, cancel := command(sid)
		defer cancel()

		if err := network.Enable().WithMaxTotalBufferSize(
			r.Config.Crawler.SizeLimitBytes * 2,
		).
			WithMaxResourceBufferSize(
				r.Config.Crawler.SizeLimitBytes,
			).
			Do(
				c,
			); err != nil {
			return err
		}

		if err := network.SetCacheDisabled(true).Do(c); err != nil {
			return err
		}

		if err := network.SetBypassServiceWorker(true).Do(c); err != nil {
			return err
		}

		if requests.fetchSession(sid) == sid {
			patterns := []*fetch.RequestPattern{
				{RequestStage: fetch.RequestStageRequest},
				{RequestStage: fetch.RequestStageResponse},
			}
			if err := fetch.Enable().WithHandleAuthRequests(true).WithPatterns(patterns).Do(c); err != nil {
				return err
			}
		}

		if err := target.SetAutoAttach(true, true).WithFlatten(true).Do(c); err != nil {
			return err
		}

		return runtime.RunIfWaitingForDebugger().Do(c)
	}

	if err = initialize(mainSession); err != nil {
		return out, err
	}

	mainCtx := cdp.WithExecutor(
		ctx,
		session{
			client: client,
			id:     mainSession,
		},
	)

	if err = page.Enable().Do(mainCtx); err != nil {
		return out, err
	}
	if err = page.SetLifecycleEventsEnabled(true).Do(mainCtx); err != nil {
		return out, err
	}
	if err = runtime.Enable().Do(mainCtx); err != nil {
		return out, err
	}
	if err = runtime.AddBinding("webshotProgress").WithExecutionContextName("webshot").Do(mainCtx); err != nil {
		return out, err
	}

	tree, err := page.GetFrameTree().Do(mainCtx)
	if err != nil {
		return out, err
	}

	frame := tree.Frame.ID
	navigate := make(chan error, 1)
	r.startups = append(r.startups, startup.Durations(time.Now()))
	// Navigation can wait on requests paused by Fetch. Keep draining events
	// while waiting for the command reply.
	go func() {
		_, _, errorText, _, err := page.Navigate(seed).Do(mainCtx)
		if err == nil && errorText != "" {
			err = &navigationError{
				errorText,
				true,
			}
		}

		navigate <- err
	}()
	// Fetch can pause a request before Network announces it. Keep the
	// approved URL until then. An empty target denotes a blocked request.
	pendingTargets := map[requestKey]string{}
	var load pageLoad
	var totalBody int64

	for {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-client.done:
			if ctx.Err() != nil {
				return out, ctx.Err()
			}

			return out, client.failure()
		case err := <-navigate:
			if err != nil {
				return out, err
			}
			navigate = nil
		case <-load.ready(requests.pending):
			// A paused request may already be queued behind a command reply.
			if navigate != nil || len(client.events) != 0 {
				load.quiet = nil
				continue
			}
			if out.Main.Status == 502 {
				return out, &navigationError{"HTTP 502", true}
			}
			if out.Main.Status >= 400 {
				return out, &navigationError{fmt.Sprintf("HTTP %d", out.Main.Status), false}
			}
			title, exception, err := runtime.Evaluate("document.title").WithContextID(load.world).WithReturnByValue(true).Do(mainCtx)
			if err != nil {
				return out, err
			}
			if exception != nil || title == nil {
				return out, fmt.Errorf("read page title failed")
			}
			if err := json.Unmarshal(title.Value, &out.Title); err != nil {
				return out, err
			}
			for _, q := range requests.active {
				if !q.main && q.received && q.bodyReady {
					out.Resources = append(out.Resources, q.response)
				}
			}
			return out, nil
		case m := <-client.events:
			eventCtx, cancel := command(m.Session)
			owner := requests.fetchSession(m.Session)
			err := func() error {
				switch m.Method {
				case "Target.attachedToTarget":
					var e target.EventAttachedToTarget
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					sid := string(e.SessionID)
					if sid == mainSession {
						return nil
					}
					requests.attach(m.Session, sid, e.TargetInfo)
					return initialize(sid)
				case "Target.detachedFromTarget":
					var e target.EventDetachedFromTarget
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					requests.detach(string(e.SessionID), &out)
				case "Fetch.authRequired":
					var e fetch.EventAuthRequired
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					response := &fetch.AuthChallengeResponse{
						Response: fetch.AuthChallengeResponseResponseDefault,
					}
					// Send the attempt token only in response to a proxy authentication challenge.
					if e.AuthChallenge.Source == fetch.AuthChallengeSourceProxy {
						response.Response = fetch.AuthChallengeResponseResponseProvideCredentials
						response.Username = r.Token
						response.Password = "x"
					}
					return fetch.ContinueWithAuth(e.RequestID, response).Do(eventCtx)
				case "Fetch.requestPaused":
					var e fetch.EventRequestPaused
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					if len(e.Request.URL) > r.Config.URLBytesMax {
						return &capture.Failure{Code: "url_limit"}
					}
					if e.ResponseErrorReason != "" {
						// This is a response-stage pause. Preserve the network error.
						return fetch.ContinueRequest(e.RequestID).Do(eventCtx)
					}
					if e.ResponseStatusCode != 0 {
						key := requestKey{m.Session, e.NetworkID}
						q := requests.active[key]
						if q != nil && (e.ResponseStatusCode < 300 || e.ResponseStatusCode >= 400) {
							// Fetch.getResponseBody waits for EOF. Event streams can
							// remain open for the entire lifetime of the document.
							if !q.main && eventStream(e) {
								requests.take(key)
								return fetch.ContinueRequest(e.RequestID).Do(eventCtx)
							}
							var body []byte

							// Read the body while Fetch still has the response paused.
							if q.response.Method != "HEAD" && e.ResponseStatusCode != 204 {
								var err error
								body, err = fetch.GetResponseBody(e.RequestID).Do(eventCtx)
								if err != nil {
									return err
								}

								totalBody += int64(len(body))
								if totalBody > r.Config.Crawler.SizeLimitBytes {
									return capture.ErrSizeLimit
								}
							}

							q.response.Body = body
							q.bodyReady = true
							q.received = true
							q.response.Status = e.ResponseStatusCode
							q.response.StatusText = e.ResponseStatusText
							q.response.Headers = make(map[string]string, len(e.ResponseHeaders))

							for _, h := range e.ResponseHeaders {
								q.response.Headers[strings.ToLower(h.Name)] = h.Value
							}
							// Fetch has the whole body even if the page never reads
							// its response stream. Keep the entry for late Network
							// metadata without waiting for loadingFinished.
							requests.stopWaiting(q)
							if q.poll != "" {
								requests.polled[q.poll] = true
							}
						}

						return fetch.ContinueRequest(e.RequestID).Do(eventCtx)
					}

					targetURL, rejection, lookupErr := p.check(eventCtx, e.Request.URL)

					// Even a timed-out lookup needs a reply to resume Chromium.
					replyCtx, cancelReply := command(m.Session)
					defer cancelReply()

					if lookupErr == nil && rejection == nil {
						resume := fetch.ContinueRequest(e.RequestID).WithInterceptResponse(true)
						if targetURL != e.Request.URL {
							// Chromium reports the original URL in response events
							// even when Fetch overrides the destination.
							key := requestKey{m.Session, e.NetworkID}
							if q := requests.active[key]; q != nil && q.response.URL == e.Request.URL {
								q.response.URL = targetURL
							} else if e.NetworkID != "" {
								pendingTargets[key] = targetURL
							}
							resume = resume.WithURL(targetURL)
						}
						return resume.Do(replyCtx)
					}

					// Ignore Network events for requests that never reached the site.
					if e.NetworkID != "" {
						key := requestKey{m.Session, e.NetworkID}
						pendingTargets[key] = ""
						requests.take(key)
					}

					main := e.FrameID == frame && e.ResourceType == network.ResourceTypeDocument
					if lookupErr != nil {
						if err := fetch.FailRequest(
							e.RequestID,
							network.ErrorReasonFailed,
						).Do(replyCtx); err != nil {
							return err
						}

						if main {
							return fmt.Errorf("main document policy: %w", lookupErr)
						}

						slog.WarnContext(ctx, "subresource policy lookup failed", "error", lookupErr)
						return nil
					}

					// At request stage an omitted body gives Chromium an empty 403.
					if err := fetch.FulfillRequest(e.RequestID, 403).Do(replyCtx); err != nil {
						return err
					}

					if main {
						return fmt.Errorf("main document policy: %w", rejection)
					}

					return nil
				case "Page.lifecycleEvent":
					var e page.EventLifecycleEvent
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					// Enabling lifecycle events replays milestones for about:blank.
					if m.Session == mainSession && e.FrameID == frame && e.Name == "load" &&
						load.loader != "" && e.LoaderID == load.loader && load.world == 0 {
						return load.scroll(eventCtx, frame)
					}
				case "Runtime.bindingCalled":
					var e runtime.EventBindingCalled
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					if m.Session == mainSession {
						return load.progress(e)
					}
				case "Network.requestWillBeSent":
					var e network.EventRequestWillBeSent
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					// Inline data is already preserved in its containing resource and
					// does not pass through Fetch response interception.
					if strings.HasPrefix(e.Request.URL, "data:") {
						return nil
					}
					key := requestKey{owner, e.RequestID}
					requestURL := e.Request.URL
					if target, ok := pendingTargets[key]; ok {
						delete(pendingTargets, key)
						if target == "" {
							return nil
						}
						requestURL = target
					}
					if len(e.Request.URL) > r.Config.URLBytesMax {
						return &capture.Failure{Code: "url_limit"}
					}
					// Chromium reuses the request ID across a redirect. Save the
					// previous response before replacing its state with the next hop.
					if prev := requests.take(key); prev != nil && e.RedirectResponse != nil {
						r.applyResponse(prev, e.RedirectResponse)

						if prev.main {
							out.Redirects = append(out.Redirects, prev.response)
						} else {
							out.Resources = append(out.Resources, prev.response)
						}
					}
					at := time.Now().UTC()
					if e.WallTime != nil {
						at = time.Time(*e.WallTime)
					}
					q := &requestState{
						networkSession: m.Session,
						frame:          e.FrameID,
						main:           m.Session == mainSession && e.FrameID == frame && e.Type == network.ResourceTypeDocument,
						response: archive.Response{
							URL:          requestURL,
							Method:       e.Request.Method,
							Time:         at,
							ResourceType: string(e.Type),
						},
					}
					if q.main {
						load = pageLoad{loader: e.LoaderID}
					}
					requests.start(key, q, &e)
				case "Network.responseReceived":
					var e network.EventResponseReceived
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					if q := requests.active[requestKey{owner, e.RequestID}]; q != nil {
						r.applyResponse(q, e.Response)
					}
				case "Network.loadingFinished":
					var e network.EventLoadingFinished
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					key := requestKey{owner, e.RequestID}
					q := requests.take(key)
					if q == nil || !q.received {
						return nil
					}
					// CDP reports encoded bytes per response here. The Fetch
					// handler counts decoded bodies against an aggregate limit.
					if e.EncodedDataLength > float64(r.Config.Crawler.SizeLimitBytes) {
						return capture.ErrSizeLimit
					}
					if !q.bodyReady {
						return &capture.Failure{
							Code:  "body_missing",
							Cause: fmt.Errorf("response body not captured: %s", q.response.URL),
						}
					}
					if q.main {
						out.Main = q.response
						load.mainReady = true
					} else {
						out.Resources = append(out.Resources, q.response)
					}
				case "Network.loadingFailed":
					var e network.EventLoadingFailed
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					key := requestKey{owner, e.RequestID}
					q := requests.take(key)
					if q != nil {
						slog.WarnContext(
							ctx,
							"browser request failed",
							"resource_type",
							q.response.ResourceType,
							"main_document",
							q.main,
							"error",
							e.ErrorText,
							"blocked_reason",
							e.BlockedReason,
							"canceled",
							e.Canceled,
						)
					}
					if q != nil && q.main {
						return &navigationError{
							e.ErrorText,
							!q.received,
						}
					}
					if q != nil && q.received && q.bodyReady {
						out.Resources = append(out.Resources, q.response)
					}
				}

				return nil
			}()
			cancel()
			if err != nil {
				return out, err
			}
		}
	}
}
