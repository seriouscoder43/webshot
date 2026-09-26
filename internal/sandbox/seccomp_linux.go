package sandbox

import (
	"encoding/binary"
	"io"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"github.com/elastic/go-seccomp-bpf/arch"
	"golang.org/x/net/bpf"
)

func WriteSeccomp(w io.Writer) error {
	policy := seccomp.Policy{
		DefaultAction: seccomp.ActionAllow,
		Syscalls: []seccomp.SyscallGroup{
			{
				Action: seccomp.ActionErrno,
				Names: []string{
					"bpf",
					"perf_event_open",
					"ptrace",
					"process_vm_readv",
					"process_vm_writev",
					"add_key",
					"request_key",
					"keyctl",
				},
			},
		},
	}
	instructions, err := policy.Assemble()
	if err != nil {
		return err
	}

	architecture, err := arch.GetInfo("")
	if err != nil {
		return err
	}
	// A denylist must reject other syscall ABIs, whose syscall numbers differ.
	instructions = append(
		[]bpf.Instruction{
			bpf.LoadAbsolute{
				Off:  4,
				Size: 4,
			},
			bpf.JumpIf{
				Cond:     bpf.JumpEqual,
				Val:      uint32(architecture.ID),
				SkipTrue: 1,
			},
			bpf.RetConstant{Val: uint32(seccomp.ActionKillProcess)},
		},
		instructions...,
	)
	raw, err := bpf.Assemble(instructions)
	if err != nil {
		return err
	}

	return binary.Write(
		w,
		binary.NativeEndian,
		raw,
	)
}
