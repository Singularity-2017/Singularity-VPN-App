package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"singularity-vpn-app/internal/control_address"
)

func Test_api_client_enforces_and_rotates_spki_pins(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"success":true,"data":{"ok":true}}`))
	}))
	defer srv.Close()

	validPin := control_address.SPKI_pin(srv.Certificate())
	wrongPin := "sha256/" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))

	var activePins atomic.Pointer[[]string]
	initial := []string{wrongPin}
	activePins.Store(&initial)

	client, err := New(Config{
		Base_url: srv.URL,
		Pins:     func() []string { return *activePins.Load() },
		Retries:  0,
	})
	if err != nil {
		t.Fatal(err)
	}

	var out struct{ OK bool }
	if err := client.do(context.Background(), http.MethodGet, "/test", nil, "", nil, &out, false); err == nil {
		t.Fatal("request succeeded with wrong SPKI pin")
	}

	// Rotate to matching pin without recreating Client.
	rotated := []string{wrongPin, validPin}
	activePins.Store(&rotated)
	if err := client.do(context.Background(), http.MethodGet, "/test", nil, "", nil, &out, false); err != nil {
		t.Fatalf("request failed after pin rotation: %v", err)
	}
	if !out.OK {
		t.Fatal("expected decoded response ok=true")
	}
}
