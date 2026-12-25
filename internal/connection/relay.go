package connection

import (
	"context"
	"time"

	"singularity-vpn-app/internal/api"
	"singularity-vpn-app/internal/recovery"
)

const route_relay = "relay"

// route_config_fetcher is an optional Control_plane extension for requesting
// an explicit route ("relay" or "direct") when a direct path fails.
type route_config_fetcher interface {
	Fetch_config_route(ctx context.Context, token, client_id, protocol, node_id, mode, route string) (api.Vpn_config, error)
}

func (m *Manager) mark_relay_tried(target recovery.Target) {
	if m.relay_tried == nil {
		m.relay_tried = make(map[recovery.Target]bool)
	}
	m.relay_tried[target] = true
}

func (m *Manager) was_relay_tried(target recovery.Target) bool {
	return m.relay_tried != nil && m.relay_tried[target]
}

// fetch_relay_config asks the control plane for a relay-routed config for the
// exact same node and protocol. Returns false when the control plane does not
// support route selection, has no healthy relay, or already had relay tried.
func (m *Manager) fetch_relay_config(ctx context.Context, token string, target recovery.Target) (api.Vpn_config, bool) {
	if ctx.Err() != nil || m.was_relay_tried(target) || m.local_state.Client_id == "" {
		return api.Vpn_config{}, false
	}
	fetcher, ok := m.control_plane.(route_config_fetcher)
	if !ok {
		return api.Vpn_config{}, false
	}
	m.mark_relay_tried(target)
	mode := profile_for(effective_mode(m.local_state))
	config, err := fetcher.Fetch_config_route(ctx, token, m.local_state.Client_id, target.Protocol, target.Node_id, mode, route_relay)
	if err != nil {
		if api.Is_code(err, api.Code_relay_unavailable) || api.Is_code(err, api.Code_invalid_input) {
			m.logger.Info("no relay available for target", "node_id", target.Node_id, "protocol", target.Protocol, "err", err)
			return api.Vpn_config{}, false
		}
		m.logger.Warn("failed to fetch relay config", "node_id", target.Node_id, "protocol", target.Protocol, "err", err)
		return api.Vpn_config{}, false
	}
	if config.Route != route_relay {
		// An older control plane ignored route=relay and returned the same
		// direct config; do not waste another attempt reconnecting to it.
		m.logger.Info("control plane did not return a relay route", "node_id", target.Node_id, "protocol", target.Protocol, "route", config.Route)
		return api.Vpn_config{}, false
	}
	m.put_cached_config(m.local_state.Client_id, target.Node_id, target.Protocol, mode, config)
	return config, true
}

// try_current_relay switches the active target to a relay on the exact same
// node and protocol when the direct path is failing or unstable.
// The caller holds op_mu.
func (m *Manager) try_current_relay(ctx context.Context, now time.Time) bool {
	if m.mode != Mode_auto || m.current_config.Route == route_relay || m.was_relay_tried(m.current) || ctx.Err() != nil {
		return false
	}
	if _, ok := m.control_plane.(route_config_fetcher); !ok {
		return false
	}
	token, err := m.token.Token(ctx)
	if err != nil {
		return false
	}
	relay_cfg, ok := m.fetch_relay_config(ctx, token, m.current)
	if !ok {
		return false
	}
	previous := m.current_config
	next := m.connection_config(m.current, relay_cfg)
	next.Split = previous.Split
	next.Prefer_tcp = previous.Prefer_tcp
	m.current_config = next
	m.logger.Info("direct path troubled; switching to relay on the same node and protocol", "node_id", m.current.Node_id, "protocol", m.current.Protocol)
	if m.retry_current(ctx, false) {
		m.state_mu.Lock()
		m.session.Route = route_relay
		m.state_mu.Unlock()
		m.degraded_since_set = false
		m.degraded_pending = false
		m.drops = nil
		m.retried_at, m.retried_target = now, m.current
		return true
	}
	m.current_config = previous
	return false
}
