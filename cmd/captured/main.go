package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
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
	"github.com/seriouscoder43/webshot/internal/service"
	"go.opentelemetry.io/otel/trace/noop"
)

func run() error {
	server := flag.String("server", "", "internal job protocol URL")
	serverIP := flag.String("server-ip", "", "protocol Service IP")
	tokenFile := flag.String("token-file", "", "attempt capability file")
	ca := flag.String("ca", "", "internal server CA")
	browserCA := flag.String("browser-ca", "", "capture gateway CA")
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
				return fmt.Errorf("required gateway unreachable: %w", err)
			}

			conn.Close()
		}

		if *holdProbe {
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
		return fmt.Errorf("protocol Service IP required")
	}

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

	l, err := link.Parse(a.Link, a.Options.URLBytesMax)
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
	if err != nil {
		result.Error = err.Error()
		result.ErrorCode = "crawler_failed"
		if errors.Is(err, service.ErrSizeLimit) {
			result.ErrorCode = "size_limit"
		}

		if len(result.Error) > 4096 {
			result.Error = result.Error[:4096]
		}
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
