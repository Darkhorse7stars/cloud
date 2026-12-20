package coord

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
)

func TestPeerTLS_PurePQMLKEM1024AndMLDSA65(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	serverCoord := &Coord{secret: secret, self: Member{ID: "pod-a"}}
	clientCoord := &Coord{secret: secret, self: Member{ID: "pod-b"}}

	srvCfg, err := serverCoord.ServerTLS()
	if err != nil {
		t.Fatalf("ServerTLS: %v", err)
	}
	cliCfg, err := clientCoord.ClientTLS()
	if err != nil {
		t.Fatalf("ClientTLS: %v", err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvCfg)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	srvErr := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			srvErr <- err
			return
		}
		defer c.Close()
		srvErr <- c.(*tls.Conn).Handshake()
	}()

	conn, err := tls.Dial("tcp", ln.Addr().String(), cliCfg)
	if err != nil {
		t.Fatalf("Pure-PQ peer mTLS dial failed: %v", err)
	}
	st := conn.ConnectionState()
	conn.Close()
	if err := <-srvErr; err != nil {
		t.Fatalf("server handshake failed: %v", err)
	}

	if st.Version != tls.VersionTLS13 {
		t.Fatalf("version = 0x%x, want TLS 1.3", st.Version)
	}
	if st.CurveID != tls.MLKEM1024 {
		t.Fatalf("curve = %v, want pure MLKEM1024", st.CurveID)
	}
	if len(st.PeerCertificates) == 0 || st.PeerCertificates[0].SignatureAlgorithm != x509.MLDSA65 {
		t.Fatalf("peer cert sig alg = %v, want MLDSA65", st.PeerCertificates[0].SignatureAlgorithm)
	}

	// Hybrid X25519MLKEM768-only peer must be rejected fail-closed.
	hybridCli := cliCfg.Clone()
	hybridCli.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	hybridCli.VerifyConnection = nil

	ln2, err := tls.Listen("tcp", "127.0.0.1:0", srvCfg)
	if err != nil {
		t.Fatalf("tls.Listen(2): %v", err)
	}
	defer ln2.Close()
	go func() {
		if c, err := ln2.Accept(); err == nil {
			_ = c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()
	if c, err := tls.Dial("tcp", ln2.Addr().String(), hybridCli); err == nil {
		c.Close()
		t.Fatal("expected hybrid X25519MLKEM768-only peer to be rejected fail-closed")
	}
}
