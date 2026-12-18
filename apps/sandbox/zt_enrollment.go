package sandbox

import (
	"bytes"
	"crypto"
	"crypto/x509"
	encpem "encoding/pem"
	"errors"
)

// verifyZTEnrollment checks the controller's leaf-first response before the
// identity can reach a tunnel Secret. The OTT signer copies the CSR subject.
// Only the controller CA bundle supplies trust anchors.
func verifyZTEnrollment(certPEM, caPEM, identityID string, requested crypto.PublicKey) error {
	chain, err := parseZTEnrollmentPEM(certPEM)
	if err != nil {
		return err
	}
	leaf := chain[0]
	if leaf.IsCA || identityID == "" || leaf.Subject.CommonName != identityID {
		return errors.New("wrong identity")
	}
	spki, err := x509.MarshalPKIXPublicKey(requested)
	if err != nil || !bytes.Equal(leaf.RawSubjectPublicKeyInfo, spki) {
		return errors.New("wrong public key")
	}
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return errors.New("client signing is not permitted")
	}

	cas, err := parseZTEnrollmentPEM(caPEM)
	if err != nil {
		return errors.New("invalid controller CA bundle")
	}
	opts := x509.VerifyOptions{
		Roots:         x509.NewCertPool(),
		Intermediates: x509.NewCertPool(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	for _, ca := range cas {
		if ca.IsCA {
			opts.Roots.AddCert(ca)
		}
	}
	for _, issuer := range chain[1:] {
		if !issuer.IsCA {
			return errors.New("unexpected non-CA in certificate chain")
		}
		opts.Intermediates.AddCert(issuer)
	}
	if _, err := leaf.Verify(opts); err != nil {
		return errors.New("client certificate verification failed")
	}
	return nil
}

// Bound each decode to one block. pem.Decode otherwise skips malformed
// leading blocks and can silently select a different leaf than the tunnel.
func parseZTEnrollmentPEM(bundle string) ([]*x509.Certificate, error) {
	const end = "-----END CERTIFICATE-----"
	var certs []*x509.Certificate
	for data := bytes.TrimSpace([]byte(bundle)); ; {
		i := bytes.Index(data, []byte(end))
		if i < 0 || !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, errors.New("expected PEM certificate")
		}
		n := i + len(end)
		if bytes.Count(data[:i], []byte("-----BEGIN")) != 1 || (n < len(data) && data[n] != '\n' && data[n] != '\r') {
			return nil, errors.New("invalid PEM boundary")
		}
		block, rest := encpem.Decode(data[:n])
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(rest) != 0 {
			return nil, errors.New("invalid PEM certificate")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid X.509 certificate")
		}
		certs = append(certs, cert)
		data = bytes.TrimSpace(data[n:])
		if len(data) == 0 {
			return certs, nil
		}
	}
}
