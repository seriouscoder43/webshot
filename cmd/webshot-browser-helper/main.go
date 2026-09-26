// webshot-browser-helper runs inside bubblewrap's isolated namespaces.
package main

import (
	"context"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	browser := flag.String(
		"browser",
		"",
		"Chromium executable",
	)
	startup := flag.Duration(
		"startup-timeout",
		30*time.Second,
		"DevTools startup timeout",
	)
	trust := flag.Bool(
		"fixture-trust",
		false,
		"use fixture trust database",
	)
	flag.Parse()
	if *browser == "" {
		return fmt.Errorf("--browser is required")
	}

	if err := unix.Prctl(
		unix.PR_SET_NO_NEW_PRIVS,
		1,
		0,
		0,
		0,
	); err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(
		context.Background(),
		syscall.SIGINT,
		syscall.SIGTERM,
	)
	defer cancel()
	proxy, err := net.Listen("tcp", "127.0.0.1:18080")
	if err != nil {
		return err
	}

	defer proxy.Close()
	go bridge(
		ctx,
		proxy,
		"unix",
		"/browser/proxy.sock",
	)
	features := "Vulkan,VulkanFromANGLE,DefaultANGLEVulkan"
	if *trust {
		features += ",ChromeRootStoreUsed"
	}

	args := []string{
		"--headless=new",
		"--ozone-platform=headless",
		"--disable-gpu",
		"--disable-gpu-compositing",
		"--disable-gpu-rasterization",
		"--disable-vulkan",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--disable-breakpad",
		"--disable-crash-reporter",
		"--disable-quic",
		"--no-default-browser-check",
		"--no-first-run",
		"--mute-audio",
		"--hide-scrollbars",
		"--no-sandbox",
		"--no-zygote",
		"--use-gl=swiftshader",
		"--disable-features=" + features,
		"--user-data-dir=/browser/profile",
		"--proxy-server=http://127.0.0.1:18080",
		"--proxy-bypass-list=<-loopback>",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=19222",
		"--window-size=1600,900",
		"--enable-logging=stderr",
		"about:blank",
	}
	cmd := exec.CommandContext(
		ctx,
		*browser,
		args...,
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.WaitDelay = time.Second
	if err = cmd.Start(); err != nil {
		return err
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	ready, cancelReady := context.WithTimeout(ctx, *startup)
	defer cancelReady()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	httpClient := &http.Client{Timeout: 200 * time.Millisecond}

	for {
		var version struct {
			Websocket string `json:"webSocketDebuggerUrl"`
		}
		req, _ := http.NewRequestWithContext(
			ready,
			"GET",
			"http://127.0.0.1:19222/json/version",
			nil,
		)
		resp, e := httpClient.Do(req)
		if e == nil {
			e = json.UnmarshalRead(resp.Body, &version)
			resp.Body.Close()
		}

		ws, parseErr := url.Parse(version.Websocket)
		if e == nil && parseErr == nil &&
			strings.HasPrefix(ws.Path, "/devtools/browser/") {
			cdp, e := net.Listen("unix", "/browser/cdp.sock")
			if e != nil {
				return e
			}

			defer cdp.Close()
			go bridge(
				ctx,
				cdp,
				"tcp",
				"127.0.0.1:19222",
			)
			if e = os.WriteFile(
				"/browser/websocket_path",
				[]byte(ws.Path),
				0600,
			); e != nil {
				return e
			}

			return <-done
		}

		select {
		case err := <-done:
			return fmt.Errorf("Chromium exited before readiness: %v", err)
		case <-ready.Done():
			cancel()
			<-done
			return ready.Err()
		case <-ticker.C:
		}
	}
}

func bridge(
	ctx context.Context,
	l net.Listener,
	network, address string,
) {
	var wg sync.WaitGroup
	defer wg.Wait()
	go func() {
		<-ctx.Done()
		l.Close()
	}()

	for {
		c, err := l.Accept()
		if err != nil {
			return
		}

		wg.Go(
			func() {
				defer c.Close()
				up, err := (&net.Dialer{}).DialContext(
					ctx,
					network,
					address,
				)
				if err != nil {
					return
				}

				defer up.Close()
				stop := context.AfterFunc(ctx, func() {
					c.Close()
					up.Close()
				})
				defer stop()
				done := make(chan struct{})
				go func() {
					io.Copy(up, c)
					up.Close()
					c.Close()
					close(done)
				}()
				io.Copy(c, up)
				c.Close()
				up.Close()
				<-done
			},
		)
	}
}
