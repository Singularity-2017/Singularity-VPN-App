package connection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"singularity-vpn-app/internal/api"
	"singularity-vpn-app/internal/recovery"
	"singularity-vpn-app/internal/security"
)

const (
	// Key_vpn_config_cache stores encrypted offline VPN profiles in the
	// DPAPI-backed Secure_store beside device_token and device_id.
	Key_vpn_config_cache = "vpn_config_cache"
	max_cached_configs   = 12
)

// Config_cache stores the last working VPN configs so the client can bring
// up a tunnel immediately even when the control plane is unreachable on the
// raw ISP path, then refresh them once inside the tunnel.
type Config_cache interface {
	Get(client_id, node_id, protocol, mode string, now time.Time) (api.Vpn_config, bool)
	Put(client_id, node_id, protocol, mode string, cfg api.Vpn_config, now time.Time)
}

type cached_config_entry struct {
	Key      string         `json:"key"`
	Config   api.Vpn_config `json:"config"`
	Saved_at time.Time      `json:"saved_at"`
}

func config_cache_key(client_id, node_id, protocol, mode string) string {
	return client_id + "|" + node_id + "|" + protocol + "|" + mode
}

// Secure_config_cache persists cached VPN configs inside security.Secure_store.
type Secure_config_cache struct {
	mu     sync.Mutex
	store  security.Secure_store
	logger *slog.Logger
}

func New_secure_config_cache(store security.Secure_store, logger *slog.Logger) *Secure_config_cache {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Secure_config_cache{store: store, logger: logger}
}

func (c *Secure_config_cache) load_locked() map[string]cached_config_entry {
	out := make(map[string]cached_config_entry)
	if c == nil || c.store == nil {
		return out
	}
	raw, err := c.store.Get(Key_vpn_config_cache)
	if err != nil {
		if !errors.Is(err, security.Err_not_found) {
			c.logger.Warn("offline VPN config cache unreadable", "err", err)
		}
		return out
	}
	var entries []cached_config_entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		c.logger.Warn("offline VPN config cache malformed", "err", err)
		return out
	}
	for _, e := range entries {
		if e.Key != "" && e.Config.Config != "" {
			out[e.Key] = e
		}
	}
	return out
}

func (c *Secure_config_cache) save_locked(entries map[string]cached_config_entry) {
	list := make([]cached_config_entry, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].Saved_at.After(list[j].Saved_at)
	})
	if len(list) > max_cached_configs {
		list = list[:max_cached_configs]
	}
	raw, err := json.Marshal(list)
	if err != nil {
		c.logger.Warn("could not encode offline VPN config cache", "err", err)
		return
	}
	if err := c.store.Set(Key_vpn_config_cache, raw); err != nil {
		c.logger.Warn("could not persist offline VPN config cache", "err", err)
	}
}

func (c *Secure_config_cache) Get(client_id, node_id, protocol, mode string, now time.Time) (api.Vpn_config, bool) {
	if c == nil || c.store == nil || client_id == "" || node_id == "" || protocol == "" {
		return api.Vpn_config{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := c.load_locked()
	entry, ok := entries[config_cache_key(client_id, node_id, protocol, mode)]
	if !ok || entry.Config.Config == "" {
		return api.Vpn_config{}, false
	}
	if !entry.Config.Expires_at.IsZero() && now.After(entry.Config.Expires_at) {
		return api.Vpn_config{}, false
	}
	return entry.Config, true
}

func (c *Secure_config_cache) Put(client_id, node_id, protocol, mode string, cfg api.Vpn_config, now time.Time) {
	if c == nil || c.store == nil || client_id == "" || node_id == "" || protocol == "" || cfg.Config == "" {
		return
	}
	if !cfg.Expires_at.IsZero() && now.After(cfg.Expires_at) {
		return
	}
	key := config_cache_key(client_id, node_id, protocol, mode)
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := c.load_locked()
	if existing, ok := entries[key]; ok {
		// Prefer keeping a working relay config when a direct config arrives
		// for the same tuple, unless the relay config has expired.
		existingFresh := existing.Config.Expires_at.IsZero() || !now.After(existing.Config.Expires_at)
		if existing.Config.Route == route_relay && cfg.Route != route_relay && existingFresh {
			return
		}
	}
	entries[key] = cached_config_entry{
		Key:      key,
		Config:   cfg,
		Saved_at: now,
	}
	c.save_locked(entries)
}

func (m *Manager) local_fallback_target() (recovery.Target, bool, string) {
	s := m.local_state.Strategy
	if s.Node_id != "" {
		proto := s.Protocol
		if proto == "" {
			proto = m.local_state.Last_protocol
		}
		if proto == "" {
			proto = "amneziawg"
		}
		return recovery.Target{Node_id: s.Node_id, Protocol: proto}, true, "control plane recommend failed; falling back to saved strategy target"
	}
	if m.has_recommended {
		if target, fault := m.spoken_target(m.recommended); fault == nil {
			return target, true, "control plane recommend failed; falling back to last recommendation"
		}
	}
	if m.local_state.Last_node_id != "" && m.local_state.Last_protocol != "" {
		return recovery.Target{Node_id: m.local_state.Last_node_id, Protocol: m.local_state.Last_protocol}, true, "control plane recommend failed; falling back to last connected target"
	}
	return recovery.Target{}, false, ""
}

func (m *Manager) put_cached_config(client_id, node_id, protocol, mode string, cfg api.Vpn_config) {
	if m.config_cache == nil {
		return
	}
	m.config_cache.Put(client_id, node_id, protocol, mode, cfg, m.now())
}

func (m *Manager) fetch_or_cached_config(ctx context.Context, token, client_id, protocol, node_id, mode string) (api.Vpn_config, bool, error) {
	var cached api.Vpn_config
	var has_cached bool
	if m.config_cache != nil {
		cached, has_cached = m.config_cache.Get(client_id, node_id, protocol, mode, m.now())
	}
	fetch_ctx := ctx
	var cancel context.CancelFunc
	if has_cached && m.config.Cached_cp_timeout > 0 {
		fetch_ctx, cancel = context.WithTimeout(ctx, m.config.Cached_cp_timeout)
	}
	cfg, err := m.control_plane.Fetch_config(fetch_ctx, token, client_id, protocol, node_id, mode)
	if cancel != nil {
		cancel()
	}
	if err == nil {
		m.put_cached_config(client_id, node_id, protocol, mode, cfg)
		return cfg, false, nil
	}
	// Never bypass 401 unauthorized, 404 client_not_found, or other 4xx API errors.
	if has_cached && ctx.Err() == nil && classify_control_plane_error("fetch_config", err).Kind == Fault_control_plane_unavailable {
		m.logger.Warn("control plane unreachable; using cached profile", "node_id", node_id, "protocol", protocol, "route", cached.Route, "err", err)
		return cached, true, nil
	}
	return api.Vpn_config{}, false, err
}

func (m *Manager) schedule_cache_refresh(token string, target recovery.Target, mode string) {
	if m.config_cache == nil || m.local_state.Client_id == "" {
		return
	}
	client_id := m.local_state.Client_id
	m.cache_refresh_mu.Lock()
	if m.cache_refresh_cancel != nil {
		m.cache_refresh_cancel()
	}
	rctx, cancel := context.WithCancel(context.Background())
	m.cache_refresh_cancel = cancel
	m.cache_refresh_mu.Unlock()

	go func() {
		defer cancel()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-rctx.Done():
			return
		case <-timer.C:
		}
		if m.get_state() != State_connected {
			return
		}
		tctx, tcancel := context.WithTimeout(rctx, 10*time.Second)
		defer tcancel()
		cfg, err := m.control_plane.Fetch_config(tctx, token, client_id, target.Protocol, target.Node_id, mode)
		if err != nil {
			m.logger.Info("background profile refresh skipped", "node_id", target.Node_id, "protocol", target.Protocol, "err", err)
			return
		}
		m.put_cached_config(client_id, target.Node_id, target.Protocol, mode, cfg)
		m.logger.Info("cached profile refreshed over tunnel", "node_id", target.Node_id, "protocol", target.Protocol, "route", cfg.Route)
	}()
}
