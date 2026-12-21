package update

import (
	"context"
	"crypto/ed25519"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fixed is a control plane source that always names base; empty names none.
func fixed(base string) func() []string {
	return func() []string {
		if base == "" {
			return nil
		}
		return []string{base}
	}
}

type offer struct {
	list        []string
	released_at time.Time
}

func listen_for_offers(h *harness) *[]offer {
	var heard []offer
	h.updater.config.Offer_control_planes = func(list []string, released_at time.Time) {
		heard = append(heard, offer{list, released_at})
	}
	return &heard
}

func Test_a_verified_manifest_offers_its_control_planes(t *testing.T) {
	public, private := new_key(t)
	moved := []string{"http://203.0.113.7/vpn"}
	released := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	r := make_release(t, private, "v1.0.0", func(m *Manifest) {
		m.Control_planes = moved
		m.Released_at = released
	})
	mirror := serve(t, &r, nil)
	h := new_harness(t, "v1.0.0", []ed25519.PublicKey{public}, "", mirror.URL)
	heard := listen_for_offers(h)

	if _, err := h.updater.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*heard) != 1 || !reflect.DeepEqual((*heard)[0].list, moved) || !(*heard)[0].released_at.Equal(released) {
		t.Fatalf("offers = %+v, want one with %v at %v", *heard, moved, released)
	}
}

// The whole point: an address nobody signed never reaches the store.
func Test_an_unverified_manifest_offers_nothing(t *testing.T) {
	public, _ := new_key(t)
	_, stranger := new_key(t)
	r := make_release(t, stranger, "v1.1.0", func(m *Manifest) {
		m.Control_planes = []string{"http://192.0.2.66/vpn"}
	})
	mirror := serve(t, &r, nil)
	h := new_harness(t, "v1.0.0", []ed25519.PublicKey{public}, "", mirror.URL)
	heard := listen_for_offers(h)

	h.updater.Check(context.Background())
	if len(*heard) != 0 {
		t.Fatalf("offers = %+v, want none", *heard)
	}
}

func Test_a_manifest_older_than_this_build_offers_nothing(t *testing.T) {
	public, private := new_key(t)
	r := make_release(t, private, "v0.9.0", func(m *Manifest) {
		m.Control_planes = []string{"http://192.0.2.66/vpn"}
	})
	mirror := serve(t, &r, nil)
	h := new_harness(t, "v1.0.0", []ed25519.PublicKey{public}, "", mirror.URL)
	heard := listen_for_offers(h)

	h.updater.Check(context.Background())
	if len(*heard) != 0 {
		t.Fatalf("offers = %+v, want none", *heard)
	}
}

// After a move the updater asks the control plane at its current address,
// not the compiled one; every current address is a channel.
func Test_every_current_control_plane_address_is_a_channel(t *testing.T) {
	public, private := new_key(t)
	r := make_release(t, private, "v1.1.0", nil)
	gone := serve(t, nil, nil)
	moved := serve(t, &r, nil)
	h := new_harness(t, "v1.0.0", []ed25519.PublicKey{public}, "", "")
	h.updater.config.Control_planes = func() []string { return []string{gone.URL, moved.URL} }

	staged, err := h.updater.Check(context.Background())
	if err != nil || !staged {
		t.Fatalf("Check = %v, %v; want staged from the second address", staged, err)
	}
}

// A control plane that stops answering may have moved; the next check then
// comes early, so the signed list of where it went is fetched from the
// mirrors within minutes instead of hours.
func Test_a_long_silence_brings_the_check_forward_once_an_hour(t *testing.T) {
	public, _ := new_key(t)
	h := new_harness(t, "v1.0.0", []ed25519.PublicKey{public}, "", "")
	u := h.updater
	start := h.now

	u.Control_plane_answered(false)
	h.now = start.Add(29 * time.Minute)
	u.Control_plane_answered(false)
	if u.early.Load() {
		t.Fatal("early check after 29 minutes of silence, want 30")
	}
	h.now = start.Add(30 * time.Minute)
	u.Control_plane_answered(false)
	if !u.early.Swap(false) {
		t.Fatal("no early check after 30 minutes of silence")
	}
	h.now = start.Add(89 * time.Minute)
	u.Control_plane_answered(false)
	if u.early.Load() {
		t.Fatal("a second early check within the hour")
	}
	h.now = start.Add(90 * time.Minute)
	u.Control_plane_answered(false)
	if !u.early.Load() {
		t.Fatal("no early check an hour after the first")
	}
}

func Test_an_answer_ends_the_silence(t *testing.T) {
	public, _ := new_key(t)
	h := new_harness(t, "v1.0.0", []ed25519.PublicKey{public}, "", "")
	u := h.updater
	start := h.now

	u.Control_plane_answered(false)
	h.now = start.Add(20 * time.Minute)
	u.Control_plane_answered(true)
	h.now = start.Add(40 * time.Minute)
	u.Control_plane_answered(false)
	if u.early.Load() {
		t.Fatal("silence counted across an answer")
	}
}

// Update errors reach the log and the journal; channel names must not
// carry the control plane's address.
func Test_control_plane_channels_are_named_without_the_address(t *testing.T) {
	h := new_harness(t, "v1.0.0", nil, "", "")
	h.updater.config.Control_planes = func() []string { return []string{"http://203.0.113.7/vpn", "http://192.0.2.4/vpn"} }
	channels := h.updater.channels(State{})
	if len(channels) != 2 {
		t.Fatalf("%d channels, want 2", len(channels))
	}
	for _, c := range channels {
		if strings.Contains(c.Name, "203.0.113.7") || strings.Contains(c.Name, "192.0.2.4") {
			t.Errorf("channel name %q carries the address", c.Name)
		}
	}
}

func Test_verified_manifest_offers_control_plane_pins_and_isolates_mirror_tls(t *testing.T) {
	public, private := new_key(t)
	moved := []string{"https://203.0.113.7/vpn"}
	pins := []string{"sha256/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}
	released := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	r := make_release(t, private, "v1.0.0", func(m *Manifest) {
		m.Control_planes = moved
		m.Control_plane_pins = pins
		m.Released_at = released
	})
	mirror := serve(t, &r, nil)
	h := new_harness(t, "v1.0.0", []ed25519.PublicKey{public}, "", mirror.URL)
	h.updater.config.Control_plane_pins = func() []string { return pins }

	var gotList, gotPins []string
	var gotTime time.Time
	h.updater.config.Offer_control_planes_with_pins = func(list, p []string, rel time.Time) {
		gotList, gotPins, gotTime = list, p, rel
	}

	if _, err := h.updater.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotList, moved) || !reflect.DeepEqual(gotPins, pins) || !gotTime.Equal(released) {
		t.Fatalf("got list=%v pins=%v time=%v", gotList, gotPins, gotTime)
	}
	// Mirror channels must keep the unpinned HTTP client; CP channels must receive pins.
	if h.updater.client_for(Mirror_channel(mirror.URL)) != h.updater.config.Http_client {
		t.Error("mirror channel unexpectedly received control plane TLS pins")
	}
	if h.updater.client_for(Control_plane_channel(moved[0], 1)) == h.updater.config.Http_client {
		t.Error("control plane channel did not receive pinned HTTP client")
	}
}
