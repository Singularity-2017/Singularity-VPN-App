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

type auto_cp struct {
	*fake_control_plane
	on_fetch func(protocol, node_id string) (api.Vpn_config, error)
}

func (c *auto_cp) Fetch_config(ctx context.Context, token, client_id, protocol, node_id, mode string) (api.Vpn_config, error) {
	if c.on_fetch != nil {
		return c.on_fetch(protocol, node_id)
	}
	return c.fake_control_plane.Fetch_config(ctx, token, client_id, protocol, node_id, mode)
}

type auto_relay_cp struct {
	*fake_control_plane
	route_calls []string
	route_cfg   api.Vpn_config
	route_err   error
}

func (r *auto_relay_cp) Fetch_config_route(ctx context.Context, token, client_id, protocol, node_id, mode, route string) (api.Vpn_config, error) {
	r.route_calls = append(r.route_calls, protocol+"@"+node_id+":"+route)
	return r.route_cfg, r.route_err
}

type auto_proto struct {
	*fake_protocol
	on_connect func(ctx context.Context, cfg protocols.Connection_config) error
}

func (p *auto_proto) Connect(ctx context.Context, cfg protocols.Connection_config) error {
	if p.on_connect != nil {
		if err := p.on_connect(ctx, cfg); err != nil {
			return err
		}
	}
	return p.fake_protocol.Connect(ctx, cfg)
}

type auto_registry map[string]protocols.Protocol

func (r auto_registry) Get(name string) (protocols.Protocol, error) {
	if p, ok := r[name]; ok {
		return p, nil
	}
	return nil, errors.New("unknown protocol")
}

func (r auto_registry) Available() []protocols.Protocol {
	out := make([]protocols.Protocol, 0, len(r))
	for _, p := range r {
		out = append(out, p)
	}
	return out
}

func build_auto_manager(env *test_env, cp Control_plane, regs protocols.Manager) *Manager {
	manager, err := New_manager(Dependencies{
		Control_plane:  cp,
		Token:          env.token,
		Protocols:      regs,
		Prober:         env.prober,
		Policy:         env.policy,
		Store:          env.store,
		Bus:            env.bus,
		Now:            env.clock.Now,
		New_session_id: env.ids.next,
		Config:         env.config,
	})
	if err != nil {
		env.t.Fatalf("New_manager() error = %v", err)
	}
	return manager
}

func Test_recovery_prefers_other_node_before_other_protocols_on_failed_node(t *testing.T) {
	env := new_test_env(t)
	env.store.state.Client_id = "c-1"
	env.control_plane.recommend_result = api.Recommendation{
		Node_id:  "de-v",
		Protocol: "amneziawg",
		Route:    "direct",
		Alternatives: []api.Alternative{
			{Node: "de-v", Protocol: "wireguard", State: "unknown"},
			{Node: "de-v", Protocol: "openvpn", State: "unknown"},
			{Node: "de-x", Protocol: "amneziawg", State: "unknown"},
		},
	}

	var fetched []string
	cp := &auto_cp{
		fake_control_plane: env.control_plane,
		on_fetch: func(protocol, node_id string) (api.Vpn_config, error) {
			fetched = append(fetched, protocol+"@"+node_id)
			return api.Vpn_config{
				Config:     protocol + "@" + node_id,
				Protocol:   protocol,
				Mode:       "vpn",
				Route:      "direct",
				Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			}, nil
		},
	}

	var connected []string
	make_proto := func(name string) protocols.Protocol {
		return &auto_proto{
			fake_protocol: &fake_protocol{name: name},
			on_connect: func(ctx context.Context, cfg protocols.Connection_config) error {
				connected = append(connected, string(cfg.Data))
				if string(cfg.Data) == "amneziawg@de-x" {
					return nil
				}
				return errors.New("node down")
			},
		}
	}
	regs := auto_registry{
		"amneziawg": make_proto("amneziawg"),
		"wireguard": make_proto("wireguard"),
		"openvpn":   make_proto("openvpn"),
	}

	// Simulate an active held session on amneziawg@de-v that just failed.
	manager := build_auto_manager(env, cp, regs)
	manager.mode = Mode_auto
	manager.local_state = env.store.state
	manager.has_recommended = true
	manager.recommended = env.control_plane.recommend_result
	manager.alternatives = []recovery.Target{
		{Node_id: "de-v", Protocol: "wireguard"},
		{Node_id: "de-v", Protocol: "openvpn"},
		{Node_id: "de-x", Protocol: "amneziawg"},
	}
	manager.current = recovery.Target{Node_id: "de-v", Protocol: "amneziawg"}
	manager.note_held(manager.current)
	manager.set_state(State_connecting)
	manager.set_state(State_connected)
	manager.policy.Record_failure(env.clock.Now(), manager.current)

	manager.op_mu.Lock()
	manager.escalate(context.Background(), env.clock.Now(), recovery.Reason_hard_fail)
	manager.op_mu.Unlock()

	if manager.State() != State_connected {
		t.Fatalf("State() = %v, want State_connected (fetched=%v connected=%v)", manager.State(), fetched, connected)
	}
	session, ok := manager.Session()
	if !ok || session.Node_id != "de-x" || session.Protocol != "amneziawg" {
		t.Fatalf("session = %+v (ok=%v), want amneziawg@de-x", session, ok)
	}
	if len(fetched) != 1 || fetched[0] != "amneziawg@de-x" {
		t.Fatalf("fetched = %v, want [amneziawg@de-x] without burning budget on de-v", fetched)
	}
}

func Test_connect_tries_relay_grace_after_connect_timeout(t *testing.T) {
	env := new_test_env(t)
	env.config.Connect_timeout = 80 * time.Millisecond
	env.store.state.Client_id = "c-1"
	env.control_plane.recommend_result = api.Recommendation{
		Node_id:  "de-x",
		Protocol: "wireguard",
		Route:    "direct",
	}
	env.control_plane.fetch_config_result = api.Vpn_config{
		Config:     "direct-cfg",
		Protocol:   "wireguard",
		Mode:       "vpn",
		Route:      "direct",
		Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	relay_cp := &auto_relay_cp{
		fake_control_plane: env.control_plane,
		route_cfg: api.Vpn_config{
			Config:     "relay-cfg",
			Protocol:   "wireguard",
			Mode:       "vpn",
			Route:      "relay",
			Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	proto := &auto_proto{
		fake_protocol: &fake_protocol{name: "wireguard"},
		on_connect: func(ctx context.Context, cfg protocols.Connection_config) error {
			if cfg.Route != "relay" {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
	}
	manager := build_auto_manager(env, relay_cp, auto_registry{"wireguard": proto})

	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect() error = %v, want relay grace recovery", err)
	}
	session, ok := manager.Session()
	if !ok || session.Route != "relay" {
		t.Fatalf("session = %+v (ok=%v), want route=relay", session, ok)
	}
	if len(relay_cp.route_calls) != 1 {
		t.Fatalf("route_calls = %v, want 1 relay fetch", relay_cp.route_calls)
	}
}

func Test_failed_auto_connection_reconnects_with_backoff_until_disabled(t *testing.T) {
	env := new_test_env(t)
	env.store.state.Client_id = "c-1"
	env.store.state.Connect_on_start = true
	env.control_plane.recommend_result = api.Recommendation{
		Node_id:  "de-x",
		Protocol: "wireguard",
		Route:    "direct",
	}
	env.control_plane.fetch_config_result = api.Vpn_config{
		Config:     "cfg",
		Protocol:   "wireguard",
		Mode:       "vpn",
		Route:      "direct",
		Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}

	fail_connect := true
	proto := &auto_proto{
		fake_protocol: &fake_protocol{name: "wireguard"},
		on_connect: func(ctx context.Context, cfg protocols.Connection_config) error {
			if fail_connect {
				return errors.New("temporary outage")
			}
			return nil
		},
	}
	env.prober.responses = []prober_response{{sample: diagnostics.Sample{Tunnel_up: true, Internet_ok: true, Dns_ok: true, Rtt: 40 * time.Millisecond}}}

	manager := build_auto_manager(env, env.control_plane, auto_registry{"wireguard": proto})
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err == nil {
		t.Fatal("expected initial connect failure")
	}
	if manager.State() != State_failed {
		t.Fatalf("State() = %v, want State_failed", manager.State())
	}

	// Before 30s nothing retries.
	manager.monitor_tick(context.Background(), env.clock.advance(29*time.Second))
	if manager.State() != State_failed {
		t.Fatalf("State() before 30s = %v, want State_failed", manager.State())
	}

	// At 30s it retries and still fails -> backoff grows to 60s.
	manager.monitor_tick(context.Background(), env.clock.advance(time.Second))
	if manager.State() != State_failed {
		t.Fatalf("State() after first failed retry = %v, want State_failed", manager.State())
	}
	if manager.auto_retry_backoff != 60*time.Second {
		t.Fatalf("backoff = %v, want 60s", manager.auto_retry_backoff)
	}

	// Now network comes back: at +59s it still waits; at +60s it reconnects.
	fail_connect = false
	manager.monitor_tick(context.Background(), env.clock.advance(59*time.Second))
	if manager.State() != State_failed {
		t.Fatalf("State() at +59s = %v, want State_failed", manager.State())
	}
	manager.monitor_tick(context.Background(), env.clock.advance(time.Second))
	if manager.State() != State_connected {
		t.Fatalf("State() at +60s = %v, want State_connected", manager.State())
	}

	// Turning Connect_on_start off after failure prevents any auto-retry.
	fail_connect = true
	if err := manager.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err == nil {
		t.Fatal("expected failure")
	}
	if err := manager.Set_connect_on_start(false); err != nil {
		t.Fatalf("Set_connect_on_start(false): %v", err)
	}
	fail_connect = false
	manager.monitor_tick(context.Background(), env.clock.advance(5*time.Minute))
	if manager.State() != State_failed {
		t.Fatalf("State() with Connect_on_start=false = %v, want State_failed", manager.State())
	}
}
