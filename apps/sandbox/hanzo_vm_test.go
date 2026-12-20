package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// mockHanzoVMServer implements the exact hanzo-container zap-v1 wire protocol
// in-process over both zap+unix and zap+tcp so every opcode, header bit,
// framing error, and lifecycle hook is verified end-to-end without /dev/kvm.
type mockHanzoVMServer struct {
	transport string
	ln        net.Listener

	mu         sync.Mutex
	vms        map[string]*mockVMState
	ops        []string
	nextPID    uint32
	closedOnce sync.Once
}

type mockVMState struct {
	id         string
	bundle     string
	status     string
	pid        uint32
	paused     bool
	checkpoint string
	restored   bool
	execs      map[string]VMExecParams
}

func startMockHanzoVMUnix(t *testing.T) (*mockHanzoVMServer, string) {
	t.Helper()
	// Short path in /tmp so macOS Unix socket path limit (104 bytes) is never exceeded.
	dir, err := os.MkdirTemp("/tmp", "hvm-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "vm.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	return startMockHanzoVMListener(t, ln, zapUnixTransport), sock
}

func startMockHanzoVMTCP(t *testing.T) (*mockHanzoVMServer, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	return startMockHanzoVMListener(t, ln, zapTCPTransport), ln.Addr().String()
}

func startMockHanzoVMListener(t *testing.T, ln net.Listener, transport string) *mockHanzoVMServer {
	t.Helper()
	s := &mockHanzoVMServer{
		transport: transport,
		ln:        ln,
		vms:       map[string]*mockVMState{},
		nextPID:   1000,
	}
	t.Cleanup(s.close)
	go s.serve()
	return s
}

func (s *mockHanzoVMServer) close() {
	s.closedOnce.Do(func() {
		_ = s.ln.Close()
	})
}

func (s *mockHanzoVMServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *mockHanzoVMServer) handleConn(conn net.Conn) {
	defer conn.Close()
	for {
		hdr, body, err := readZAPFrame(conn, s.transport)
		if err != nil {
			// Non-ZAP frames are rejected cleanly and connection closes.
			return
		}
		if hdr.Flags&zapFlagRequest == 0 {
			return
		}
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return
		}
		resp := s.dispatch(hdr.Opcode, req.Method, req.Params)
		flags := zapFlagResponse
		if resp.Code != "OK" {
			flags |= zapFlagError
		}
		if _, err := writeZAPFrame(conn, flags, hdr.Opcode, hdr.RequestID, s.transport, resp); err != nil {
			return
		}
	}
}

func (s *mockHanzoVMServer) dispatch(op uint16, method string, raw json.RawMessage) zapRPCResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, method)

	okRes := func(kind string, data any) zapRPCResponse {
		var encoded json.RawMessage
		if data != nil {
			b, _ := json.Marshal(data)
			encoded = b
		}
		return zapRPCResponse{
			Code:   "OK",
			Result: &zapRPCResult{Kind: kind, Data: encoded},
		}
	}
	errRes := func(code, msg string) zapRPCResponse {
		return zapRPCResponse{Code: code, Error: msg}
	}

	switch op {
	case zapOpCapabilities:
		return okRes("Capabilities", VMCapabilities{
			Runtime:                 "hanzo-container",
			Version:                 "2.2.2",
			RuntimeType:             "io.containerd.kvm.v2",
			OS:                      "linux",
			Arch:                    "amd64",
			VMMBackend:              "vm-ch",
			VirtualizationSupported: true,
			ExclusiveGuestCID:       true,
			GuestAuth:               true,
			Protocol:                zapWireProtocol,
			Transport:               s.transport,
			GuestTransport:          zapVsockTransport,
			Profiles:                []string{"pause", "snapshot", "s3"},
		})

	case zapOpCreate:
		var p VMCreateParams
		if err := json.Unmarshal(raw, &p); err != nil || p.ID == "" {
			return errRes("INVALID_ARGUMENT", "invalid create params")
		}
		if _, exists := s.vms[p.ID]; exists {
			return errRes("ALREADY_EXISTS", "container already exists")
		}
		s.nextPID++
		s.vms[p.ID] = &mockVMState{
			id:     p.ID,
			bundle: p.Bundle,
			status: "CREATED",
			pid:    s.nextPID,
			execs:  map[string]VMExecParams{},
		}
		return okRes("Pid", map[string]uint32{"pid": s.nextPID})

	case zapOpStart:
		var p struct {
			ID     string `json:"id"`
			ExecID string `json:"exec_id"`
		}
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		if p.ExecID != "" {
			ex, ok := vm.execs[p.ExecID]
			if !ok {
				return errRes("NOT_FOUND", "exec not found")
			}
			if ex.Stdio.Stdout != "" {
				var stdinText string
				if ex.Stdio.Stdin != "" {
					if b, err := os.ReadFile(ex.Stdio.Stdin); err == nil {
						stdinText = string(b)
					}
				}
				out := "ran:" + strings.Join(ex.Args, " ")
				if stdinText != "" {
					out += "|stdin:" + stdinText
				}
				_ = os.WriteFile(ex.Stdio.Stdout, []byte(out), 0o600)
			}
			if ex.Stdio.Stderr != "" && len(ex.Args) > 0 && ex.Args[0] == "fail" {
				_ = os.WriteFile(ex.Stdio.Stderr, []byte("simulated error"), 0o600)
			}
			s.nextPID++
			return okRes("Pid", map[string]uint32{"pid": s.nextPID})
		}
		vm.status = "RUNNING"
		return okRes("Pid", map[string]uint32{"pid": vm.pid})

	case zapOpState:
		var p struct {
			ID     string `json:"id"`
			ExecID string `json:"exec_id"`
		}
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		return okRes("State", VMTaskState{
			ID:         vm.id,
			Bundle:     vm.bundle,
			PID:        vm.pid,
			Status:     vm.status,
			SandboxID:  vm.id,
			VMMBackend: "vm-ch",
		})

	case zapOpExec:
		var p VMExecParams
		if err := json.Unmarshal(raw, &p); err != nil || p.ContainerID == "" || p.ExecID == "" {
			return errRes("INVALID_ARGUMENT", "invalid exec params")
		}
		vm, ok := s.vms[p.ContainerID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		vm.execs[p.ExecID] = p
		return okRes("Empty", nil)

	case zapOpWait:
		var p struct {
			ID     string `json:"id"`
			ExecID string `json:"exec_id"`
		}
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		var code uint32
		if p.ExecID != "" {
			if ex, ok := vm.execs[p.ExecID]; ok && len(ex.Args) > 0 && ex.Args[0] == "fail" {
				code = 42
			}
		}
		return okRes("Exit", VMExitOutcome{PID: vm.pid, ExitStatus: code, ExitedAtUnixNS: 123456})

	case zapOpPause:
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		vm.paused = true
		vm.status = "PAUSED"
		return okRes("Empty", nil)

	case zapOpResume:
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		vm.paused = false
		vm.status = "RUNNING"
		return okRes("Empty", nil)

	case zapOpCheckpoint:
		var p VMCheckpointParams
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		_ = os.MkdirAll(filepath.Join(p.CheckpointDir, "memory-snapshot"), 0o750)
		manifest := filepath.Join(p.CheckpointDir, "manifest.sealed.json")
		_ = os.WriteFile(manifest, []byte(`{"sealed":true}`), 0o600)
		vm.checkpoint = p.CheckpointDir
		return okRes("Checkpoint", VMCheckpointReceipt{
			SandboxID:          vm.id,
			Generation:         2,
			Round:              2,
			Kind:               "FullSuspend",
			ManifestDigest:     "sha256:abc",
			DiskRoot:           "sha256:def",
			SealedManifestPath: manifest,
			MemorySnapshotDir:  filepath.Join(p.CheckpointDir, "memory-snapshot"),
		})

	case zapOpRestore:
		var p VMRestoreParams
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		vm.restored = true
		vm.status = "PAUSED"
		return okRes("Restored", VMRestoreResult{
			WorkloadID: vm.id,
			Generation: 2,
			Round:      2,
		})

	case zapOpKill:
		var p struct {
			ID     string `json:"id"`
			ExecID string `json:"exec_id"`
		}
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		if p.ExecID == "" {
			vm.status = "STOPPED"
		}
		return okRes("Empty", nil)

	case zapOpDelete:
		var p struct {
			ID     string `json:"id"`
			ExecID string `json:"exec_id"`
		}
		_ = json.Unmarshal(raw, &p)
		vm, ok := s.vms[p.ID]
		if !ok {
			return errRes("NOT_FOUND", "container not found")
		}
		if p.ExecID != "" {
			delete(vm.execs, p.ExecID)
			return okRes("Exit", VMExitOutcome{PID: vm.pid, ExitStatus: 0})
		}
		delete(s.vms, p.ID)
		return okRes("Exit", VMExitOutcome{PID: vm.pid, ExitStatus: 0})

	default:
		return errRes("UNIMPLEMENTED", "unhandled opcode")
	}
}

func TestHanzoVMZAPWireRoundtripUnixAndTCP(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"unix", "tcp"} {
		t.Run(mode, func(t *testing.T) {
			stateDir := t.TempDir()
			var (
				srv    *mockHanzoVMServer
				client *HanzoVMClient
			)
			if mode == "unix" {
				var sock string
				srv, sock = startMockHanzoVMUnix(t)
				client = NewHanzoVMUnixClient(sock, stateDir)
			} else {
				var addr string
				srv, addr = startMockHanzoVMTCP(t)
				client = NewHanzoVMTCPClient(addr, stateDir)
			}

			// 1. Capabilities
			caps, err := client.Capabilities(ctx)
			if err != nil {
				t.Fatalf("Capabilities: %v", err)
			}
			if caps.Runtime != "hanzo-container" || caps.Protocol != zapWireProtocol || !caps.VirtualizationSupported {
				t.Fatalf("unexpected capabilities: %+v", caps)
			}

			// 2. Create -> Start -> State
			bundle := filepath.Join(stateDir, "bundle-1")
			if _, err := client.Create(ctx, VMCreateParams{ID: "sb-1", Bundle: bundle}); err != nil {
				t.Fatalf("Create: %v", err)
			}
			if _, err := client.Start(ctx, "sb-1", ""); err != nil {
				t.Fatalf("Start: %v", err)
			}
			st, err := client.State(ctx, "sb-1", "")
			if err != nil || st.Status != "RUNNING" {
				t.Fatalf("State = %+v, %v", st, err)
			}

			// 3. Exec -> Start(exec) -> Wait -> Delete(exec)
			outFile := filepath.Join(stateDir, "out.txt")
			if err := client.Exec(ctx, VMExecParams{
				ContainerID: "sb-1",
				ExecID:      "e1",
				Args:        []string{"echo", "HANZO_VM_ZAP_OK"},
				Stdio:       VMStdioSpec{Stdout: outFile},
			}); err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if _, err := client.Start(ctx, "sb-1", "e1"); err != nil {
				t.Fatalf("Start exec: %v", err)
			}
			exit, err := client.Wait(ctx, "sb-1", "e1")
			if err != nil || exit.ExitStatus != 0 {
				t.Fatalf("Wait exec = %+v, %v", exit, err)
			}
			rawOut, err := os.ReadFile(outFile)
			if err != nil || string(rawOut) != "ran:echo HANZO_VM_ZAP_OK" {
				t.Fatalf("exec stdout = %q (%v)", string(rawOut), err)
			}
			if _, err := client.Delete(ctx, "sb-1", "e1"); err != nil {
				t.Fatalf("Delete exec: %v", err)
			}

			// 4. Pause -> Checkpoint -> Restore -> Resume
			if err := client.Pause(ctx, "sb-1"); err != nil {
				t.Fatalf("Pause: %v", err)
			}
			ckptDir := filepath.Join(stateDir, "ckpt-1")
			receipt, err := client.Checkpoint(ctx, VMCheckpointParams{
				ID:            "sb-1",
				CheckpointDir: ckptDir,
				Owner:         "acme",
				IncludeMemory: true,
			})
			if err != nil || receipt.Kind != "FullSuspend" || receipt.MemorySnapshotDir == "" {
				t.Fatalf("Checkpoint = %+v, %v", receipt, err)
			}
			restored, err := client.Restore(ctx, VMRestoreParams{
				ID:            "sb-1",
				CheckpointDir: ckptDir,
				Owner:         "acme",
			})
			if err != nil || restored.WorkloadID != "sb-1" || restored.Generation != 2 {
				t.Fatalf("Restore = %+v, %v", restored, err)
			}
			if err := client.Resume(ctx, "sb-1"); err != nil {
				t.Fatalf("Resume: %v", err)
			}

			// 5. Error code & ZAP_FLAG_ERROR decoding
			_, err = client.State(ctx, "does-not-exist", "")
			if !isVMNotFound(err) {
				t.Fatalf("State(missing) err = %v, want NOT_FOUND VMRPCError", err)
			}

			// 6. Kill -> Delete
			if err := client.Kill(ctx, "sb-1", "", 9, true); err != nil {
				t.Fatalf("Kill: %v", err)
			}
			if _, err := client.Delete(ctx, "sb-1", ""); err != nil {
				t.Fatalf("Delete: %v", err)
			}

			// Verify full op sequence hit the wire.
			srv.mu.Lock()
			gotOps := strings.Join(srv.ops, ",")
			srv.mu.Unlock()
			for _, want := range []string{"Capabilities", "Create", "Start", "State", "Exec", "Wait", "Pause", "Checkpoint", "Restore", "Resume", "Kill", "Delete"} {
				if !strings.Contains(gotOps, want) {
					t.Fatalf("missing expected ZAP op %q in %s", want, gotOps)
				}
			}
		})
	}
}

func TestZAPFramingRejectsNonZAPAndMismatchedTransport(t *testing.T) {
	// Non-ZAP magic must fail cleanly.
	_, _, err := readZAPFrame(bytes.NewReader([]byte("HTTP/1.1 200 OK\r\n\r\n")), zapUnixTransport)
	if err == nil || !strings.Contains(err.Error(), "invalid ZAP frame magic") {
		t.Fatalf("expected invalid magic error, got %v", err)
	}

	// Valid zap+tcp frame read as zap+unix must fail cleanly.
	var buf bytes.Buffer
	if err := roundtripZAPBytes(&buf, zapFlagRequest, zapOpCapabilities, 7, zapTCPTransport, zapRPCRequest{Method: "Capabilities"}); err != nil {
		t.Fatalf("encode tcp frame: %v", err)
	}
	if _, _, err := readZAPFrame(bytes.NewReader(buf.Bytes()), zapUnixTransport); err == nil {
		t.Fatal("accepted zap+tcp frame on zap+unix reader")
	}

	// Reading same buffer with zap+tcp succeeds.
	hdr, body, err := readZAPFrame(bytes.NewReader(buf.Bytes()), zapTCPTransport)
	if err != nil {
		t.Fatalf("read zap+tcp frame: %v", err)
	}
	if hdr.Opcode != zapOpCapabilities || hdr.RequestID != 7 || !strings.Contains(string(body), "Capabilities") {
		t.Fatalf("unexpected decoded frame: hdr=%+v body=%s", hdr, string(body))
	}

	// Mutually exclusive VSOCK|TCP flags must be rejected.
	if err := validateZAPFlags(zapFlagRequest | zapFlagVsock | zapFlagTCP); err == nil {
		t.Fatal("accepted mutually exclusive VSOCK|TCP flags")
	}
}

func TestHanzoVMRuntimeAutoSelectsAndDrivesLifecycle(t *testing.T) {
	ctx := context.Background()
	srv, sock := startMockHanzoVMUnix(t)
	stateDir := t.TempDir()
	vmClient := NewHanzoVMUnixClient(sock, stateDir)

	// Zero-config runtime with reachable hanzo-vm ZAP daemon auto-selects "hanzo-vm"
	// even when no Kubernetes client (dyn == nil) is configured.
	r := &runtime{vm: vmClient, execTimeout: 30 * 1e9}
	if err := r.ready(); err != nil {
		t.Fatalf("ready() with native hanzo-vm failed: %v", err)
	}
	gotClass, err := r.resolveRuntime(ctx, Sandbox{Class: "dev", Volume: "proj-1"}, "")
	if err != nil || gotClass != hanzoVMClass {
		t.Fatalf("resolveRuntime() = (%q, %v), want (%q, nil)", gotClass, err, hanzoVMClass)
	}
	if !r.installed(ctx, hanzoVMClass) {
		t.Fatal("installed(hanzo-vm) = false when ZAP daemon is reachable")
	}

	// Full sandbox lifecycle through runtime methods: start -> exec -> parkVM -> resumeVM -> exec -> stop.
	m := Sandbox{ID: "m_hvm1", Org: "acme", Class: "dev", Pod: "m-hvm1", Status: statusRunning, Runtime: hanzoVMClass}
	if err := r.start(ctx, m, cred{}); err != nil {
		t.Fatalf("start(hanzo-vm): %v", err)
	}

	res, err := r.exec(ctx, m, []string{"echo", "hello"}, strings.NewReader("payload"), 10, nil)
	if err != nil || res.ExitCode != 0 || res.Stdout != "ran:echo hello|stdin:payload" {
		t.Fatalf("exec(hanzo-vm) = %+v, %v", res, err)
	}

	// Non-zero command exit code is returned as data (nil transport error).
	failRes, err := r.exec(ctx, m, []string{"fail"}, nil, 10, nil)
	if err != nil || failRes.ExitCode != 42 || failRes.Stderr != "simulated error" {
		t.Fatalf("exec(fail) = %+v, %v", failRes, err)
	}

	// RAM-preserving Park (Pause + Checkpoint) and warm Resume (Restore + Resume).
	if err := r.parkVM(ctx, m); err != nil {
		t.Fatalf("parkVM(hanzo-vm): %v", err)
	}
	if err := r.resumeVM(ctx, m, cred{}); err != nil {
		t.Fatalf("resumeVM(hanzo-vm): %v", err)
	}

	// Verify restored flag on mock server.
	srv.mu.Lock()
	vmState := srv.vms[m.Pod]
	srv.mu.Unlock()
	if vmState == nil || !vmState.restored || vmState.status != "RUNNING" {
		t.Fatalf("expected restored RUNNING vm, got %+v", vmState)
	}

	// Stop cleans up and lost() reports deleted.
	if err := r.stop(ctx, m); err != nil {
		t.Fatalf("stop(hanzo-vm): %v", err)
	}
	if why, gone := r.lost(ctx, m); !gone || why != "deleted" {
		t.Fatalf("lost(after stop) = (%q, %v), want (deleted, true)", why, gone)
	}

	// Graceful fallback: when hanzo-vm socket is unreachable, resolveRuntime falls back to kata-clh.
	srv.close()
	deadClient := NewHanzoVMUnixClient(filepath.Join(stateDir, "missing.sock"), stateDir)
	rFallback := &runtime{vm: deadClient}
	fb, err := rFallback.resolveRuntime(ctx, Sandbox{Class: "dev", Volume: "proj-1"}, "")
	if err != nil || fb != shared {
		t.Fatalf("fallback resolveRuntime() = (%q, %v), want (%q, nil)", fb, err, shared)
	}
	if rFallback.installed(ctx, hanzoVMClass) {
		t.Fatal("installed(hanzo-vm) = true when ZAP socket is unreachable")
	}

	// Confirm non-ZAP client hitting closed/live socket gets clean EOF/error.
	var dummy io.Reader = bytes.NewReader(nil)
	if _, _, err := readZAPFrame(dummy, zapUnixTransport); !errors.Is(err, io.EOF) {
		t.Fatalf("empty reader err = %v, want EOF", err)
	}
}
