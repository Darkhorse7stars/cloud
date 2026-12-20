package confine

import (
	"encoding/binary"
	"testing"

	"golang.org/x/net/bpf"
)

// The filter is run, in user space, on call descriptions it will meet: the paths a
// machine cannot be made to take (a 32-bit entry on a CPU without one) are asked of
// the program itself.
func run(t *testing.T, deny uint32, arch, nr uint32, args ...uint32) uint32 {
	t.Helper()
	p, err := program(deny)
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]bpf.RawInstruction, len(p))
	for i, in := range p {
		raw[i] = bpf.RawInstruction{Op: in.code, Jt: in.jt, Jf: in.jf, K: in.k}
	}
	ins, ok := bpf.Disassemble(raw)
	if !ok {
		t.Fatal("program does not disassemble")
	}
	vm, err := bpf.NewVM(ins)
	if err != nil {
		t.Fatal(err)
	}
	// seccomp_data, with the words the program loads in the byte order the VM reads.
	d := make([]byte, 64)
	binary.BigEndian.PutUint32(d[0:], nr)
	binary.BigEndian.PutUint32(d[4:], arch)
	for i, a := range args {
		binary.BigEndian.PutUint32(d[16+8*i:], a)
	}
	n, err := vm.Run(d)
	if err != nil {
		t.Fatal(err)
	}
	return uint32(n)
}

func TestTheFilterByCall(t *testing.T) {
	const deny = retNotify
	const (
		i386, arm, other = 0x40000003, 0x40000028, 0xdeadbeef
		inet, unix       = 2, 1
	)
	for name, tc := range map[string]struct {
		arch, nr uint32
		args     []uint32
		want     uint32
	}{
		"socket inet":              {nativeArch, sysSocket, []uint32{inet, 1, 0}, deny},
		"socket inet6":             {nativeArch, sysSocket, []uint32{10, 1, 0}, deny},
		"socket packet":            {nativeArch, sysSocket, []uint32{17, 3, 0}, deny},
		"socket unix":              {nativeArch, sysSocket, []uint32{unix, 1, 0}, retAllow},
		"socket netlink route":     {nativeArch, sysSocket, []uint32{16, 3, 0}, retAllow},
		"socket netlink netfilter": {nativeArch, sysSocket, []uint32{16, 3, 12}, deny},
		"socketpair inet":          {nativeArch, sysSocketpair, []uint32{inet, 1, 0}, deny},
		"socketpair unix":          {nativeArch, sysSocketpair, []uint32{unix, 1, 0}, retAllow},
		"clone thread":             {nativeArch, sysClone, []uint32{0x00050f00}, retAllow},
		"clone newnet":             {nativeArch, sysClone, []uint32{0x40000000}, deny},
		"clone newuser":            {nativeArch, sysClone, []uint32{0x10000000 | 0x11}, deny},
		"clone3":                   {nativeArch, sysClone3, nil, retErrno | 38},
		"a 32-bit arm call":        {arm, 3, nil, deny},
		"a 32-bit x86 call":        {i386, 3, nil, deny},
		"an unknown abi":           {other, 0, nil, deny},
		"a 32-bit x86 socket":      {i386, 102, []uint32{1}, deny},
	} {
		if got := run(t, deny, tc.arch, tc.nr, tc.args...); got != tc.want {
			t.Errorf("%s: %#x, want %#x", name, got, tc.want)
		}
	}
	for _, nr := range refused {
		if got := run(t, deny, nativeArch, nr); got != deny {
			t.Errorf("call %d: %#x, want refused", nr, got)
		}
	}
	// Ordinary calls are not the filter's business.
	for _, nr := range []uint32{0, 1, 3, 9, 63, 64, 93, 221, 281} {
		skip := false
		for _, r := range refused {
			if r == nr || nr == sysSocket || nr == sysSocketpair || nr == sysClone {
				skip = true
			}
		}
		if !skip && run(t, deny, nativeArch, nr) != retAllow {
			t.Errorf("call %d is refused", nr)
		}
	}
	if x32 != 0 {
		if got := run(t, deny, nativeArch, x32|sysSocket, inet, 1, 0); got != deny {
			t.Errorf("an x32 socket: %#x", got)
		}
		if got := run(t, deny, nativeArch, x32|1); got != deny {
			t.Errorf("an x32 write: %#x", got)
		}
	}
}

func TestTheFilterFitsTheKernelsLimits(t *testing.T) {
	p, err := program(retNotify)
	if err != nil {
		t.Fatal(err)
	}
	if len(p) > 4096 {
		t.Fatalf("%d instructions", len(p))
	}
}
