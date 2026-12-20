package confine

const (
	nativeArch = 0xc00000b7 // AUDIT_ARCH_AARCH64
	x32        = 0          // arm64 has no x32; its 32-bit ABI has a different arch value and is refused above

	sysSocket     = 198
	sysSocketpair = 199
	sysClone      = 220
	sysClone3     = 435
	sysMount      = 40
	sysPtrace     = 117
	sysPVRead     = 270
	sysPVWrite    = 271
	sysBPF        = 280
	sysUnshare    = 97
	sysSetns      = 268
)

// refused are the calls that reach a network, another process's memory or
// descriptors, or more kernel than a plugin needs, by number.
var refused = []uint32{
	425, 426, 427, // io_uring_setup, enter, register: operations that open and connect sockets without socket()
	117,      // ptrace
	270, 271, // process_vm_readv, process_vm_writev
	438,     // pidfd_getfd: a descriptor out of another process
	272,     // kcmp
	280,     // bpf
	241,     // perf_event_open
	282,     // userfaultfd
	97, 268, // unshare, setns
	40, 39, 41, 429, 428, 430, 431, 432, 433, 442, // mount family
	265,           // open_by_handle_at
	217, 218, 219, // add_key, request_key, keyctl
	105, 106, 273, 104, // init_module, delete_module, finit_module, kexec_load
	142,      // reboot
	224, 225, // swapon, swapoff
	89,  // acct
	262, // fanotify_init
}
