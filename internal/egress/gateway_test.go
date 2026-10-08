package egress

import (
	"bufio"
	"io"
	"strings"
	"testing"
)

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
