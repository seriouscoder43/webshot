package crawler

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/sandbox"
	"github.com/seriouscoder43/webshot/internal/service"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel/trace"
)

type Runner struct {
	Tracer trace.Tracer
	Config config.Config
	Policy Policy
}

type navigationError struct {
	detail     string
	noResponse bool
}

func (e *navigationError) Error() string {
	return "navigation: " + e.detail
}

func (r *Runner) Capture(ctx context.Context, l link.Link) (archive.Result, error) {
	result, err := r.attempt(ctx, l.URL(true))
	var nav *navigationError
	if !r.Config.HTTPSOnly && errors.As(err, &nav) && nav.noResponse {
		return r.attempt(ctx, l.URL(false))
	}

	return result, err
}

func copyTrust(source, destination string) error {
	return filepath.WalkDir(
		source,
		func(
			path string,
			d fs.DirEntry,
			err error,
		) error {
			if err != nil {
				return err
			}

			rel, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}

			dst := filepath.Join(destination, rel)
			if d.IsDir() {
				return os.MkdirAll(dst, 0700)
			}

			if !d.Type().IsRegular() {
				return fmt.Errorf("unexpected trust database entry %s", path)
			}

			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			return os.WriteFile(
				dst,
				b,
				0600,
			)
		},
	)
}

func (r *Runner) attempt(parent context.Context, seed string) (result archive.Result, err error) {
	parent, span := r.Tracer.Start(parent, "browser.attempt")
	defer func() {
		telemetry.End(span, err)
	}()
	c := r.Config
	ctx, cancel := context.WithTimeout(
		parent,
		time.Duration(c.CrawlTimeoutSec)*time.Second,
	)
	defer cancel()
	root := filepath.Join(c.StateDir, "browser_runs")
	if err := os.MkdirAll(root, 0700); err != nil {
		return archive.Result{}, err
	}

	dir, err := os.MkdirTemp(root, "run-")
	if err != nil {
		return archive.Result{}, err
	}
	// Retain failed runs for diagnostics; successful runs have their logs in WACZ.
	success := false
	defer func() {
		if success {
			_ = os.RemoveAll(dir)
		}
	}()
	if c.LocalFixtureRewrite {
		for _, dst := range []string{
			filepath.Join(dir, ".pki/nssdb"),
			filepath.Join(dir, "profile/.pki/nssdb"),
		} {
			if err = copyTrust(filepath.Join(c.StateDir, "test_pki/chromium_nssdb"), dst); err != nil {
				return archive.Result{}, err
			}
		}
	}

	runID := uuid.New().String()
	p, err := startProxy(
		ctx,
		c,
		r.Policy,
		filepath.Join(dir, "proxy.sock"),
		runID,
	)
	if err != nil {
		return archive.Result{}, err
	}

	defer p.Close()
	startCtx, startSpan := r.Tracer.Start(ctx, "browser.start")
	browser, err := sandbox.Start(
		startCtx,
		c,
		dir,
	)
	telemetry.End(startSpan, err)
	if err != nil {
		return archive.Result{}, fmt.Errorf("browser start: %w", err)
	}

	defer browser.Close()
	client, err := dialCDP(
		ctx,
		browser.Socket,
		browser.WebsocketPath,
		(c.SizeLimitMiB<<20)*2+65536,
		time.Duration(c.CDPHandshakeSec)*time.Second,
	)
	if err != nil {
		return archive.Result{}, err
	}

	defer client.Close()
	exchange, err := r.collect(
		ctx,
		client,
		p,
		seed,
		runID,
	)
	if err != nil {
		if pe := p.Error(); pe != nil {
			return archive.Result{}, pe
		}

		return archive.Result{}, err
	}

	if c.AssertTextPage && !utf8.Valid(exchange.Main.Body) {
		return archive.Result{}, errors.New("main document is not UTF-8 text")
	}

	logs, _ := os.ReadFile(filepath.Join(dir, "browser.log"))
	_, archiveSpan := r.Tracer.Start(ctx, "archive.build")
	result, err = archive.Build(
		exchange,
		"seed_url="+seed+"\nfinal_url="+exchange.Main.URL+"\n",
		string(logs),
	)
	telemetry.End(archiveSpan, err)
	if err != nil {
		return result, err
	}

	if int64(len(result.WACZ)) > c.SizeLimitMiB<<20 {
		return archive.Result{}, service.ErrSizeLimit
	}

	if p.down.Load() > int64(len(result.WACZ))*c.NetworkRatio {
		return archive.Result{}, service.ErrSizeLimit
	}

	success = true

	return result, nil
}

type requestState struct {
	response  archive.Response
	main      bool
	received  bool
	bodyReady bool
	session   string
	id        network.RequestID
}

func responseHeaders(h network.Headers) map[string]string {
	out := map[string]string{}

	for k, v := range h {
		out[strings.ToLower(k)] = fmt.Sprint(v)
	}

	return out
}

func (r *Runner) capturedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}

	host := u.Hostname()
	if host != "test-target" && host != "asset.test-target" &&
		host != "untrusted.test-target" {
		return raw
	}

	if (u.Scheme == "http" && u.Port() == fmt.Sprint(r.Config.FixtureHTTPPort)) ||
		(u.Scheme == "https" && u.Port() == fmt.Sprint(r.Config.FixtureHTTPSPort)) {
		u.Host = host
	}

	return u.String()
}

func (r *Runner) applyResponse(s *requestState, v *network.Response) {
	s.received = true
	s.response.URL = r.capturedURL(v.URL)
	s.response.Status = int64(v.Status)
	s.response.StatusText = v.StatusText
	s.response.Headers = responseHeaders(v.Headers)
	if loc := s.response.Headers["location"]; loc != "" {
		canonical := r.capturedURL(loc)
		u, e := url.Parse(canonical)
		base, be := url.Parse(s.response.URL)
		if e == nil && be == nil && u.Scheme == base.Scheme && u.Host == base.Host {
			canonical = u.RequestURI()
		}

		s.response.Headers["location"] = canonical
	}
}

func (r *Runner) collect(
	ctx context.Context,
	client *cdpClient,
	p *proxy,
	seed, runID string,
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
			time.Duration(r.Config.CDPCommandSec)*time.Second,
		)

		return cdp.WithExecutor(
			timeout,
			session{
				client: client,
				id:     sid,
			},
		), cancel
	}
	initialize := func(sid string) error {
		c, cancel := command(sid)
		defer cancel()
		if err := network.Enable().WithMaxTotalBufferSize(
			(r.Config.SizeLimitMiB << 20) * 2,
		).
			WithMaxResourceBufferSize(
				r.Config.SizeLimitMiB << 20,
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

		if err := fetch.Enable().WithHandleAuthRequests(true).WithPatterns(
			[]*fetch.RequestPattern{
				{RequestStage: fetch.RequestStageRequest},
				{RequestStage: fetch.RequestStageResponse},
			},
		).
			Do(
				c,
			); err != nil {
			return err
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

	tree, err := page.GetFrameTree().Do(mainCtx)
	if err != nil {
		return out, err
	}

	frame := tree.Frame.ID
	navigate := make(chan error, 1)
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
	requests := map[string]*requestState{}
	blocked := map[string]bool{}
	mainReady := false
	var loadedAt time.Time
	var lastNetwork = time.Now()
	var totalBody int64
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-client.done:
			return out, errors.New("CDP connection closed during capture")
		case err := <-navigate:
			if err != nil {
				return out, err
			}
		case <-ticker.C:
			if mainReady && !loadedAt.IsZero() &&
				time.Since(loadedAt) >= time.Duration(
					r.Config.PostLoadDelaySec+r.Config.PageExtraDelaySec+
						r.Config.BehaviorTimeoutSec,
				)*time.Second &&
				time.Since(lastNetwork) >= time.Duration(r.Config.NetIdleWaitSec)*time.Second {
				title, _, e := runtime.Evaluate("document.title").WithReturnByValue(true).Do(mainCtx)
				if e == nil && title != nil {
					_ = json.Unmarshal(title.Value, &out.Title)
				}

				if out.Main.Status == 502 {
					return out, &navigationError{
						"HTTP 502",
						true,
					}
				}

				if out.Main.Status >= 400 {
					return out, &navigationError{
						fmt.Sprintf("seed returned HTTP %d", out.Main.Status),
						false,
					}
				}

				for _, q := range requests {
					if !q.main && q.received && q.bodyReady {
						out.Resources = append(out.Resources, q.response)
					}
				}

				return out, nil
			}
		case m := <-client.events:
			eventCtx, cancel := command(m.Session)
			err := func() error {
				switch m.Method {
				case "Target.attachedToTarget":
					var e target.EventAttachedToTarget
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					if string(e.SessionID) == mainSession {
						return nil
					}
					return initialize(string(e.SessionID))
				case "Fetch.authRequired":
					var e fetch.EventAuthRequired
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					response := &fetch.AuthChallengeResponse{
						Response: fetch.AuthChallengeResponseResponseDefault,
					}
					if e.AuthChallenge.Source == fetch.AuthChallengeSourceProxy {
						response.Response = fetch.AuthChallengeResponseResponseProvideCredentials
						response.Username = runID
						response.Password = "x"
					}
					return fetch.ContinueWithAuth(e.RequestID, response).Do(eventCtx)
				case "Fetch.requestPaused":
					var e fetch.EventRequestPaused
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					if len(e.Request.URL) > r.Config.URLBytesMax {
						return errors.New("url too long")
					}
					if e.ResponseStatusCode != 0 {
						q := requests[m.Session+":"+string(e.NetworkID)]
						if q != nil && (e.ResponseStatusCode < 300 || e.ResponseStatusCode >= 400) {
							var body []byte
							if q.response.Method != "HEAD" && e.ResponseStatusCode != 204 {
								var err error
								body, err = fetch.GetResponseBody(e.RequestID).Do(eventCtx)
								if err != nil {
									return err
								}

								totalBody += int64(len(body))
								if totalBody > r.Config.SizeLimitMiB<<20 {
									return service.ErrSizeLimit
								}
							}

							q.response.Body = body
							q.bodyReady = true
							q.received = true
							q.response.Status = e.ResponseStatusCode
							q.response.StatusText = e.ResponseStatusText
							q.response.URL = r.capturedURL(e.Request.URL)
							q.response.Headers = make(map[string]string, len(e.ResponseHeaders))

							for _, h := range e.ResponseHeaders {
								q.response.Headers[strings.ToLower(h.Name)] = h.Value
							}
						}

						return fetch.ContinueRequest(e.RequestID).Do(eventCtx)
					}
					if err := p.allowed(eventCtx, e.Request.URL); err != nil {
						if e.FrameID == frame && e.ResourceType == network.ResourceTypeDocument {
							return fmt.Errorf("main document policy: %w", err)
						}

						body := []byte(err.Error() + "\n")
						key := m.Session + ":" + string(e.NetworkID)
						if !blocked[key] {
							out.Resources = append(
								out.Resources,
								archive.Response{
									URL:        r.capturedURL(e.Request.URL),
									Method:     e.Request.Method,
									Status:     403,
									StatusText: "Forbidden",
									Headers: map[string]string{
										"content-type": "text/plain; charset=utf-8",
									},
									Body:         body,
									Time:         time.Now().UTC(),
									ResourceType: string(e.ResourceType),
								},
							)
						}

						blocked[key] = true
						delete(requests, key)

						return fetch.FulfillRequest(e.RequestID, 403).WithResponsePhrase("Forbidden").
							WithResponseHeaders(
								[]*fetch.HeaderEntry{
									{
										Name:  "Content-Type",
										Value: "text/plain; charset=utf-8",
									},
								},
							).
							WithBody(
								base64.StdEncoding.EncodeToString(body),
							).
							Do(
								eventCtx,
							)
					}
					return fetch.ContinueRequest(e.RequestID).WithInterceptResponse(true).Do(
						eventCtx,
					)
				case "Page.loadEventFired":
					if m.Session == mainSession {
						loadedAt = time.Now()
						_, _, _ = runtime.Evaluate(
							"window.scrollTo(0, document.body ? document.body.scrollHeight : 0)",
						).
							Do(
								eventCtx,
							)
					}
				case "Network.requestWillBeSent":
					lastNetwork = time.Now()
					var e network.EventRequestWillBeSent
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					// Inline data is already preserved in its containing resource and
					// does not pass through Fetch response interception.
					if strings.HasPrefix(e.Request.URL, "data:") {
						return nil
					}
					key := m.Session + ":" + string(e.RequestID)
					if blocked[key] {
						return nil
					}
					if len(e.Request.URL) > r.Config.URLBytesMax {
						return errors.New("url too long")
					}
					if prev := requests[key]; prev != nil && e.RedirectResponse != nil {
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
					requests[key] = &requestState{
						session: m.Session,
						id:      e.RequestID,
						main:    e.FrameID == frame && e.Type == network.ResourceTypeDocument,
						response: archive.Response{
							URL:          e.Request.URL,
							Method:       e.Request.Method,
							Time:         at,
							ResourceType: string(e.Type),
						},
					}
				case "Network.responseReceived":
					lastNetwork = time.Now()
					var e network.EventResponseReceived
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					if q := requests[m.Session+":"+string(e.RequestID)]; q != nil {
						r.applyResponse(q, e.Response)
					}
				case "Network.loadingFinished":
					lastNetwork = time.Now()
					var e network.EventLoadingFinished
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					key := m.Session + ":" + string(e.RequestID)
					q := requests[key]
					delete(requests, key)
					if q == nil || !q.received {
						return nil
					}
					if e.EncodedDataLength > float64(r.Config.SizeLimitMiB<<20) {
						return service.ErrSizeLimit
					}
					if !q.bodyReady {
						return fmt.Errorf("response body not captured: %s", q.response.URL)
					}
					if q.main {
						out.Main = q.response
						mainReady = true
					} else {
						out.Resources = append(out.Resources, q.response)
					}
				case "Network.loadingFailed":
					var e network.EventLoadingFailed
					if err := json.Unmarshal(m.Params, &e); err != nil {
						return err
					}
					key := m.Session + ":" + string(e.RequestID)
					q := requests[key]
					delete(requests, key)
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
