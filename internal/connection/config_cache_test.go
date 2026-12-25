package connection

import (
	"context"
	"errors"
	"testing"
	"time"

	"singularity-vpn-app/internal/api"
	"singularity-vpn-app/internal/recovery"
	"singularity-vpn-app/internal/security"
	"singularity-vpn-app/internal/state"
)

func Test_config_cache_connects_when_control_plane_unreachable(t *testing.T) {
	env := new_test_env(t)
	mem := &security.Memory_store{}
	cache := New_secure_config_cache(mem, nil)
	cfg := Default_config()
	cfg.Cached_cp_timeout = 500 * time.Millisecond
	cfg.Connect_timeout = 5 * time.Second

	m, err := New_manager(Dependencies{
		Control_plane: env.control_plane,
		Config_cache:  cache,
		Token:         env.token,
		Protocols:     env.protocols,
		Prober:        env.prober,
		Policy:        recovery.New_policy(cfg.Recovery),
		Store:         env.store,
		Bus:           env.bus,
		Now:           env.clock.Now,
		Config:        cfg,
	})
	if err != nil {
		t.Fatal(err)
	}

	env.store.state = state.State{
		Version:       1,
		Client_id:     "c1",
		Last_node_id:  "node-1",
		Last_protocol: "wireguard",
		Tunnel_mode:   "antizapret",
	}
	cachedCfg := api.Vpn_config{
		Config:     "[Interface]\nPrivateKey=abc\n",
		Protocol:   "wireguard",
		Mode:       "antizapret",
		Route:      "relay",
		Expires_at: env.clock.now.Add(time.Hour),
	}
	cache.Put("c1", "node-1", "wireguard", "antizapret", cachedCfg, env.clock.now)
	// Direct config must not overwrite a fresh relay config.
	directCfg := cachedCfg
	directCfg.Route = "direct"
	directCfg.Config = "direct-body"
	cache.Put("c1", "node-1", "wireguard", "antizapret", directCfg, env.clock.now)

	got, ok := cache.Get("c1", "node-1", "wireguard", "antizapret", env.clock.now)
	if !ok || got.Route != "relay" {
		t.Fatalf("expected relay config preserved in cache, got ok=%v route=%q", ok, got.Route)
	}

	env.control_plane.recommend_err = context.DeadlineExceeded
	env.control_plane.fetch_config_err = errors.New("dial tcp timeout")

	if err := m.Connect(context.Background(), Connect_request{Mode: Mode_auto}); err != nil {
		t.Fatalf("Connect failed despite cached config: %v", err)
	}
	if m.State() != State_connected {
		t.Fatalf("state = %v, want State_connected", m.State())
	}
	sess, ok := m.Session()
	if !ok || sess.Route != "relay" {
		t.Fatalf("expected relay session from cache, got ok=%v route=%q", ok, sess.Route)
	}
}

func Test_config_cache_refuses_401_404_and_expired(t *testing.T) {
	env := new_test_env(t)
	mem := &security.Memory_store{}
	cache := New_secure_config_cache(mem, nil)
	cfg := Default_config()

	// Expired entry is never returned.
	cache.Put("c1", "node-1", "amneziawg", "antizapret", api.Vpn_config{
		Config:     "expired",
		Protocol:   "amneziawg",
		Mode:       "antizapret",
		Expires_at: env.clock.now.Add(-time.Minute),
	}, env.clock.now)
	if _, ok := cache.Get("c1", "node-1", "amneziawg", "antizapret", env.clock.now); ok {
		t.Fatal("expired config was returned")
	}

	cache.Put("c1", "node-1", "amneziawg", "antizapret", api.Vpn_config{
		Config:     "valid",
		Protocol:   "amneziawg",
		Mode:       "antizapret",
		Route:      "relay",
		Expires_at: env.clock.now.Add(time.Hour),
	}, env.clock.now)

	m, err := New_manager(Dependencies{
		Control_plane: env.control_plane,
		Config_cache:  cache,
		Token:         env.token,
		Protocols:     env.protocols,
		Prober:        env.prober,
		Policy:        recovery.New_policy(cfg.Recovery),
		Store:         env.store,
		Bus:           env.bus,
		Now:           env.clock.Now,
		Config:        cfg,
	})
	if err != nil {
		t.Fatal(err)
	}

	env.control_plane.fetch_config_err = &api.Error{Status: 401, Code: api.Code_unauthorized, Message: "unauthorized"}
	if _, _, err := m.fetch_or_cached_config(context.Background(), "tok", "c1", "amneziawg", "node-1", "antizapret"); err == nil {
		t.Fatal("401 unauthorized fell back to cached config")
	}

	env.control_plane.fetch_config_err = &api.Error{Status: 404, Code: api.Code_client_not_found, Message: "not found"}
	if _, _, err := m.fetch_or_cached_config(context.Background(), "tok", "c1", "amneziawg", "node-1", "antizapret"); err == nil {
		t.Fatal("404 client_not_found fell back to cached config")
	}
}
