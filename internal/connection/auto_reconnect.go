package connection

import (
	"context"
	"time"

	"singularity-vpn-app/internal/recovery"
)

const (
	auto_retry_initial   = 30 * time.Second
	auto_retry_max       = 2 * time.Minute
	relay_fallback_grace = 12 * time.Second
)

// clear_auto_retry stops any scheduled reconnect after failure.
// The caller holds op_mu.
func (m *Manager) clear_auto_retry() {
	m.auto_retry_allowed = false
	m.auto_retry_at = time.Time{}
	m.auto_retry_backoff = 0
}

// schedule_auto_retry arms a backed-off reconnect attempt when automatic
// recovery fails while the person still wants to stay connected.
// Auth and configuration faults are not retried automatically.
// The caller holds op_mu.
func (m *Manager) schedule_auto_retry(now time.Time, fault *Fault) {
	if m.mode != Mode_auto || !m.local_state.Connect_on_start || fault == nil {
		m.clear_auto_retry()
		return
	}
	if fault.Kind == Fault_authentication || fault.Kind == Fault_configuration {
		m.clear_auto_retry()
		return
	}
	backoff := m.auto_retry_backoff * 2
	if backoff <= 0 {
		backoff = auto_retry_initial
	}
	if backoff > auto_retry_max {
		backoff = auto_retry_max
	}
	m.auto_retry_backoff = backoff
	m.auto_retry_at = now.Add(backoff)
	m.auto_retry_allowed = true
	m.logger.Info("automatic reconnect scheduled", "in", backoff, "kind", fault.Kind)
}

// auto_retry_due reports whether a scheduled auto-reconnect should fire at now.
// The caller holds op_mu.
func (m *Manager) auto_retry_due(now time.Time) bool {
	return m.auto_retry_allowed && m.mode == Mode_auto && !m.auto_retry_at.IsZero() && !now.Before(m.auto_retry_at)
}

// attempt_auto_reconnect tries to restore an automatic connection after
// State_failed, only if the person has not asked to stay disconnected.
// The caller holds op_mu.
func (m *Manager) attempt_auto_reconnect(ctx context.Context, now time.Time) {
	local, err := m.store.Load()
	if err != nil || !local.Connect_on_start {
		m.clear_auto_retry()
		return
	}
	m.auto_retry_at = time.Time{}
	m.logger.Info("retrying connection automatically after failure")
	_ = m.connect_locked(ctx, Connect_request{Mode: Mode_auto})
}

// next_target_preferring_other_node chooses a target on a different server
// before trying additional protocols on the node that just failed, while
// honoring policy budget, cooldowns, hard pins and unlike ordering.
// It only passes the subset when an eligible other-node candidate exists, so
// policy.Next_target never clears its per-attempt fail history prematurely.
func (m *Manager) next_target_preferring_other_node(now time.Time, reason recovery.Reason, current recovery.Target, offers []recovery.Target) (recovery.Target, error) {
	if reason == recovery.Reason_hard_fail && m.policy.Attempts() < m.config.Recovery.Max_switch_attempts {
		var other_offers []recovery.Target
		has_eligible := false
		for _, candidate := range offers {
			if candidate.Node_id == current.Node_id {
				continue
			}
			other_offers = append(other_offers, candidate)
			if candidate != current && m.policy.Eligible(now, candidate) {
				has_eligible = true
			}
		}
		if has_eligible {
			return m.policy.Next_target(now, reason, current, other_offers)
		}
	}
	return m.policy.Next_target(now, reason, current, offers)
}
