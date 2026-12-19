package main

import (
	"bytes"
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
	"syscall"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/crawler"
	"github.com/seriouscoder43/webshot/internal/link"
	"go.opentelemetry.io/otel/trace/noop"
)

func run() error {
	server := flag.String("server", "", "webshotd capture protocol URL")
	serverIP := flag.String("server-ip", "", "webshotd Service IP")
	tokenFile := flag.String("token-file", "", "attempt token file")
	ca := flag.String("ca", "", "CA certificate for the webshotd capture protocol")
	browserCA := flag.String("browser-ca", "", "CA certificate for HTTPS inspection by egressd")
	denyDNS := flag.String(
		"deny-dns",
		"",
		"DNS Service address that must be blocked over UDP",
	)
	holdProbe := flag.Bool(
		"hold-probe",
		false,
		"ignore SIGTERM for kubelet deadline verification",
	)
	probeChild := flag.Bool(
		"probe-child",
		false,
		"deadline verification child",
	)
	probe := flag.Bool("probe", false, "verify process isolation and exit")
	var denied, allowed []string
	flag.Func(
		"deny-tcp",
		"probe a destination that must be blocked",
		func(v string) error {
			denied = append(denied, v)
			return nil
		},
	)
	flag.Func(
		"allow-tcp",
		"probe a destination that must be reachable",
		func(v string) error {
			allowed = append(allowed, v)
			return nil
		},
	)
	flag.Parse()

	if err := capture.CheckIsolation(); err != nil {
		return err
	}

	if *probe {
		if err := capture.CheckABI(); err != nil {
			return err
		}
		if *denyDNS != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			resolver := &net.Resolver{
				PreferGo: true,
				Dial: func(
					ctx context.Context,
					_, _ string,
				) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "udp", *denyDNS)
				},
			}
			_, err := resolver.LookupHost(ctx, "kubernetes.default.svc.cluster.local")
			cancel()
			if err == nil {
				return fmt.Errorf("isolation failure: UDP DNS is reachable")
			}
		}

		for _, address := range denied {
			conn, err := net.DialTimeout("tcp", address, time.Second)
			if err == nil {
				conn.Close()
				return fmt.Errorf("isolation failure: reached %s", address)
			}
		}

		for _, address := range allowed {
			conn, err := net.DialTimeout("tcp", address, time.Second)
			if err != nil {
				return fmt.Errorf("required TCP endpoint unreachable: %w", err)
			}

			conn.Close()
		}

		if *holdProbe {
			// Keep both processes alive past the graceful shutdown signal so
			// the verifier can observe forced termination at the deadline.
			signal.Ignore(syscall.SIGTERM, syscall.SIGINT)

			if !*probeChild {
				executable, err := os.Executable()
				if err != nil {
					return err
				}

				child := exec.Command(
					executable,
					"--probe",
					"--hold-probe",
					"--probe-child",
				)

				if err := child.Start(); err != nil {
					return err
				}
			}

			for {
				time.Sleep(time.Hour)
			}
		}

		return nil
	}

	if !strings.HasPrefix(*server, "https://") {
		return fmt.Errorf("HTTPS protocol endpoint required")
	}

	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}

	h, err := capture.HTTPClient(*ca)
	if err != nil {
		return err
	}

	defer h.CloseIdleConnections()

	endpoint, err := url.Parse(*server)
	if err != nil {
		return err
	}

	if net.ParseIP(*serverIP) == nil {
		return fmt.Errorf("webshotd Service IP required")
	}

	// Dial the webshotd Service IP while preserving the URL's
	// DNS name for certificate verification.
	h.Transport.(*http.Transport).DialContext = func(
		ctx context.Context,
		network, address string,
	) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || host != endpoint.Hostname() {
			return nil, fmt.Errorf("unexpected protocol destination")
		}

		return (&net.Dialer{}).DialContext(
			ctx,
			network,
			net.JoinHostPort(*serverIP, port),
		)
	}
	c := capture.Client{
		HTTP:  h,
		Base:  *server,
		Token: strings.TrimSpace(string(token)),
	}
	ctx, cancel := signal.NotifyContext(
		context.Background(),
		syscall.SIGTERM,
		syscall.SIGINT,
	)
	defer cancel()

	resp, err := c.Request(ctx, "GET", "/v1/assignment", nil)
	if err != nil {
		return err
	}

	var a capture.Assignment
	err = json.UnmarshalRead(
		io.LimitReader(resp.Body, 65536),
		&a,
		json.RejectUnknownMembers(true),
	)
	resp.Body.Close()
	if err != nil {
		return err
	}

	ctx, stop := context.WithDeadline(ctx, a.Deadline)
	defer stop()

	if err := link.Init(a.Options.URLBytesMax); err != nil {
		return err
	}

	l, err := link.Parse(a.Link)
	if err != nil {
		return err
	}

	r := crawler.Runner{
		Config:   a.Options.Config(),
		Policy:   c,
		ProxyURL: a.Proxy,
		Token:    c.Token,
		CAFile:   *browserCA,
		Tracer:   noop.NewTracerProvider().Tracer("captured"),
	}
	result := capture.Result{}
	result.Exchange, err = r.Collect(ctx, l)
	if err == nil {
		err = capture.Validate(result, r.Config)
	}

	if err != nil {
		// Keep raw browser diagnostics in the captured log. Send only the
		// approved failure code and message to webshotd.
		fmt.Fprintln(os.Stderr, err)
		result = capture.Result{}
		result.ErrorCode, result.Error = capture.PublicFailure(err)
	}

	b, err := json.Marshal(result)
	if err != nil {
		return err
	}

	resp, err = c.Request(ctx, "PUT", "/v1/result", bytes.NewReader(b))
	if err != nil {
		return err
	}

	resp.Body.Close()

	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
