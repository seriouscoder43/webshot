package crawler

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/seriouscoder43/webshot/internal/browser"
	"github.com/seriouscoder43/webshot/internal/config"
)

// ProbeReplay runs in the development replayprobe image. Its local proxy
// permits only the webshotd and SeaweedFS S3 endpoints. The production
// capture image omits replayprobe.
func ProbeReplay(
	ctx context.Context,
	c config.Config,
	address, expression, webIP, s3IP, ca string,
) (result jsontext.Value, err error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Host != "127.0.0.1:8080" {
		return nil, fmt.Errorf("replay requires the configured loopback origin")
	}

	if net.ParseIP(webIP) == nil || net.ParseIP(s3IP) == nil {
		return nil, fmt.Errorf("webshotd and SeaweedFS Service IPs required")
	}

	// Keep the browser's loopback origins for replay and CORS while dialing
	// the corresponding Service IPs from the probe Pod.
	allowed := map[string]string{
		"127.0.0.1:8080": net.JoinHostPort(webIP, "8080"),
		"127.0.0.1:8333": net.JoinHostPort(s3IP, "8333"),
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

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	transport := &http.Transport{
		DialContext: func(
			ctx context.Context,
			network, address string,
		) (net.Conn, error) {
			if allowed[address] == "" {
				return nil, fmt.Errorf("probe origin denied: %s", address)
			}

			return (&net.Dialer{}).DialContext(
				ctx,
				network,
				allowed[address],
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
				if r.Method == "CONNECT" || r.URL.Scheme != "http" || allowed[r.URL.Host] == "" {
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

	instance, err := browser.Start(
		ctx,
		c,
		dir,
		"http://"+l.Addr().String(),
		ca,
	)
	if err != nil {
		return nil, err
	}

	defer instance.Close()

	client, err := dialCDPTCP(ctx, instance.Websocket, 16<<20, 10*time.Second)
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
	if err = network.Enable().Do(tab); err != nil {
		return nil, err
	}

	// Replay at twice the capture density so responsive images would
	// normally request a different resource.
	if err = emulation.SetDeviceMetricsOverride(0, 0, 2, false).Do(tab); err != nil {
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
			switch m.Method {
			case "Runtime.exceptionThrown":
				return nil, fmt.Errorf("replay JavaScript error: %s", m.Params)
			case "Network.responseReceived":
				// A later DOM correction could mask a missing image on first load.
				var e network.EventResponseReceived
				if err := json.Unmarshal(m.Params, &e); err != nil {
					return nil, err
				}
				if e.Type == network.ResourceTypeImage && e.Response.Status >= 400 {
					return nil, fmt.Errorf("replay image HTTP %d: %s", e.Response.Status, e.Response.URL)
				}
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
