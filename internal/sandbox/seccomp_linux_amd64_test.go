package sandbox

import (
	"bytes"
	"encoding/binary"
	"testing"

	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"
)

func TestSeccompPolicy(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteSeccomp(&buf); err != nil {
		t.Fatal(err)
	}

	raw := make([]bpf.RawInstruction, buf.Len()/8)
	if err := binary.Read(
		&buf,
		binary.NativeEndian,
		raw,
	); err != nil {
		t.Fatal(err)
	}

	instructions, ok := bpf.Disassemble(raw)
	if !ok {
		t.Fatal("invalid filter")
	}

	vm, err := bpf.NewVM(instructions)
	if err != nil {
		t.Fatal(err)
	}

	for _, number := range []uint32{
		unix.SYS_BPF,
		unix.SYS_PERF_EVENT_OPEN,
		unix.SYS_PTRACE,
		unix.SYS_PROCESS_VM_READV,
		unix.SYS_PROCESS_VM_WRITEV,
		unix.SYS_ADD_KEY,
		unix.SYS_REQUEST_KEY,
		unix.SYS_KEYCTL,
		unix.SYS_READ,
		unix.SYS_WRITE,
		unix.SYS_CLONE,
	} {
		// The userspace BPF VM reads network byte order; seccomp reads native words.
		data := make([]byte, 64)
		binary.BigEndian.PutUint32(data, number)
		binary.BigEndian.PutUint32(data[4:], unix.AUDIT_ARCH_X86_64)
		result, err := vm.Run(data)
		if err != nil {
			t.Fatal(err)
		}

		want := uint32(unix.SECCOMP_RET_ERRNO | unix.EPERM)
		if number == unix.SYS_READ || number == unix.SYS_WRITE ||
			number == unix.SYS_CLONE {
			want = unix.SECCOMP_RET_ALLOW
		}

		if uint32(result) != want {
			t.Errorf(
				"syscall %d: %#x want %#x",
				number,
				result,
				want,
			)
		}
	}

	for _, tc := range []struct {
		arch, number, want uint32
	}{
		{
			unix.AUDIT_ARCH_I386,
			unix.SYS_READ,
			unix.SECCOMP_RET_KILL_PROCESS,
		},
		{
			unix.AUDIT_ARCH_X86_64,
			0x40000000 | unix.SYS_READ,
			uint32(unix.SECCOMP_RET_ERRNO | unix.ENOSYS),
		},
	} {
		data := make([]byte, 64)
		binary.BigEndian.PutUint32(data, tc.number)
		binary.BigEndian.PutUint32(data[4:], tc.arch)
		got, err := vm.Run(data)
		if err != nil || uint32(got) != tc.want {
			t.Errorf(
				"ABI %#x syscall %#x: %#x, %v; want %#x",
				tc.arch,
				tc.number,
				got,
				err,
				tc.want,
			)
		}
	}
}
