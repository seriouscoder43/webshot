//go:build browserintegration

package crawler

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/sandbox"
)

// ProbeReplay is compiled only into integration tests. Its proxy can reach one
// explicitly supplied loopback origin; production captures retain SSRF checks.
func ProbeReplay(
	ctx context.Context,
	c config.Config,
	address, expression string,
	origins ...string,
) (result jsontext.Value, err error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, err
	}

	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		return nil, fmt.Errorf("probe requires an explicit loopback HTTP origin")
	}

	allowed := map[string]bool{u.Host: true}

	for _, origin := range origins {
		v, e := url.Parse(origin)
		if e != nil || v.Scheme != "http" || v.Hostname() != "127.0.0.1" ||
			v.Port() == "" {
			return nil, fmt.Errorf("invalid probe origin %q", origin)
		}

		allowed[v.Host] = true
	}

	dir, err := os.MkdirTemp("", "ws-probe-")
	if err != nil {
		return nil, err
	}

	defer func() {
		if err == nil {
			os.RemoveAll(dir)
		} else {
			err = fmt.Errorf(
				"%w (browser diagnostics: %s)",
				err,
				dir,
			)
		}
	}()
	l, err := net.Listen("unix", filepath.Join(dir, "proxy.sock"))
	if err != nil {
		return nil, err
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if !allowed[address] {
				return nil, fmt.Errorf("probe origin denied: %s", address)
			}

			return (&net.Dialer{}).DialContext(
				ctx,
				network,
				address,
			)
		},
	}
	defer transport.CloseIdleConnections()
	proxy := &httputil.ReverseProxy{
		Director: func(r *http.Request) {
			r.Header.Del("Proxy-Authorization")
		},
		Transport: transport,
	}
	server := &http.Server{
		Handler: http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "CONNECT" || r.URL.Scheme != "http" || !allowed[r.URL.Host] {
					http.Error(
						w,
						"probe origin denied",
						403,
					)

					return
				}

				proxy.ServeHTTP(w, r)
			},
		),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(l)
	}()
	defer func() {
		server.Close()
		<-done
	}()
	browser, err := sandbox.Start(
		ctx,
		c,
		dir,
	)
	if err != nil {
		return nil, err
	}

	defer browser.Close()
	client, err := dialCDP(
		ctx,
		browser.Socket,
		browser.WebsocketPath,
		16<<20,
		10*time.Second,
	)
	if err != nil {
		return nil, err
	}

	defer client.Close()
	root := cdp.WithExecutor(ctx, session{client: client})
	id, err := target.CreateTarget("about:blank").Do(root)
	if err != nil {
		return nil, err
	}

	sid, err := target.AttachToTarget(id).WithFlatten(true).Do(root)
	if err != nil {
		return nil, err
	}

	tab := cdp.WithExecutor(
		ctx,
		session{
			client: client,
			id:     string(sid),
		},
	)
	if err = runtime.Enable().Do(tab); err != nil {
		return nil, err
	}

	if _, _, text, _, e := page.Navigate(address).Do(tab); e != nil {
		return nil, e
	} else if text != "" {
		return nil, fmt.Errorf("navigate replay: %s", text)
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-client.done:
			return nil, fmt.Errorf("replay browser disconnected")
		case m := <-client.events:
			if m.Method == "Runtime.exceptionThrown" {
				return nil, fmt.Errorf("replay JavaScript error: %s", m.Params)
			}
		case <-ticker.C:
			value, exception, e := runtime.Evaluate(expression).WithReturnByValue(true).Do(tab)
			if e != nil {
				return nil, e
			}
			if exception != nil {
				return nil, fmt.Errorf("probe expression: %s", exception.Text)
			}
			if value != nil && string(value.Value) != "false" &&
				string(value.Value) != "null" &&
				len(value.Value) > 0 {
				return jsontext.Value(value.Value), nil
			}
		}
	}
}
