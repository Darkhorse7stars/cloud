package confine

const (
	nativeArch = 0xc000003e // AUDIT_ARCH_X86_64
	x32        = 0x40000000 // x32 calls carry this bit in the number, on the x86-64 arch value

	sysSocket     = 41
	sysSocketpair = 53
	sysClone      = 56
	sysClone3     = 435
	sysMount      = 165
	sysPtrace     = 101
	sysPVRead     = 310
	sysPVWrite    = 311
	sysBPF        = 321
	sysUnshare    = 272
	sysSetns      = 308
)

// refused: see the arm64 list; the numbers are this ABI's.
var refused = []uint32{
	425, 426, 427, // io_uring_setup, enter, register
	101,      // ptrace
	310, 311, // process_vm_readv, process_vm_writev
	438,      // pidfd_getfd
	312,      // kcmp
	321,      // bpf
	298,      // perf_event_open
	323,      // userfaultfd
	272, 308, // unshare, setns
	165, 166, 155, 429, 428, 430, 431, 432, 433, 442, // mount family
	304,           // open_by_handle_at
	248, 249, 250, // add_key, request_key, keyctl
	175, 176, 313, 246, // init_module, delete_module, finit_module, kexec_load
	169,      // reboot
	167, 168, // swapon, swapoff
	163,           // acct
	300,           // fanotify_init
	172, 173, 154, // iopl, ioperm, modify_ldt
}
