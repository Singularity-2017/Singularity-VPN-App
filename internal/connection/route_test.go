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

type relay_control_plane struct {
	*fake_control_plane
	route_calls []string
	route_cfg   api.Vpn_config
	route_err   error
}

func (r *relay_control_plane) Fetch_config_route(ctx context.Context, token, client_id, protocol, node_id, mode, route string) (api.Vpn_config, error) {
	r.route_calls = append(r.route_calls, protocol+"@"+node_id+":"+route)
	return r.route_cfg, r.route_err
}

type recording_protocol struct {
	*fake_protocol
	configs []protocols.Connection_config
}

func (p *recording_protocol) Connect(ctx context.Context, config protocols.Connection_config) error {
	p.configs = append(p.configs, config)
	return p.fake_protocol.Connect(ctx, config)
}

type single_registry struct{ p protocols.Protocol }

func (r single_registry) Get(name string) (protocols.Protocol, error) {
	if r.p.Name() == name {
		return r.p, nil
	}
	return nil, errors.New("unknown protocol")
}

func (r single_registry) Available() []protocols.Protocol { return []protocols.Protocol{r.p} }

func Test_session_carries_route_from_fetched_config(t *testing.T) {
	env := new_test_env(t)
	env.store.state.Client_id = "c-1"
	env.control_plane.fetch_config_result = api.Vpn_config{
		Config:     "cfg",
		Protocol:   "wireguard",
		Mode:       "vpn",
		Route:      "relay",
		Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	manager := env.build()
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	session, ok := manager.Session()
	if !ok {
		t.Fatal("expected an active session")
	}
	if session.Route != "relay" {
		t.Fatalf("Session.Route = %q, want %q", session.Route, "relay")
	}
}

func Test_connect_switches_immediately_to_relay_on_direct_failure(t *testing.T) {
	env := new_test_env(t)
	env.store.state.Client_id = "c-1"
	env.control_plane.fetch_config_result = api.Vpn_config{
		Config:     "direct-cfg",
		Protocol:   "wireguard",
		Mode:       "vpn",
		Route:      "direct",
		Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	relay_cp := &relay_control_plane{
		fake_control_plane: env.control_plane,
		route_cfg: api.Vpn_config{
			Config:     "relay-cfg",
			Protocol:   "wireguard",
			Mode:       "vpn",
			Route:      "relay",
			Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	rec_proto := &recording_protocol{fake_protocol: env.protocol}
	env.protocol.connect_errs = []error{errors.New("direct blocked")}

	manager, err := New_manager(Dependencies{
		Control_plane:  relay_cp,
		Token:          env.token,
		Protocols:      single_registry{p: rec_proto},
		Prober:         env.prober,
		Policy:         env.policy,
		Store:          env.store,
		Bus:            env.bus,
		Now:            env.clock.Now,
		New_session_id: env.ids.next,
		Config:         env.config,
	})
	if err != nil {
		t.Fatalf("New_manager: %v", err)
	}
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if len(relay_cp.route_calls) != 1 || relay_cp.route_calls[0] != "wireguard@de-01:relay" {
		t.Fatalf("route_calls = %v, want [wireguard@de-01:relay]", relay_cp.route_calls)
	}
	session, ok := manager.Session()
	if !ok || session.Route != "relay" || session.Node_id != "de-01" || session.Protocol != "wireguard" {
		t.Fatalf("session = %+v (ok=%v), want de-01/wireguard over relay", session, ok)
	}
	if len(rec_proto.configs) != 2 || string(rec_proto.configs[1].Data) != "relay-cfg" || rec_proto.configs[1].Route != "relay" {
		t.Fatalf("configs = %+v, want [direct-cfg, relay-cfg]", rec_proto.configs)
	}
}

func Test_lost_direct_tunnel_switches_to_relay_on_same_node_and_protocol(t *testing.T) {
	env := new_test_env(t)
	env.store.state.Client_id = "c-1"
	env.control_plane.fetch_config_result = api.Vpn_config{
		Config:     "direct-cfg",
		Protocol:   "wireguard",
		Mode:       "vpn",
		Route:      "direct",
		Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	relay_cp := &relay_control_plane{
		fake_control_plane: env.control_plane,
		route_cfg: api.Vpn_config{
			Config:     "relay-cfg",
			Protocol:   "wireguard",
			Mode:       "vpn",
			Route:      "relay",
			Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	manager, err := New_manager(Dependencies{
		Control_plane: relay_cp,
		Token:         env.token,
		Protocols:     env.protocols,
		Prober:        env.prober,
		Policy:        env.policy,
		Store:         env.store,
		Bus:           env.bus,
		Now:            env.clock.Now,
		New_session_id: env.ids.next,
		Config:         env.config,
	})
	if err != nil {
		t.Fatalf("New_manager: %v", err)
	}
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	env.prober.set([]prober_response{
		{sample: diagnostics.Sample{Tunnel_up: false}},
		{sample: healthy_sample},
	})
	manager.Tick(context.Background(), env.clock.advance(5*time.Second))

	if len(relay_cp.route_calls) != 1 || relay_cp.route_calls[0] != "wireguard@de-01:relay" {
		t.Fatalf("route_calls = %v, want [wireguard@de-01:relay]", relay_cp.route_calls)
	}
	session, ok := manager.Session()
	if !ok || session.Route != "relay" {
		t.Fatalf("session = %+v (ok=%v), want route=relay", session, ok)
	}
}

func Test_relay_unavailable_or_ignored_falls_through_cleanly(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  api.Vpn_config
		err  error
	}{
		{name: "relay_unavailable", err: &api.Error{Status: 503, Code: api.Code_relay_unavailable, Message: "no relay"}},
		{name: "old_cp_ignores_route", cfg: api.Vpn_config{Config: "direct-cfg", Protocol: "wireguard", Mode: "vpn", Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := new_test_env(t)
			env.store.state.Client_id = "c-1"
			env.control_plane.fetch_config_result = api.Vpn_config{
				Config:     "direct-cfg",
				Protocol:   "wireguard",
				Mode:       "vpn",
				Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			}
			relay_cp := &relay_control_plane{
				fake_control_plane: env.control_plane,
				route_cfg:          tc.cfg,
				route_err:          tc.err,
			}
			env.protocol.connect_errs = []error{errors.New("direct failed")}
			manager, err := New_manager(Dependencies{
				Control_plane: relay_cp,
				Token:         env.token,
				Protocols:     env.protocols,
				Prober:        env.prober,
				Policy:        env.policy,
				Store:         env.store,
				Bus:           env.bus,
				Now:            env.clock.Now,
				New_session_id: env.ids.next,
				Config:         env.config,
			})
			if err != nil {
				t.Fatalf("New_manager: %v", err)
			}
			if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err == nil {
				t.Fatal("expected Connect to fail without relay or alternatives")
			}
			if len(relay_cp.route_calls) != 1 {
				t.Fatalf("route_calls = %v, want 1", relay_cp.route_calls)
			}
			if env.protocol.connect_calls != 1 {
				t.Fatalf("connect_calls = %d, want 1 (must not retry ignored direct config)", env.protocol.connect_calls)
			}
		})
	}
}

func Test_switch_attempt_tries_relay_before_failing_target(t *testing.T) {
	env := new_test_env(t)
	env.store.state.Client_id = "c-1"
	env.control_plane.fetch_config_result = api.Vpn_config{
		Config:     "direct-cfg",
		Protocol:   "wireguard",
		Mode:       "vpn",
		Route:      "direct",
		Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	relay_cp := &relay_control_plane{
		fake_control_plane: env.control_plane,
		route_cfg: api.Vpn_config{
			Config:     "relay-cfg",
			Protocol:   "wireguard",
			Mode:       "vpn",
			Route:      "relay",
			Expires_at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	env.protocol.connect_errs = []error{nil, errors.New("direct switch failed")}
	manager, err := New_manager(Dependencies{
		Control_plane:  relay_cp,
		Token:          env.token,
		Protocols:      env.protocols,
		Prober:         env.prober,
		Policy:         env.policy,
		Store:          env.store,
		Bus:            env.bus,
		Now:            env.clock.Now,
		New_session_id: env.ids.next,
		Config:         env.config,
	})
	if err != nil {
		t.Fatalf("New_manager: %v", err)
	}
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := manager.Switch(context.Background(), recovery.Target{Node_id: "de-01", Protocol: "wireguard"}); err != nil {
		t.Fatalf("Switch: %v", err)
	}
	if len(relay_cp.route_calls) != 1 || relay_cp.route_calls[0] != "wireguard@de-01:relay" {
		t.Fatalf("route_calls = %v, want [wireguard@de-01:relay]", relay_cp.route_calls)
	}
	session, ok := manager.Session()
	if !ok || session.Route != "relay" {
		t.Fatalf("session = %+v (ok=%v), want route=relay", session, ok)
	}
}

func Test_disconnect_cancels_inflight_switch_immediately(t *testing.T) {
	env := new_test_env(t)
	blocking := &blocking_protocol{
		fake_protocol: env.protocol,
		entered:       make(chan struct{}, 2),
	}
	manager, err := New_manager(Dependencies{
		Control_plane:  env.control_plane,
		Token:          env.token,
		Protocols:      single_registry{p: blocking},
		Prober:         env.prober,
		Policy:         env.policy,
		Store:          env.store,
		Bus:            env.bus,
		Now:            env.clock.Now,
		New_session_id: env.ids.next,
		Config:         env.config,
	})
	if err != nil {
		t.Fatalf("New_manager: %v", err)
	}
	if err := manager.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	blocking.block_next = true
	done := make(chan error, 1)
	go func() {
		done <- manager.Switch(context.Background(), recovery.Target{Node_id: "de-01", Protocol: "wireguard"})
	}()
	select {
	case <-blocking.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("switch did not enter Connect")
	}
	if err := manager.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Switch err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Switch was not canceled by Disconnect")
	}
}

type blocking_protocol struct {
	*fake_protocol
	block_next bool
	entered    chan struct{}
}

func (b *blocking_protocol) Connect(ctx context.Context, config protocols.Connection_config) error {
	if b.block_next {
		b.entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	return b.fake_protocol.Connect(ctx, config)
}
