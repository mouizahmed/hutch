package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"
)

func TestNewCAAndParseCA(t *testing.T) {
	ca, keyPEM, err := NewCA()
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	if ca.Cert == nil || ca.Key == nil || len(ca.PEM) == 0 {
		t.Fatal("NewCA returned incomplete CA")
	}
	if !ca.Cert.IsCA || ca.Cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Fatal("NewCA cert is not a valid signing CA")
	}
	parsed, err := ParseCA(ca.PEM, keyPEM)
	if err != nil {
		t.Fatalf("ParseCA: %v", err)
	}
	if Fingerprint(parsed.Cert) != Fingerprint(ca.Cert) {
		t.Fatal("parsed CA fingerprint mismatch")
	}
}

func TestParseCARejectsInvalid(t *testing.T) {
	ca1, _, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	_, keyPEM2, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	// Mismatched key.
	if _, err := ParseCA(ca1.PEM, keyPEM2); err == nil {
		t.Fatal("ParseCA accepted mismatched private key")
	}

	// Non-CA certificate.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		t.Fatal(err)
	}
	nonCATmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "not-a-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  false,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	nonCADER, err := x509.CreateCertificate(rand.Reader, nonCATmpl, nonCATmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	nonCAPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: nonCADER})
	if _, err := ParseCA(nonCAPEM, keyPEM); err == nil {
		t.Fatal("ParseCA accepted non-CA certificate")
	}

	// CA certificate without KeyUsageCertSign.
	noCertSignTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "ca-no-sign"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	noCertSignDER, err := x509.CreateCertificate(rand.Reader, noCertSignTmpl, noCertSignTmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	noCertSignPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: noCertSignDER})
	if _, err := ParseCA(noCertSignPEM, keyPEM); err == nil {
		t.Fatal("ParseCA accepted CA certificate without KeyUsageCertSign")
	}
}

func TestServerCert(t *testing.T) {
	ca, _, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.ServerCert([]string{"lead.example.com", "127.0.0.1"})
	if err != nil {
		t.Fatalf("ServerCert: %v", err)
	}
	if cert.Leaf == nil {
		t.Fatal("ServerCert did not populate Leaf")
	}
	if !cert.Leaf.NotAfter.After(time.Now()) {
		t.Fatalf("ServerCert Leaf.NotAfter = %v, want future time", cert.Leaf.NotAfter)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	if _, err := cert.Leaf.Verify(x509.VerifyOptions{
		DNSName:   "lead.example.com",
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Fatalf("verify DNS SAN: %v", err)
	}
	if len(cert.Leaf.IPAddresses) != 1 || !cert.Leaf.IPAddresses[0].Equal(net.ParseIP("127.0.0.1")) {
		t.Fatalf("IPAddresses = %v, want [127.0.0.1]", cert.Leaf.IPAddresses)
	}
}

func TestSignWorker(t *testing.T) {
	ca, _, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	_, csrPEM, err := NewWorkerKey("worker-1")
	if err != nil {
		t.Fatalf("NewWorkerKey: %v", err)
	}
	certPEM, err := ca.SignWorker(csrPEM, "worker-id-123")
	if err != nil {
		t.Fatalf("SignWorker: %v", err)
	}
	cert, err := ParseCert(certPEM)
	if err != nil {
		t.Fatalf("ParseCert: %v", err)
	}
	if cert.Subject.CommonName != "worker-id-123" {
		t.Fatalf("CommonName = %q, want worker-id-123", cert.Subject.CommonName)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		t.Fatalf("verify worker cert: %v", err)
	}
	if _, err := ca.SignWorker([]byte("not a csr"), "worker-id-123"); err == nil {
		t.Fatal("SignWorker accepted invalid CSR")
	}
}
