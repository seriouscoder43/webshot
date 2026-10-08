package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNetworkAddressInitialization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "if_inet6")
	write := func(flags string) {
		t.Helper()
		data := "fe8000000000000038dc56fffe72230d 02 40 20 " + flags + " eth0\n"

		if err := os.WriteFile(path+".new", []byte(data), 0600); err != nil {
			t.Fatal(err)
		}

		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	write("c0")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- waitForNetwork(ctx, path)
	}()

	select {
	case err := <-done:
		t.Fatalf("tentative address allowed browser startup: %v", err)
	case <-time.After(75 * time.Millisecond):
	}

	write("80")

	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNetworkAddressFailure(t *testing.T) {
	for name, state := range map[string]string{
		"duplicate": "fe8000000000000038dc56fffe72230d 02 40 20 88 eth0\n",
		"malformed": "incomplete state\n",
	} {
		t.Run(
			name,
			func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "if_inet6")

				if err := os.WriteFile(path, []byte(state), 0600); err != nil {
					t.Fatal(err)
				}

				if err := waitForNetwork(t.Context(), path); err == nil {
					t.Fatal("invalid address state allowed browser startup")
				}
			},
		)
	}
}

func TestNetworkAddressDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "if_inet6")

	if err := os.WriteFile(
		path,
		[]byte("fe8000000000000038dc56fffe72230d 02 40 20 c0 eth0\n"),
		0600,
	); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	if err := waitForNetwork(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf(
			"address initialization must respect startup deadline: %v",
			err,
		)
	}
}
