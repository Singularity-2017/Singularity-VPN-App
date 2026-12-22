package connection

import (
	"context"
	"errors"
	"testing"
	"time"

	"singularity-vpn-app/internal/api"
	"singularity-vpn-app/internal/diagnostics"
	"singularity-vpn-app/internal/protocols"
	"singularity-vpn-app/internal/recovery"
)

// drop is one short drop on a connected tunnel: a bad sample the next good
// one does not confirm, so the connection never stays degraded long enough
// for the degradation window.
func drop(env *test_env, manager *Manager, gap time.Duration) {
	env.prober.set([]prober_response{{sample: diagnostics.Sample{Tunnel_up: true, Internet_ok: true, Packet_loss: 0.5}}})
	manager.Tick(context.Background(), env.clock.advance(gap))
	env.prober.set([]prober_response{{sample: healthy_sample}})
	manager.Tick(context.Background(), env.clock.advance(30*time.Second))
}

func dropping_env(t *testing.T) (*test_env, *Manager) {
	t.Helper()
	env := new_test_env(t)
	env.protocols.by_name["openvpn"] = &fake_protocol{name: "openvpn"}
	env.control_plane.recommend_result.Alternatives = []api.Alternative{{Node: "de-01", Protocol: "openvpn"}}
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	return env, manager
}

func protocol_now(t *testing.T, manager *Manager) string {
	t.Helper()
	session, ok := manager.Session()
	if !ok {
		t.Fatalf("no session; state %v", manager.State())
	}
	return session.Protocol
}

// A connection that keeps dropping for a moment and coming back was kept
// for hours: no single drop lasts the degradation window. Five drops in
// fifteen minutes move it to another protocol, whatever the person is doing
// on the machine.
func Test_a_connection_that_keeps_dropping_moves_to_another_protocol(t *testing.T) {
	env, manager := dropping_env(t)
	for range 4 {
		drop(env, manager, 2*time.Minute)
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("after four drops on %s; want it kept on wireguard", got)
	}
	drop(env, manager, 2*time.Minute)
	if got := protocol_now(t, manager); got != "openvpn" {
		t.Fatalf("after five drops in fifteen minutes on %s; want openvpn", got)
	}
}

// Drops spread over hours are not a connection that keeps dropping.
func Test_drops_hours_apart_move_nothing(t *testing.T) {
	env, manager := dropping_env(t)
	for range 8 {
		drop(env, manager, time.Hour)
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("after drops an hour apart on %s; want wireguard kept", got)
	}
}

// The protocol switched to dropping as often says the protocol was not the
// cause: the next move waits an hour instead of trading one for another
// every quarter of an hour, each time breaking what the person had open.
func Test_after_a_move_for_drops_the_next_waits_an_hour(t *testing.T) {
	env := new_test_env(t)
	env.protocols.by_name["openvpn"] = &fake_protocol{name: "openvpn"}
	env.protocols.by_name["amneziawg"] = &fake_protocol{name: "amneziawg"}
	env.control_plane.recommend_result.Alternatives = []api.Alternative{{Node: "de-01", Protocol: "openvpn"}, {Node: "de-01", Protocol: "amneziawg"}}
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	moved := protocol_now(t, manager)
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	first := protocol_now(t, manager)
	if first == moved {
		t.Fatalf("five drops in fifteen minutes left the connection on %s", first)
	}
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	if got := protocol_now(t, manager); got != first {
		t.Fatalf("five drops right after a move landed on %s; want %s kept", got, first)
	}
	manager.Tick(context.Background(), env.clock.advance(45*time.Minute))
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	if got := protocol_now(t, manager); got == first {
		t.Fatalf("an hour on, still dropping, kept on %s; want another protocol", got)
	}
}

// During a match nothing moves a working connection on its own: leaving the
// node would end the match.
func Test_drops_during_a_match_move_nothing(t *testing.T) {
	env, manager := dropping_env(t)
	manager.Set_in_match(true)
	for range 6 {
		drop(env, manager, 2*time.Minute)
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("drops during a match moved the connection to %s", got)
	}
}

// What the person picked by hand is not moved.
func Test_drops_on_a_connection_picked_by_hand_move_nothing(t *testing.T) {
	env := new_test_env(t)
	env.protocols.by_name["openvpn"] = &fake_protocol{name: "openvpn"}
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_manual, Node_id: "de-01", Protocol: "wireguard"}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	for range 6 {
		drop(env, manager, 2*time.Minute)
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("drops moved a connection picked by hand to %s", got)
	}
}

// Drops on the network the machine has left say nothing about the one it is
// on now, and are not added to its drops.
func Test_drops_before_a_network_change_do_not_count_after_it(t *testing.T) {
	env, manager := dropping_env(t)
	for range 3 {
		drop(env, manager, 2*time.Minute)
	}
	manager.Network_changed(context.Background(), env.clock.advance(time.Second))
	for range 3 {
		drop(env, manager, time.Minute)
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("drops on two networks added up and moved the connection to %s", got)
	}
}

// A connection that drops now and then still carries traffic. When nothing
// else comes up, the move ends back on it rather than with no connection.
func Test_a_move_for_drops_that_finds_nothing_working_comes_back(t *testing.T) {
	env, manager := dropping_env(t)
	env.protocols.by_name["openvpn"].connect_err = errors.New("no handshake")
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	if state := manager.State(); state != State_connected {
		t.Fatalf("state %v after a move that found nothing; want connected", state)
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("ended on %s; want back on wireguard", got)
	}
}

// The way back is not left to the switch budget: with more alternatives
// failing than the budget allows, the move still ends on the connection it
// left rather than with none.
func Test_a_move_for_drops_comes_back_past_many_failing_alternatives(t *testing.T) {
	env := new_test_env(t)
	alternatives := []api.Alternative{}
	for _, node := range []string{"nl-02", "fi-03", "se-04"} {
		alternatives = append(alternatives, api.Alternative{Node: node, Protocol: "openvpn"})
	}
	env.protocols.by_name["openvpn"] = &fake_protocol{name: "openvpn", connect_err: errors.New("no handshake")}
	env.control_plane.recommend_result.Alternatives = alternatives
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	if state := manager.State(); state != State_connected {
		t.Fatalf("state %v after three alternatives failed; want connected", state)
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("ended on %s; want back on wireguard", got)
	}
}

// A move that found nowhere to go did not happen, and does not hold back the
// next one for an hour.
func Test_a_move_for_drops_with_nowhere_to_go_does_not_spend_the_hour(t *testing.T) {
	env, manager := dropping_env(t)
	manager.policy.Record_failure(env.clock.now, recovery.Target{Node_id: "de-01", Protocol: "openvpn"})
	for range 5 { // all inside the five-minute cooldown
		drop(env, manager, 20*time.Second)
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("moved to %s while it was cooling down", got)
	}
	for range 5 {
		drop(env, manager, time.Minute)
	}
	if got := protocol_now(t, manager); got != "openvpn" {
		t.Fatalf("on %s once the cooldown was over; want openvpn, the refused move spent nothing", got)
	}
}

// The protocol moved to starts with a clean slate: its first bad sample is
// a blip, not a confirmation of the last one on the protocol it left.
func Test_the_first_bad_sample_after_a_move_is_a_blip(t *testing.T) {
	env, manager := dropping_env(t)
	for range 4 {
		drop(env, manager, 2*time.Minute)
	}
	// The fifth drop moves the connection, and the very next sample, on the
	// new protocol, is bad too.
	env.prober.set([]prober_response{{sample: diagnostics.Sample{Tunnel_up: true, Internet_ok: true, Packet_loss: 0.5}}})
	manager.Tick(context.Background(), env.clock.advance(2*time.Minute))
	if got := protocol_now(t, manager); got != "openvpn" {
		t.Fatalf("on %s after the fifth drop; want openvpn", got)
	}
	manager.Tick(context.Background(), env.clock.advance(time.Minute))
	if state := manager.State(); state != State_connected {
		t.Fatalf("state %v after one bad sample on the new protocol; want connected, a blip", state)
	}
}

// The hour between moves is about the network the move was made on; on
// another network the drops are judged afresh.
func Test_a_network_change_lifts_the_hour_between_moves(t *testing.T) {
	env := new_test_env(t)
	env.protocols.by_name["openvpn"] = &fake_protocol{name: "openvpn"}
	env.protocols.by_name["amneziawg"] = &fake_protocol{name: "amneziawg"}
	env.control_plane.recommend_result.Alternatives = []api.Alternative{{Node: "de-01", Protocol: "openvpn"}, {Node: "de-01", Protocol: "amneziawg"}}
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	first := protocol_now(t, manager)
	manager.Network_changed(context.Background(), env.clock.advance(time.Minute))
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	if got := protocol_now(t, manager); got == first {
		t.Fatalf("five drops on a new network kept %s; want another protocol", got)
	}
}

// Single-datagram UDP jitter (e.g. 1 of 8 queries lost) is a visible blip,
// but must not accumulate as connection drops that force switching away from
// a healthy connection.
func Test_isolated_mild_udp_loss_does_not_count_as_connection_drops(t *testing.T) {
	env, manager := dropping_env(t)
	for range 6 {
		env.prober.set([]prober_response{{sample: diagnostics.Sample{Tunnel_up: true, Internet_ok: true, Udp_measured: true, Udp_loss: 1.0 / 8, Rtt: 50 * time.Millisecond}}})
		manager.Tick(context.Background(), env.clock.advance(2*time.Minute))
		env.prober.set([]prober_response{{sample: healthy_sample}})
		manager.Tick(context.Background(), env.clock.advance(30*time.Second))
	}
	if got := protocol_now(t, manager); got != "wireguard" {
		t.Fatalf("mild UDP jitter moved the connection to %s; want wireguard kept", got)
	}
}

// Severe UDP loss (half or more datagrams lost) represents real path disruption
// and must count towards moving the protocol.
func Test_severe_udp_loss_counts_as_connection_drops(t *testing.T) {
	env, manager := dropping_env(t)
	for range 5 {
		env.prober.set([]prober_response{{sample: diagnostics.Sample{Tunnel_up: true, Internet_ok: true, Udp_measured: true, Udp_loss: 0.5, Rtt: 50 * time.Millisecond}}})
		manager.Tick(context.Background(), env.clock.advance(2*time.Minute))
		env.prober.set([]prober_response{{sample: healthy_sample}})
		manager.Tick(context.Background(), env.clock.advance(30*time.Second))
	}
	if got := protocol_now(t, manager); got != "openvpn" {
		t.Fatalf("severe UDP loss left connection on %s; want openvpn", got)
	}
}

func Test_single_syn_resend_and_mild_udp_loss_do_not_hold_degraded_or_drop(t *testing.T) {
	env, manager := dropping_env(t)
	samples := []diagnostics.Sample{
		{Tunnel_up: true, Internet_ok: true, Resent: 0.25, Rtt: 50 * time.Millisecond},
		{Tunnel_up: true, Internet_ok: true, Udp_measured: true, Udp_loss: 1.0 / 8, Rtt: 50 * time.Millisecond},
	}
	for _, s := range samples {
		env.prober.set([]prober_response{{sample: s}})
		for range 6 {
			manager.Tick(context.Background(), env.clock.advance(20*time.Second))
		}
		if got := protocol_now(t, manager); got != "wireguard" {
			t.Fatalf("mild jitter sample %+v moved connection to %s; want wireguard kept", s, got)
		}
		if state := manager.State(); state != State_connected {
			t.Fatalf("mild jitter sample %+v left state %v; want State_connected", s, state)
		}
	}
}

type fake_tcp_openvpn struct {
	*fake_protocol
	prefer_tcp   map[string]bool
	tcp_now      bool
	configs_seen []protocols.Connection_config
}

func (f *fake_tcp_openvpn) Connect(ctx context.Context, config protocols.Connection_config) error {
	f.configs_seen = append(f.configs_seen, config)
	use_tcp := config.Prefer_tcp || (config.Node_id != "" && f.prefer_tcp[config.Node_id])
	delete(f.prefer_tcp, config.Node_id)
	err := f.fake_protocol.Connect(ctx, config)
	if err == nil {
		f.tcp_now = use_tcp
	}
	return err
}

func (f *fake_tcp_openvpn) Prefer_tcp_on(node_id string) bool {
	if node_id == "" || f.tcp_now || (f.prefer_tcp != nil && f.prefer_tcp[node_id]) {
		return false
	}
	if f.prefer_tcp == nil {
		f.prefer_tcp = map[string]bool{}
	}
	f.prefer_tcp[node_id] = true
	return true
}

func wrap_tcp_openvpn(env *test_env, errs ...error) *fake_tcp_openvpn {
	base := &fake_protocol{name: "openvpn", connect_errs: errs}
	ovpn := &fake_tcp_openvpn{fake_protocol: base}
	env.protocols.by_name["openvpn"] = base
	env.protocols.wrap = func(p *fake_protocol) protocols.Protocol {
		if p == base {
			return ovpn
		}
		return p
	}
	return ovpn
}

func Test_openvpn_switches_to_tcp_on_repeated_drops_before_other_protocols(t *testing.T) {
	env := new_test_env(t)
	ovpn := wrap_tcp_openvpn(env)
	env.store.state.Client_id = "client-1"
	env.control_plane.recommend_result = api.Recommendation{
		Node_id:  "de-01",
		Protocol: "openvpn",
		Alternatives: []api.Alternative{
			{Node: "de-01", Protocol: "wireguard"},
		},
	}
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	wg_calls_before := env.protocol.connect_calls
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	if got := protocol_now(t, manager); got != "openvpn" {
		t.Fatalf("after 5 drops moved to %s; want openvpn TCP on same node", got)
	}
	if !ovpn.tcp_now || ovpn.connect_calls != 2 {
		t.Fatalf("ovpn.tcp_now=%v connect_calls=%d; want TCP switched in 2 connects", ovpn.tcp_now, ovpn.connect_calls)
	}
	if env.protocol.connect_calls != wg_calls_before {
		t.Fatalf("wireguard was tried %d times; expected OpenVPN TCP first", env.protocol.connect_calls-wg_calls_before)
	}
}

func Test_openvpn_prefers_tcp_immediately_when_udp_troubled_in_evidence(t *testing.T) {
	env := new_test_env(t)
	ovpn := wrap_tcp_openvpn(env)
	env.store.state.Client_id = "client-1"
	env.control_plane.recommend_result = api.Recommendation{
		Node_id:  "de-01",
		Protocol: "openvpn",
		Evidence: []api.Connection_evidence{
			{Node_id: "de-01", Protocol: "amneziawg", Mode: "full", Source: "app", Attempts: 4, Failures: 3},
		},
	}
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if len(ovpn.configs_seen) != 1 || !ovpn.configs_seen[0].Prefer_tcp {
		t.Fatalf("configs_seen = %+v; want Prefer_tcp=true from UDP evidence", ovpn.configs_seen)
	}
}

func Test_openvpn_tcp_switch_failure_never_wedges_in_switching(t *testing.T) {
	// Case 1: TCP connect fails, UDP fallback succeeds -> restored to State_connected.
	env := new_test_env(t)
	ovpn := wrap_tcp_openvpn(env, nil, errors.New("tcp blocked"), nil)
	env.store.state.Client_id = "client-1"
	env.control_plane.recommend_result = api.Recommendation{Node_id: "de-01", Protocol: "openvpn"}
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	for range 5 {
		drop(env, manager, 2*time.Minute)
	}
	if manager.State() != State_connected || protocol_now(t, manager) != "openvpn" || ovpn.tcp_now {
		t.Fatalf("state=%v tcp_now=%v; want State_connected restored on UDP", manager.State(), ovpn.tcp_now)
	}

	// Case 2: Both TCP switch and UDP restore fail with nowhere else to go -> State_failed (never stuck in State_switching).
	env2 := new_test_env(t)
	_ = wrap_tcp_openvpn(env2, nil, errors.New("tcp down"), errors.New("udp down"))
	env2.store.state.Client_id = "client-1"
	env2.control_plane.recommend_result = api.Recommendation{Node_id: "de-01", Protocol: "openvpn"}
	manager2 := env2.build()
	if err := manager2.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	for range 5 {
		drop(env2, manager2, 2*time.Minute)
	}
	if manager2.State() != State_failed {
		t.Fatalf("state=%v after both TCP and UDP failed; want State_failed, not wedged in State_switching", manager2.State())
	}
}

func Test_openvpn_tcp_initial_failure_falls_back_to_udp(t *testing.T) {
	// TCP connect comes up (Prefer_tcp=true) yet verification fails -> falls back
	// immediately to UDP (Prefer_tcp=false) on the same node, and does not
	// retry TCP on that node until Network_changed.
	env := new_test_env(t)
	ovpn := wrap_tcp_openvpn(env)
	env.store.state.Client_id = "client-1"
	env.control_plane.recommend_result = api.Recommendation{
		Node_id:  "de-01",
		Protocol: "openvpn",
		Evidence: []api.Connection_evidence{
			{Node_id: "de-01", Protocol: "amneziawg", Mode: "full", Source: "app", Attempts: 4, Failures: 3},
		},
	}
	env.prober.set([]prober_response{
		{sample: diagnostics.Sample{Tunnel_up: true, Internet_ok: false}},
		{sample: diagnostics.Sample{Tunnel_up: true, Internet_ok: true, Rtt: 30 * time.Millisecond}},
	})
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v; want UDP fallback to succeed", err)
	}
	if manager.State() != State_connected || ovpn.tcp_now {
		t.Fatalf("state=%v tcp_now=%v; want State_connected over UDP", manager.State(), ovpn.tcp_now)
	}
	if len(ovpn.configs_seen) != 2 || !ovpn.configs_seen[0].Prefer_tcp || ovpn.configs_seen[1].Prefer_tcp {
		t.Fatalf("configs_seen = %+v; want [Prefer_tcp=true, Prefer_tcp=false]", ovpn.configs_seen)
	}
}
