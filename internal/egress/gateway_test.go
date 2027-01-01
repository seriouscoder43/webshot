package egress

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"
)

func TestHTTPSPoolLifetime(t *testing.T) {
	g := new(Gateway)
	a := attempt{id: uuid.New(), deadline: time.Now().Add(time.Minute)}
	first, releaseFirst := g.httpsTransport(a, "example.com")
	second, releaseSecond := g.httpsTransport(a, "EXAMPLE.COM")
	other, releaseOther := g.httpsTransport(a, "other.example.com")
	separate, releaseSeparate := g.httpsTransport(attempt{id: uuid.New(), deadline: a.deadline}, "example.com")
	if first != second || first == other || first == separate {
		t.Fatal("expected sharing only within an attempt and origin")
	}
	releaseFirst()
	third, releaseThird := g.httpsTransport(a, "example.com")
	if third != second {
		t.Fatal("closing one tunnel discarded the shared transport")
	}
	releaseSecond()
	releaseThird()
	releaseOther()
	releaseSeparate()
	if len(g.https) != 0 {
		t.Fatal("retained a transport after all its tunnels closed")
	}
}

func TestHTTPSPoolClosesUpstream(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	const target = "test-target:443"
	g := &Gateway{Fixtures: map[string]string{target: listener.Addr().String()}}
	for _, tc := range []struct {
		name     string
		lifetime time.Duration
	}{
		{"release", time.Minute},
		{"deadline", 500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := attempt{id: uuid.New(), deadline: time.Now().Add(tc.lifetime)}
			tr, release := g.httpsTransport(a, "test-target")
			conn, err := tr.DialContext(t.Context(), "tcp", target)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			peer, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()

			// The peer never reads. HTTP/2 may set its next write deadline
			// beyond the attempt deadline, even as the pool is shutting down.
			if err := conn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if tc.name == "release" {
				release()
			} else {
				defer release()
			}
			buf := make([]byte, 32<<10)
			for err == nil {
				_, err = conn.Write(buf)
			}
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("expected the pool to close the upstream socket, got %v", err)
			}
			if c, err := tr.DialContext(t.Context(), "tcp", target); err == nil {
				c.Close()
				t.Fatal("new dial after pool shutdown")
			}
		})
	}
}

func TestPlainTransportExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := new(Gateway)
		a := attempt{deadline: time.Now().Add(time.Minute)}
		tr := g.plainTransport(a)
		if tr.MaxIdleConns <= 0 || tr.IdleConnTimeout <= 0 {
			t.Fatal("idle HTTP connections must be bounded")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(g.plain) != 0 {
			t.Fatal("expired attempt retained its HTTP transport")
		}
	})
}

func TestTunnelHeaderLimits(t *testing.T) {
	for _, request := range []string{
		"GET / HTTP/1.1\r\nHost: test-target\r\nX: " + strings.Repeat("a", 65536) + "\r\n\r\n",
		"GET / HTTP/1.1\r\n" + strings.Repeat("X: a\r\n", 12000) + "\r\n",
	} {
		if _, err := readRequest(bufio.NewReaderSize(strings.NewReader(request), 65536)); err == nil {
			t.Fatal("oversized tunnel request accepted")
		}
	}
}

func TestPipelinedRequestBufferPreserved(t *testing.T) {
	input := "POST /one HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4\r\n\r\ndataGET /two HTTP/1.1\r\nHost: example.com\r\n\r\n"
	r := bufio.NewReaderSize(strings.NewReader(input), 65536)
	first, err := readRequest(r)
	if err != nil {
		t.Fatal(err)
	}

	body, err := io.ReadAll(first.Body)
	first.Body.Close()
	if err != nil || string(body) != "data" {
		t.Fatalf("first body: %s %v", body, err)
	}

	second, err := readRequest(r)
	if err != nil {
		t.Fatal(err)
	}

	second.Body.Close()

	if second.URL.Path != "/two" {
		t.Fatalf("lost second request: %s", second.URL)
	}
}
