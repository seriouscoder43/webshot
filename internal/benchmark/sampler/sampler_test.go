package sampler

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCollect(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "burstable.slice", "pod.slice", "cri-containerd-abc.scope")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, value string) {
		if err := os.WriteFile(filepath.Join(path, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("cpu.max", "50000 100000\n")
	write("memory.max", "8192\n")
	write("cpu.stat", "usage_usec 125\nnr_throttled 2\nthrottled_usec 23\n")
	write("memory.current", "1024\n")
	write("memory.peak", "4096\n")
	rs := readers{}
	got, err := rs.collect(root, false)
	if err != nil {
		t.Fatal(err)
	}
	want := Counters{CPUUsec: 125, ThrottledUsec: 23, Cores: .5, Memory: 1024, Peak: 4096, MemoryLimit: 8192}
	if got["abc"] != want {
		t.Fatalf("got %+v", got)
	}
	write("cpu.stat", "usage_usec bad\n")
	if _, err := rs.collect(root, false); err == nil {
		t.Fatal("malformed counter accepted")
	}
	if err := os.Rename(path, filepath.Join(root, "retired")); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.collect(root, false); err != nil || len(rs) != 0 {
		t.Fatalf("retired reader retained: %v", err)
	}
}
