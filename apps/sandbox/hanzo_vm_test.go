package sandbox

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	encpem "encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	zaptransport "zap-proto.io/go/transport"

	cloudzt "hanzo.ai/cloud/sdk/zt"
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

type vmTestPQPKI struct {
	dir     string
	caPool  *x509.CertPool
	srvCert tls.Certificate
	cliCert tls.Certificate
}

func genHanzoVMMLDSA65PKI(t *testing.T, commonName string) vmTestPQPKI {
	t.Helper()
	dir := t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-vm-purepq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	caPEM := encpem.EncodeToMemory(&encpem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	makeLeaf := func(cn, certFile, keyFile string, withIP bool) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		if withIP {
			tpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf %s: %v", cn, err)
		}
		kb, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatalf("marshal key %s: %v", cn, err)
		}
		cf := filepath.Join(dir, certFile)
		kf := filepath.Join(dir, keyFile)
		if err := os.WriteFile(cf, encpem.EncodeToMemory(&encpem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kf, encpem.EncodeToMemory(&encpem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			t.Fatal(err)
		}
		pair, err := tls.LoadX509KeyPair(cf, kf)
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}

	srvCert := makeLeaf(commonName, "srv.crt", "srv.key", true)
	cliCert := makeLeaf(commonName, "tls.crt", "tls.key", false)
	return vmTestPQPKI{
		dir:     dir,
		caPool:  caPool,
		srvCert: srvCert,
		cliCert: cliCert,
	}
}

func genHanzoVMClassicalECDSAPKI(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cloudzt.MeshInternalSNI},
		DNSNames:              []string{cloudzt.MeshInternalSNI},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: cert}, pool
}

func clearHanzoVMPQEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"HANZO_ZAP_TLS_CERT",
		"HANZO_ZAP_TLS_KEY",
		"HANZO_ZAP_TLS_CA",
		"HANZO_ZAP_TLS_SERVER_NAME",
		"HANZO_PQ_TLS_DIR",
	} {
		t.Setenv(k, "")
	}
}

func startMockHanzoVMTCPPlaintext(t *testing.T) (*mockHanzoVMServer, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	return startMockHanzoVMListener(t, ln, zapTCPTransport), ln.Addr().String()
}

func startMockHanzoVMTCPWithTLS(t *testing.T, tlsCfg *tls.Config) (*mockHanzoVMServer, string) {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	ln := tls.NewListener(rawLn, tlsCfg)
	return startMockHanzoVMListener(t, ln, zapTCPTransport), rawLn.Addr().String()
}

func startMockHanzoVMTCP(t *testing.T) (*mockHanzoVMServer, string, vmTestPQPKI) {
	t.Helper()
	pki := genHanzoVMMLDSA65PKI(t, cloudzt.MeshInternalSNI)
	srvTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{pki.srvCert},
		ClientCAs:              pki.caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	})
	srv, addr := startMockHanzoVMTCPWithTLS(t, srvTLS)
	return srv, addr, pki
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
				var (
					addr string
					pki  vmTestPQPKI
				)
				srv, addr, pki = startMockHanzoVMTCP(t)
				clearHanzoVMPQEnv(t)
				restore := cloudzt.SetDefaultPQTLSPathForTest(pki.dir)
				t.Cleanup(restore)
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

func TestHanzoVMTCPAndZTEnforceStrictPurePQmTLS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pqPKI := genHanzoVMMLDSA65PKI(t, cloudzt.MeshInternalSNI)
	classicalCert, classicalPool := genHanzoVMClassicalECDSAPKI(t)

	clearHanzoVMPQEnv(t)
	restore := cloudzt.SetDefaultPQTLSPathForTest(pqPKI.dir)
	t.Cleanup(restore)

	t.Run("rejects plaintext remote TCP fail-closed", func(t *testing.T) {
		_, plainAddr := startMockHanzoVMTCPPlaintext(t)
		client := NewHanzoVMTCPClient(plainAddr, t.TempDir())
		if _, err := client.Capabilities(ctx); err == nil {
			t.Fatal("expected plaintext remote TCP to be rejected, but Capabilities succeeded")
		}
	})

	t.Run("rejects hybrid X25519MLKEM768 remote TCP fail-closed", func(t *testing.T) {
		hybridTLS := &tls.Config{
			Certificates:     []tls.Certificate{pqPKI.srvCert},
			ClientCAs:        pqPKI.caPool,
			ClientAuth:       tls.RequireAndVerifyClientCert,
			MinVersion:       tls.VersionTLS13,
			MaxVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		}
		_, hybridAddr := startMockHanzoVMTCPWithTLS(t, hybridTLS)
		client := NewHanzoVMTCPClient(hybridAddr, t.TempDir())
		if _, err := client.Capabilities(ctx); err == nil {
			t.Fatal("expected hybrid X25519MLKEM768 remote TCP to be rejected, but Capabilities succeeded")
		}
	})

	t.Run("rejects classical ECDSA P-256 remote TCP fail-closed", func(t *testing.T) {
		classicalTLS := &tls.Config{
			Certificates:     []tls.Certificate{classicalCert},
			MinVersion:       tls.VersionTLS13,
			MaxVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256},
		}
		_, classicalAddr := startMockHanzoVMTCPWithTLS(t, classicalTLS)
		client := NewHanzoVMTCPClient(classicalAddr, t.TempDir())
		if _, err := client.Capabilities(ctx); err == nil {
			t.Fatal("expected classical TLS remote TCP to be rejected, but Capabilities succeeded")
		}

		// Even if an explicit classical tls.Config is passed, Pure-PQ enforcement rejects it fail-closed.
		badClient := NewHanzoVMTCPClientWithTLS(classicalAddr, t.TempDir(), &tls.Config{
			Certificates: []tls.Certificate{classicalCert},
			RootCAs:      classicalPool,
			ServerName:   cloudzt.MeshInternalSNI,
		})
		if _, err := badClient.Capabilities(ctx); !errors.Is(err, zaptransport.ErrPurePQRequired) {
			t.Fatalf("classical client config err = %v, want ErrPurePQRequired", err)
		}
	})

	t.Run("rejects classical server cert even over MLKEM1024", func(t *testing.T) {
		mixedTLS := &tls.Config{
			Certificates:     []tls.Certificate{classicalCert},
			ClientCAs:        pqPKI.caPool,
			ClientAuth:       tls.RequireAndVerifyClientCert,
			MinVersion:       tls.VersionTLS13,
			MaxVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		}
		_, mixedAddr := startMockHanzoVMTCPWithTLS(t, mixedTLS)
		client := NewHanzoVMTCPClientWithTLS(mixedAddr, t.TempDir(), &tls.Config{
			Certificates: []tls.Certificate{pqPKI.cliCert},
			RootCAs:      classicalPool,
			ServerName:   cloudzt.MeshInternalSNI,
		})
		if _, err := client.Capabilities(ctx); !errors.Is(err, zaptransport.ErrPurePQRequired) {
			t.Fatalf("classical server cert err = %v, want ErrPurePQRequired", err)
		}
	})

	t.Run("fails closed when default PQ mTLS bundle is absent", func(t *testing.T) {
		_, pqAddr, _ := startMockHanzoVMTCP(t)
		emptyDir := t.TempDir()
		undo := cloudzt.SetDefaultPQTLSPathForTest(emptyDir)
		defer undo()

		client := NewHanzoVMTCPClient(pqAddr, t.TempDir())
		if _, err := client.Capabilities(ctx); !errors.Is(err, zaptransport.ErrPurePQRequired) {
			t.Fatalf("missing PQ bundle err = %v, want ErrPurePQRequired", err)
		}
	})

	t.Run("succeeds over strict Pure-PQ mTLS 1.3 TCP and zt://vm under concurrency", func(t *testing.T) {
		srvTLS := zaptransport.PurePQTLSConfig(&tls.Config{
			Certificates:           []tls.Certificate{pqPKI.srvCert},
			ClientCAs:              pqPKI.caPool,
			ClientAuth:             tls.RequireAndVerifyClientCert,
			MinVersion:             tls.VersionTLS13,
			MaxVersion:             tls.VersionTLS13,
			SessionTicketsDisabled: true,
		})
		_, pqAddr := startMockHanzoVMTCPWithTLS(t, srvTLS)

		// 1. Direct remote TCP auto-loading canonical /etc/hanzo/pq-zap-tls bundle.
		tcpClient := NewHanzoVMTCPClient(pqAddr, t.TempDir())
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				caps, err := tcpClient.Capabilities(ctx)
				if err != nil {
					errCh <- err
					return
				}
				if caps.Transport != zapTCPTransport || caps.Protocol != zapWireProtocol {
					errCh <- errors.New("unexpected capabilities over Pure-PQ mTLS")
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent Pure-PQ mTLS TCP call failed: %v", err)
		}

		// 2. zt://vm path succeeds over Pure-PQ mTLS and rejects plaintext zt peer.
		ztGood := newHanzoVMZTClient(defaultHanzoVMZTService, t.TempDir(), func(ctx context.Context, svc string) (net.Conn, error) {
			if svc != defaultHanzoVMZTService {
				return nil, errors.New("unexpected ZT service: " + svc)
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", pqAddr)
		}, nil)
		caps, err := ztGood.Capabilities(ctx)
		if err != nil || caps.Transport != zapTCPTransport {
			t.Fatalf("zt://vm Pure-PQ mTLS Capabilities = (%+v, %v), want ok", caps, err)
		}

		_, plainAddr := startMockHanzoVMTCPPlaintext(t)
		ztPlain := newHanzoVMZTClient(defaultHanzoVMZTService, t.TempDir(), func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", plainAddr)
		}, nil)
		if _, err := ztPlain.Capabilities(ctx); err == nil {
			t.Fatal("expected zt://vm plaintext peer to be rejected fail-closed")
		}
	})
}
