package control_address

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"log/slog"
	"math/big"
	"testing"
	"time"
)

func self_signed_cert(t *testing.T, cn string, notBefore, notAfter time.Time, isCA bool) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  isCA,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if isCA {
		tmpl.KeyUsage |= x509.KeyUsageCertSign
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func signed_leaf_cert(t *testing.T, cn string, issuer *x509.Certificate, issuerKey *ecdsa.PrivateKey, notBefore, notAfter time.Time) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func Test_normalize_pins(t *testing.T) {
	p1 := "sha256/" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	p2 := "sha256/" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))

	got, err := Normalize_pins([]string{p1, p1, p2})
	if err != nil || len(got) != 2 || got[0] != p1 || got[1] != p2 {
		t.Fatalf("Normalize_pins = %v, %v", got, err)
	}
	if _, err := Normalize_pins([]string{"sha1/" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))}); err == nil {
		t.Error("non-sha256 pin accepted")
	}
	if _, err := Normalize_pins([]string{"sha256/short"}); err == nil {
		t.Error("short pin accepted")
	}
}

func Test_verify_peer_chain_leaf_and_ca_pins(t *testing.T) {
	now := time.Now()
	leaf, _ := self_signed_cert(t, "cp", now.Add(-time.Hour), now.Add(time.Hour), false)
	other, _ := self_signed_cert(t, "attacker", now.Add(-time.Hour), now.Add(time.Hour), false)
	expired, _ := self_signed_cert(t, "expired", now.Add(-2*time.Hour), now.Add(-time.Hour), false)

	pin := SPKI_pin(leaf)
	if err := Verify_peer_chain([][]byte{leaf.Raw}, []string{pin}, now); err != nil {
		t.Fatalf("matching leaf pin rejected: %v", err)
	}
	if err := Verify_peer_chain([][]byte{other.Raw}, []string{pin}, now); err == nil {
		t.Fatal("mismatched leaf pin accepted")
	}
	if err := Verify_peer_chain([][]byte{expired.Raw}, []string{SPKI_pin(expired)}, now); err == nil {
		t.Fatal("expired leaf accepted")
	}

	// CA pinning: genuine leaf signed by pinned CA succeeds; unrelated leaf + pinned CA fails.
	ca, caKey := self_signed_cert(t, "cp-ca", now.Add(-time.Hour), now.Add(time.Hour), true)
	goodLeaf := signed_leaf_cert(t, "cp", ca, caKey, now.Add(-time.Hour), now.Add(time.Hour))
	caPin := SPKI_pin(ca)
	if err := Verify_peer_chain([][]byte{goodLeaf.Raw, ca.Raw}, []string{caPin}, now); err != nil {
		t.Fatalf("valid leaf under pinned CA rejected: %v", err)
	}
	if err := Verify_peer_chain([][]byte{other.Raw, ca.Raw}, []string{caPin}, now); err == nil {
		t.Fatal("forged leaf paired with pinned CA accepted")
	}

	// Hostname validation on CA-pin path.
	sanKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	sanTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "cp.example.org"},
		DNSNames:     []string{"cp.example.org"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	sanDER, err := x509.CreateCertificate(rand.Reader, sanTmpl, ca, &sanKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify_peer_chain_host([][]byte{sanDER, ca.Raw}, []string{caPin}, "cp.example.org", now); err != nil {
		t.Fatalf("valid SAN leaf under pinned CA rejected: %v", err)
	}
	if err := Verify_peer_chain_host([][]byte{sanDER, ca.Raw}, []string{caPin}, "evil.example.org", now); err == nil {
		t.Fatal("mismatched DNSName under pinned CA accepted")
	}
	// Embedded root CA lookup (when root is omitted from wire chain).
	load_embedded_roots()
	embedded_root_table[caPin] = ca
	t.Cleanup(func() { delete(embedded_root_table, caPin) })
	if err := Verify_peer_chain_host([][]byte{sanDER}, []string{caPin}, "cp.example.org", now); err != nil {
		t.Fatalf("embedded pinned root rejected valid leaf: %v", err)
	}
	if err := Verify_peer_chain_host([][]byte{sanDER}, []string{caPin}, "", now); err == nil {
		t.Fatal("empty ServerName accepted under CA pin")
	}
	rogueCA, rogueKey := self_signed_cert(t, "rogue-domestic-ca", now.Add(-time.Hour), now.Add(time.Hour), true)
	rogueLeaf := signed_leaf_cert(t, "cp.example.org", rogueCA, rogueKey, now.Add(-time.Hour), now.Add(time.Hour))
	if err := Verify_peer_chain_host([][]byte{rogueLeaf.Raw, rogueCA.Raw}, []string{caPin}, "cp.example.org", now); err == nil {
		t.Fatal("rogue CA accepted")
	}
}

func Test_embedded_roots_loaded(t *testing.T) {
	pins := Embedded_root_pins()
	if len(pins) != 5 {
		t.Fatalf("expected 5 embedded root CAs, got %d", len(pins))
	}
	if _, err := Normalize_pins(pins); err != nil {
		t.Fatalf("Embedded_root_pins invalid: %v", err)
	}
}

func Test_store_offer_with_pins_preserves_and_replays_safely(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.DiscardHandler)
	pCompiled := "sha256/" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	pNew := "sha256/" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{10}, 32))

	s := Open_with_pins(dir, "https://203.0.113.1/vpn", []string{pCompiled}, logger)
	if got := s.Pins(); len(got) != 1 || got[0] != pCompiled {
		t.Fatalf("compiled pins = %v", got)
	}

	t1 := time.Now().UTC().Truncate(time.Second)
	if _, err := s.Offer_with_pins([]string{"https://203.0.113.2/vpn"}, []string{pNew}, t1); err != nil {
		t.Fatal(err)
	}
	if got := s.Pins(); len(got) != 1 || got[0] != pNew {
		t.Fatalf("stored pins = %v", got)
	}

	// Older manifest cannot roll back pins.
	if _, err := s.Offer_with_pins([]string{"https://203.0.113.3/vpn"}, []string{pCompiled}, t1.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := s.Pins(); len(got) != 1 || got[0] != pNew {
		t.Fatalf("older manifest rolled back pins: %v", got)
	}

	// Newer manifest without pins keeps existing pins intact.
	if _, err := s.Offer_with_pins([]string{"https://203.0.113.4/vpn"}, nil, t1.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := s.Pins(); len(got) != 1 || got[0] != pNew {
		t.Fatalf("empty pins stripped existing pins: %v", got)
	}

	// Reloading from disk preserves pins.
	reloaded := Open(dir, "https://203.0.113.1/vpn", logger)
	if got := reloaded.Pins(); len(got) != 1 || got[0] != pNew {
		t.Fatalf("reloaded pins = %v", got)
	}
}
