package sandbox

import (
	"encoding/binary"
	"fmt"
)

// The classic BPF a seccomp filter is written in, and the parts of struct seccomp_data it reads.
const (
	bpfLoad  = 0x20 // BPF_LD | BPF_W | BPF_ABS
	bpfJeq   = 0x15 // BPF_JMP | BPF_JEQ | BPF_K
	bpfJge   = 0x35 // BPF_JMP | BPF_JGE | BPF_K
	bpfRet   = 0x06 // BPF_RET | BPF_K
	dataNr   = 0
	dataArch = 4
	dataArg1 = 24 // the low half of args[1], little-endian: ioctl's request

	retAllow = 0x7fff0000
	retEPERM = 0x00050001 // SECCOMP_RET_ERRNO | EPERM
	retKill  = 0x80000000 // SECCOMP_RET_KILL_PROCESS

	ioctlSTI   = 0x5412
	ioctlLinux = 0x541c
	x32Bit     = 0x40000000
)

// seccompArch is each architecture's AUDIT_ARCH and ioctl number.
var seccompArch = map[string][2]uint32{"amd64": {0xc000003e, 16}, "arm64": {0xc00000b7, 29}}

// terminalFilter is the seccomp program bubblewrap loads (--seccomp): ioctl TIOCSTI and TIOCLINUX
// fail with EPERM, so nothing inside pushes keystrokes into the terminal it shares with the shell
// outside, and that shell keeps its Ctrl-C for the sandbox. A syscall from another ABI (x32,
// 32-bit compat) kills the process: its numbers are not the ones checked here.
func terminalFilter(goarch string) ([]byte, error) {
	a, ok := seccompArch[goarch]
	if !ok {
		return nil, fmt.Errorf("sandbox: no seccomp filter for %s", goarch)
	}
	type insn struct {
		code   uint16
		jt, jf uint8
		k      uint32
	}
	prog := []insn{
		{bpfLoad, 0, 0, dataArch},
		{bpfJeq, 0, 8, a[0]}, // another ABI: kill
		{bpfLoad, 0, 0, dataNr},
		{bpfJge, 6, 0, x32Bit}, // x32: kill
		{bpfJeq, 0, 3, a[1]},   // not ioctl: allow
		{bpfLoad, 0, 0, dataArg1},
		{bpfJeq, 2, 0, ioctlSTI},
		{bpfJeq, 1, 0, ioctlLinux},
		{bpfRet, 0, 0, retAllow},
		{bpfRet, 0, 0, retEPERM},
		{bpfRet, 0, 0, retKill},
	}
	out := make([]byte, 0, 8*len(prog))
	for _, i := range prog {
		out = binary.LittleEndian.AppendUint16(out, i.code)
		out = append(out, i.jt, i.jf)
		out = binary.LittleEndian.AppendUint32(out, i.k)
	}
	return out, nil
}
