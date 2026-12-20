package confine

// names says what a refused call number is, for the host's log and metric; the
// set of labels is this list, so it stays small.
var names = []struct {
	nr   uint32
	name string
}{
	{425, "io_uring"}, {426, "io_uring"}, {427, "io_uring"},
	{sysPtrace, "ptrace"},
	{sysPVRead, "process_vm"}, {sysPVWrite, "process_vm"},
	{438, "pidfd_getfd"},
	{sysBPF, "bpf"},
	{sysUnshare, "namespace"}, {sysSetns, "namespace"},
	{sysMount, "mount"},
}
