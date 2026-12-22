package control_address

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Max_pins bounds the number of SPKI SHA-256 pins accepted in a manifest or
// stored on disk. Multiple pins enable smooth certificate rotation by listing
// both the active and backup public keys before swapping the server cert.
const Max_pins = 8

// Err_pin_mismatch is returned when a control plane TLS certificate chain does
// not match any configured SPKI pin.
var Err_pin_mismatch = errors.New("control address: server certificate does not match any pinned public key")

// SPKI_pin returns the RFC 7469-style pin ("sha256/<base64>") for cert's
// SubjectPublicKeyInfo bytes.
func SPKI_pin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256/" + base64.StdEncoding.EncodeToString(sum[:])
}

// Split_pins parses a comma-separated list of SPKI pins (for buildinfo).
func Split_pins(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// Normalize_pins validates a list of SPKI SHA-256 pins and removes duplicates.
// One invalid entry refuses the entire list.
func Normalize_pins(pins []string) ([]string, error) {
	if len(pins) > Max_pins {
		return nil, fmt.Errorf("control address: %d pins, at most %d", len(pins), Max_pins)
	}
	var out []string
	for _, raw := range pins {
		encoded, ok := strings.CutPrefix(raw, "sha256/")
		if !ok || encoded == "" {
			return nil, fmt.Errorf("control address: pin %q must use the format sha256/<base64>", raw)
		}
		digest, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(digest) != sha256.Size || base64.StdEncoding.EncodeToString(digest) != encoded {
			return nil, fmt.Errorf("control address: pin %q is not a canonical base64 SHA-256 digest", raw)
		}
		if !contains(out, raw) {
			out = append(out, raw)
		}
	}
	return out, nil
}

// Verify_peer_chain verifies a peer certificate chain against pinned SPKI
// hashes without trusting arbitrary system or domestic CAs.
//
// Either:
//   - the leaf certificate's own SPKI matches a pin (Go's TLS handshake has
//     already proven the peer holds the leaf's private key), or
//   - the leaf verifies under an x509 chain rooted in a pinned intermediate
//     or root certificate from the presented chain.
//
// In both cases the leaf must be within its NotBefore..NotAfter validity window.
func Verify_peer_chain(raw_certs [][]byte, pins []string, now time.Time) error {
	if len(raw_certs) == 0 {
		return Err_pin_mismatch
	}
	certs := make([]*x509.Certificate, 0, len(raw_certs))
	for _, der := range raw_certs {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("control address: invalid peer certificate: %w", err)
		}
		certs = append(certs, cert)
	}
	leaf := certs[0]
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return fmt.Errorf("control address: server certificate is expired or not yet valid")
	}

	pinned := make(map[string]bool, len(pins))
	for _, p := range pins {
		pinned[p] = true
	}
	if pinned[SPKI_pin(leaf)] {
		return nil
	}

	// Support pinning an intermediate/CA cert without accepting forged chains:
	// the leaf must cryptographically verify up to a pinned cert in the chain.
	roots := x509.NewCertPool()
	intermediates := x509.NewCertPool()
	found_pinned_ca := false
	for _, cert := range certs[1:] {
		if pinned[SPKI_pin(cert)] {
			roots.AddCert(cert)
			found_pinned_ca = true
		} else {
			intermediates.AddCert(cert)
		}
	}
	if !found_pinned_ca {
		return Err_pin_mismatch
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		CurrentTime:   now,
		Roots:         roots,
		Intermediates: intermediates,
	}); err != nil {
		return fmt.Errorf("%w: %v", Err_pin_mismatch, err)
	}
	return nil
}

// TLS_config returns a tls.Config enforcing TLS 1.2+ and, when pins is
// non-empty, strict SPKI pinning via Verify_peer_chain.
//
// InsecureSkipVerify is set solely to replace default system-CA verification
// with VerifyPeerCertificate when pins are configured; this allows both
// CA-signed and self-signed/IP certificates while defeating rogue CAs.
func TLS_config(pins []string, now func() time.Time) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(pins) == 0 {
		return cfg
	}
	pinned_copy := append([]string(nil), pins...)
	if now == nil {
		now = time.Now
	}
	cfg.InsecureSkipVerify = true
	cfg.VerifyPeerCertificate = func(raw_certs [][]byte, _ [][]*x509.Certificate) error {
		return Verify_peer_chain(raw_certs, pinned_copy, now())
	}
	return cfg
}
