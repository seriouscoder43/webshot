// Package browser launches Chromium inside an isolated capture Pod.
// It never grants privileges or attempts host-level resource management.
package browser

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
)

type Browser struct {
	Websocket string
	Startup   Startup
	cancel    context.CancelFunc
	done      chan error
}

// Startup keeps monotonic timestamps until the crawler is ready to navigate.
type Startup struct {
	start, endpointReady time.Time
}

func (s Startup) Durations(navigation time.Time) capture.BrowserStartup {
	return capture.BrowserStartup{
		Chromium: s.endpointReady.Sub(s.start).Seconds(),
		Devtools: navigation.Sub(s.endpointReady).Seconds(),
	}
}

// Start launches Chromium with a fresh browser profile that trusts the egressd CA.
// It returns after confirming a loopback DevTools endpoint. The caller owns Close.
func Start(
	ctx context.Context,
	c config.Config,
	dir, proxy, ca string,
) (*Browser, error) {
	if proxy == "" || ca == "" {
		return nil, fmt.Errorf("egressd proxy URL and CA certificate are required")
	}

	ready, stop := context.WithTimeout(ctx, c.Crawler.DevtoolsStartup)
	defer stop()

	trust := filepath.Join(dir, ".pki", "nssdb")

	if err := os.MkdirAll(trust, 0700); err != nil {
		return nil, err
	}

	for _, args := range [][]string{
		{
			"-N",
			"-d",
			"sql:" + trust,
			"--empty-password",
		},
		{
			"-A",
			"-d",
			"sql:" + trust,
			"-n",
			"egressd CA",
			"-t",
			"C,,",
			"-i",
			ca,
		},
	} {
		if out, err := exec.CommandContext(ctx, "certutil", args...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("browser trust: %w: %s", err, out)
		}
	}

	startup := Startup{start: time.Now()}
	// The startup context bounds readiness checks. Chromium stays tied to the
	// capture context after DevTools becomes ready.
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(
		ctx,
		"chromium",
		"--headless=new",
		"--ozone-platform=headless",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--disable-breakpad",
		"--disable-crash-reporter",
		"--disable-quic",
		"--no-first-run",
		"--no-default-browser-check",
		"--no-sandbox",
		"--no-zygote",
		"--disable-features=ChromeRootStoreUsed,Vulkan,VulkanFromANGLE,DefaultANGLEVulkan",
		"--user-data-dir="+filepath.Join(dir, "profile"),
		"--proxy-server="+proxy,
		"--proxy-bypass-list=<-loopback>",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=0",
		"--window-size=1600,900",
		"about:blank",
	)
	// HOME and TMPDIR point to this Chromium process's work directory.
	cmd.Env = append(os.Environ(), "HOME="+dir, "TMPDIR="+dir)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.WaitDelay = time.Second

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}

	b := &Browser{
		Startup: startup,
		cancel:  cancel,
		done:    make(chan error, 1),
	}
	go func() {
		b.done <- cmd.Wait()
	}()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	client := &http.Client{
		Timeout:   time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	defer client.CloseIdleConnections()

	for {
		raw, err := os.ReadFile(filepath.Join(
			dir,
			"profile",
			"DevToolsActivePort",
		))
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if err == nil && len(lines) == 2 {
			req, _ := http.NewRequestWithContext(
				ready,
				"GET",
				"http://127.0.0.1:"+lines[0]+"/json/version",
				nil,
			)
			resp, err := client.Do(req)
			if err == nil {
				var version struct {
					Websocket string `json:"webSocketDebuggerUrl"`
				}
				err = json.UnmarshalRead(io.LimitReader(resp.Body, 65536), &version)
				resp.Body.Close()
				u, parseErr := url.Parse(version.Websocket)
				if err == nil && parseErr == nil && u.Hostname() == "127.0.0.1" && strings.HasPrefix(u.Path, "/devtools/browser/") {
					b.Websocket = version.Websocket
					b.Startup.endpointReady = time.Now()
					return b, nil
				}
			}
		}

		select {
		case err := <-b.done:
			cancel()
			return nil, fmt.Errorf("browser exited before readiness: %v", err)
		case <-ready.Done():
			b.Close()
			if ctx.Err() == nil {
				return nil, &capture.Failure{Code: "browser_start_timeout", Cause: ready.Err()}
			}

			return nil, ready.Err()
		case <-ticker.C:
		}
	}
}

// Close cancels Chromium and waits for its exit before profile cleanup. Call it once.
func (b *Browser) Close() {
	b.cancel()
	<-b.done
}
