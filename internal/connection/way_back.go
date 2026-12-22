package connection

import (
	"context"
	"slices"
	"time"

	"singularity-vpn-app/internal/diagnostics"
	"singularity-vpn-app/internal/events"
	"singularity-vpn-app/internal/protocols"
	"singularity-vpn-app/internal/recovery"
)

// hold_time is how long a tunnel carries traffic before it counts as one
// that held. A path that lets the handshake through and cuts the tunnel --
// plain WireGuard under DPI -- does it within seconds to a minute; on
// 2026-10-28 it took eighteen.
const hold_time = 5 * time.Minute

// note_carrying records that the current tunnel answered a probe: one that
// has done so for hold_time held. The caller holds op_mu.
func (m *Manager) note_carrying(now time.Time, verdict diagnostics.Verdict) {
	if verdict != diagnostics.Verdict_lost && now.Sub(m.connected_at) >= hold_time {
		m.note_held(m.current)
	}
}

// note_held puts target last, as the newest, in the targets that held.
func (m *Manager) note_held(target recovery.Target) {
	m.held = append(slices.DeleteFunc(m.held, func(t recovery.Target) bool { return t == target }), target)
}

// note_did_not_hold remembers a target that did not carry traffic reliably on
// this network, so automatic recovery avoids tearing down a working connection
// to try it again.
func (m *Manager) note_did_not_hold(target recovery.Target) {
	if !slices.Contains(m.did_not_hold, target) {
		m.did_not_hold = append(m.did_not_hold, target)
	}
}

// forget_way_back drops what this connection learned about which targets
// hold: a new connect, a disconnect and a person's new goals or split start
// over, since a target that held under the old ones may not be allowed under
// the new.
func (m *Manager) forget_way_back() {
	m.held, m.did_not_hold = nil, nil
	m.relay_tried = nil
	m.prefer_tcp_node = ""
}

// way_back is the newest target that held and may be tried now, other than
// failing. The caller holds op_mu.
func (m *Manager) way_back(now time.Time, failing recovery.Target) (recovery.Target, bool) {
	for i := len(m.held) - 1; i >= 0; i-- {
		if t := m.held[i]; t != failing && m.policy.Eligible(now, t) {
			return t, true
		}
	}
	return recovery.Target{}, false
}

// go_back returns the connection to the newest target that held when the one
// it is on was lost before it held itself: what carried traffic is a better
// bet than anything new (R-ZWP9, 2026-10-28: AmneziaWG, dropping but working,
// was left for WireGuard, cut eighteen seconds later; OpenVPN did not come up
// after it, and the machine stayed without a connection for 55 minutes). It
// reports whether it went back.
//
// When what held and what did not are on one server, two of its protocols
// have failed in turn and the server is the likelier trouble: another server
// offered comes first, and the way back stays for when it does not come up
// (R-7XPN, 2026-10-29: AmneziaWG, WireGuard and OpenVPN on one server, round
// and round, and the server never changed). The caller holds op_mu.
func (m *Manager) go_back(ctx context.Context, now time.Time, reason recovery.Reason) bool {
	if reason != recovery.Reason_hard_fail || slices.Contains(m.held, m.current) {
		return false
	}
	back, ok := m.way_back(now, m.current)
	if !ok {
		return false
	}
	left := m.current
	m.note_did_not_hold(left)
	if back.Node_id == left.Node_id {
		if other, ok := m.other_server(now, left.Node_id); ok && m.try_other_server(ctx, now, left, other) {
			return true
		}
	}
	m.logger.Info("the connection moved to did not hold; going back", "node_id", left.Node_id, "protocol", left.Protocol,
		"back_node_id", back.Node_id, "back_protocol", back.Protocol)
	m.set_state(State_switching)
	m.publish(events.Kind_switch_started, back)
	_ = m.switch_to(ctx, now, back, true)
	return true
}

// try_other_server makes one try at other, and reports whether it came up.
// One: the rest of the lost server's protocols are not walked before the way
// back, which carried traffic minutes ago.
func (m *Manager) try_other_server(ctx context.Context, now time.Time, left, other recovery.Target) bool {
	m.logger.Info("the connection moved to did not hold; trying another server", "node_id", left.Node_id, "protocol", left.Protocol,
		"next_node_id", other.Node_id, "next_protocol", other.Protocol)
	m.set_state(State_switching)
	m.publish(events.Kind_switch_started, other)
	m.end_observation(ctx, "replaced", false)
	token, err := m.token.Token(ctx)
	if err != nil {
		return false
	}
	connected, _, _ := m.attempt(ctx, now, token, other, false)
	return connected
}

// other_server is the first offer on a server other than node that has not
// failed here and may be tried now.
func (m *Manager) other_server(now time.Time, node string) (recovery.Target, bool) {
	for _, t := range m.holding(m.alternatives) {
		if t.Node_id != node && m.policy.Eligible(now, t) {
			return t, true
		}
	}
	return recovery.Target{}, false
}

// holding is the offers less what did not hold or keeps failing in this
// network's evidence: a working connection is not left for one of them.
func (m *Manager) holding(offers []recovery.Target) []recovery.Target {
	mode := Evidence_mode(effective_mode(m.local_state))
	failing := map[recovery.Target]bool{}
	if m.has_recommended {
		for _, row := range m.recommended.Evidence {
			if row.Source == "app" && row.Mode == mode && row.Failures >= 2 && 2*row.Failures > row.Attempts {
				failing[recovery.Target{Node_id: row.Node_id, Protocol: row.Protocol}] = true
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(offers), func(t recovery.Target) bool {
		return slices.Contains(m.did_not_hold, t) || (t != m.current && failing[t])
	})
}

func (m *Manager) tcp_failed_on_node(node_id string) bool {
	return node_id != "" && slices.Contains(m.tcp_failed, node_id)
}

func (m *Manager) note_tcp_failed(node_id string) {
	if node_id != "" && !m.tcp_failed_on_node(node_id) {
		m.tcp_failed = append(m.tcp_failed, node_id)
	}
}

// udp_troubled_on_node reports whether UDP protocols on node_id have failed or
// suffered drops on this network, so OpenVPN should try TCP endpoints first.
func (m *Manager) udp_troubled_on_node(node_id string) bool {
	if node_id == "" || m.tcp_failed_on_node(node_id) {
		return false
	}
	if m.prefer_tcp_node == node_id {
		return true
	}
	if slices.ContainsFunc(m.did_not_hold, func(t recovery.Target) bool {
		return t.Node_id == node_id && t.Protocol != "openvpn"
	}) {
		return true
	}
	if m.has_recommended {
		mode := Evidence_mode(effective_mode(m.local_state))
		for _, row := range m.recommended.Evidence {
			if row.Source == "app" && row.Mode == mode && row.Node_id == node_id && row.Protocol != "openvpn" && troubled(row) {
				return true
			}
		}
	}
	return false
}

// try_current_tcp rebuilds the current tunnel with TCP endpoints preferred
// when its protocol supports UDP-to-TCP fallback and is still on UDP. It
// never leaves the state machine stuck in State_switching on failure.
func (m *Manager) try_current_tcp(ctx context.Context, now time.Time) bool {
	if m.mode != Mode_auto {
		return false
	}
	switcher, ok := m.protocol_handle.(protocols.Tcp_fallback)
	if !ok || m.tcp_failed_on_node(m.current.Node_id) || !switcher.Prefer_tcp_on(m.current.Node_id) {
		return false
	}
	m.note_held(m.current)
	m.prefer_tcp_node = m.current.Node_id
	m.current_config.Prefer_tcp = true
	m.logger.Info("openvpn over UDP keeps dropping; switching to TCP on the same node", "node_id", m.current.Node_id)
	if m.retry_current(ctx, false) {
		m.degraded_since_set = false
		m.degraded_pending = false
		m.drops = nil
		return true
	}
	m.note_tcp_failed(m.current.Node_id)
	m.prefer_tcp_node = ""
	m.current_config.Prefer_tcp = false
	if m.retry_current(ctx, false) {
		m.degraded_since_set = false
		m.degraded_pending = false
		m.drops = nil
		return true
	}
	m.policy.Record_failure(now, m.current)
	m.note_did_not_hold(m.current)
	m.escalate(ctx, now, recovery.Reason_hard_fail)
	return true
}

// holding_first is the offers with what did not hold on this network moved
// last: a connection already lost tries everything else first, and still has
// those rather than nothing.
func (m *Manager) holding_first(offers []recovery.Target) []recovery.Target {
	kept := m.holding(offers)
	for _, t := range offers {
		if !slices.Contains(kept, t) {
			kept = append(kept, t)
		}
	}
	return kept
}

// gave_up journals that automatic recovery found nothing that carries
// traffic: the machine is left without a connection until the person
// connects again.
func (m *Manager) gave_up(fault *Fault) {
	m.logger.Warn("recovery gave up; no connection", "error", fault.Error())
}
