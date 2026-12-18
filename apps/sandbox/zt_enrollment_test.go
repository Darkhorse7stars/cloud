package sandbox

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	encpem "encoding/pem"
	"math/big"
	"testing"
	"time"
)

// Exercise the verifier independently of the deployed CSR algorithm.
func TestVerifyZTEnrollment(t *testing.T) {
	key := func(params mldsa.Parameters) *mldsa.PrivateKey {
		t.Helper()
		k, err := mldsa.GenerateKey(params)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	issue := func(tmpl, parent *x509.Certificate, subject, issuer *mldsa.PrivateKey) string {
		t.Helper()
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, subject.Public(), issuer)
		if err != nil {
			t.Fatal(err)
		}
		return string(encpem.EncodeToMemory(&encpem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	now := time.Now()
	root := x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	intermediate := root
	intermediate.SerialNumber = big.NewInt(2)
	intermediate.Subject.CommonName = "Issuer"
	const id = "sandbox-test"
	leaf := x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: id},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Minute),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	client := key(mldsa.MLDSA65())
	rootKey := key(mldsa.MLDSA87())
	issuer := key(mldsa.MLDSA65())
	roots := issue(&root, &root, rootKey, rootKey)
	issuerPEM := issue(&intermediate, &root, issuer, rootKey)
	signed := func(template x509.Certificate) string {
		return issue(&template, &intermediate, client, issuer)
	}
	valid := signed(leaf)
	for _, chain := range []string{valid + issuerPEM, issue(&leaf, &root, client, rootKey)} {
		if err := verifyZTEnrollment(chain, roots, id, client.Public()); err != nil {
			t.Fatalf("valid chain refused: %v", err)
		}
	}
	other := key(mldsa.MLDSA87())
	expired, server, ca := leaf, leaf, leaf
	expired.NotBefore, expired.NotAfter = now.Add(-time.Hour), now.Add(-time.Minute)
	server.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	ca.IsCA, ca.BasicConstraintsValid = true, true
	for _, tc := range []struct{ name, chain, bundle, identity string }{
		{"wrong identity", valid + issuerPEM, roots, "other"},
		{"wrong root", valid + issuerPEM + roots, issue(&root, &root, other, other), id},
		{"missing issuer", valid, roots, id},
		{"missing roots", valid + issuerPEM, "", id},
		{"malformed cert", "-----BEGIN CERTIFICATE-----\ninvalid\n-----END CERTIFICATE-----\n" + valid + issuerPEM, roots, id},
		{"junk suffix", valid + issuerPEM + "junk", roots, id},
		{"expired", signed(expired) + issuerPEM, roots, id},
		{"server only", signed(server) + issuerPEM, roots, id},
		{"CA as leaf", signed(ca) + issuerPEM, roots, id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if verifyZTEnrollment(tc.chain, tc.bundle, tc.identity, client.Public()) == nil {
				t.Fatal("accepted invalid enrollment")
			}
		})
	}
}
