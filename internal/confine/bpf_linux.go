package confine

import (
	"encoding/binary"
	"fmt"
)

// A seccomp filter is a classic BPF program over struct seccomp_data:
//
//	offset 0  nr    the system call number
//	offset 4  arch  the ABI the call came in through
//	offset 16 args  six 64-bit arguments (little endian: the low half is first)
type insn struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

const (
	bpfLD  = 0x00 | 0x00 | 0x20 // ld  w abs
	bpfJEQ = 0x05 | 0x10 | 0x00 // jeq k
	bpfJGE = 0x05 | 0x30 | 0x00 // jge k
	bpfJST = 0x05 | 0x40 | 0x00 // jset k
	bpfRET = 0x06 | 0x00 | 0x00 // ret k

	offNR   = 0
	offArch = 4
	offArg0 = 16
	offArg2 = 32

	retAllow  = 0x7fff0000
	retNotify = 0x7fc00000 // SECCOMP_RET_USER_NOTIF
	retErrno  = 0x00050000 // | errno

	afUnix       = 1
	afNetlink    = 16
	netlinkRoute = 0 // NETLINK_ROUTE
)

// cloneNew is every CLONE_NEW* flag: a thread may be made, a namespace may not.
const cloneNew = 0x00020000 | 0x02000000 | 0x04000000 | 0x08000000 | 0x10000000 | 0x20000000 | 0x40000000 | 0x80

// asm builds a program from labelled steps, so a jump names where it goes and the
// 8-bit offsets are worked out once, and refused if they do not fit.
type asm struct {
	ops    []insn
	jumps  map[int][2]string // op index -> labels for jt, jf ("" = fall through)
	labels map[string]int
}

func newAsm() *asm { return &asm{jumps: map[int][2]string{}, labels: map[string]int{}} }

func (a *asm) label(n string)  { a.labels[n] = len(a.ops) }
func (a *asm) load(off uint32) { a.ops = append(a.ops, insn{code: bpfLD, k: off}) }
func (a *asm) ret(v uint32)    { a.ops = append(a.ops, insn{code: bpfRET, k: v}) }
func (a *asm) jump(code uint16, k uint32, yes, no string) {
	a.jumps[len(a.ops)] = [2]string{yes, no}
	a.ops = append(a.ops, insn{code: code, k: k})
}

func (a *asm) link() ([]insn, error) {
	for i, l := range a.jumps {
		for n, name := range l {
			off := 0
			if name != "" {
				to, ok := a.labels[name]
				if !ok {
					return nil, fmt.Errorf("confine: no label %q", name)
				}
				off = to - i - 1
				if off < 0 || off > 255 {
					return nil, fmt.Errorf("confine: jump to %q does not fit (%d)", name, off)
				}
			}
			if n == 0 {
				a.ops[i].jt = uint8(off)
			} else {
				a.ops[i].jf = uint8(off)
			}
		}
	}
	return a.ops, nil
}

// program is the filter. deny is what a refused call gets: the notification that
// makes the host answer EPERM (and count it), or EPERM itself when the kernel has
// no notification. Anything not named is allowed: what is denied is the way to a
// network, not every call a program might make.
func program(deny uint32) ([]insn, error) {
	a := newAsm()
	a.load(offArch)
	a.jump(bpfJEQ, nativeArch, "", "deny")
	a.load(offNR)
	if x32 != 0 {
		a.jump(bpfJGE, x32, "deny", "")
	}
	a.jump(bpfJEQ, sysSocket, "family", "")
	a.jump(bpfJEQ, sysSocketpair, "family", "")
	a.jump(bpfJEQ, sysClone, "clone", "")
	a.jump(bpfJEQ, sysClone3, "nosys", "") // flags live in memory a filter cannot read; libraries fall back to clone
	for _, nr := range refused {
		a.jump(bpfJEQ, nr, "deny", "")
	}
	a.ret(retAllow)
	a.label("family")
	a.load(offArg0)
	a.jump(bpfJEQ, afUnix, "allow", "")
	a.jump(bpfJEQ, afNetlink, "route", "deny")
	a.label("route") // the routing table and interface list may be read; no other netlink
	a.load(offArg2)
	a.jump(bpfJEQ, netlinkRoute, "allow", "deny")
	a.label("clone")
	a.load(offArg0)
	a.jump(bpfJST, cloneNew, "deny", "allow")
	a.label("nosys")
	a.ret(retErrno | 38) // ENOSYS
	a.label("allow")
	a.ret(retAllow)
	a.label("deny")
	a.ret(deny)
	return a.link()
}

// bytes lays the program out as the kernel's struct sock_filter array.
func marshal(p []insn) []byte {
	b := make([]byte, 0, 8*len(p))
	for _, i := range p {
		b = binary.NativeEndian.AppendUint16(b, i.code)
		b = append(b, i.jt, i.jf)
		b = binary.NativeEndian.AppendUint32(b, i.k)
	}
	return b
}
