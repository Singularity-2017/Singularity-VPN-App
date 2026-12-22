package core

import (
	"context"
	"errors"

	"singularity-vpn-app/internal/buildinfo"
	"singularity-vpn-app/internal/events"
	"singularity-vpn-app/internal/ipc"
	"singularity-vpn-app/internal/journal"
	"singularity-vpn-app/internal/update"
)

// Updater is the subset of *update.Updater exposed over the pipe.
type Updater interface {
	Status() update.Snapshot
	Start_check(ctx context.Context) (update.Snapshot, error)
	Apply_now() (update.Snapshot, error)
	Set_auto_update(enabled bool) (update.Snapshot, error)
}

var _ ipc.Update_service = (*Application)(nil)

// Set_updater attaches the service's updater and its long-lived context.
func (a *Application) Set_updater(u Updater, ctx context.Context) {
	a.updater_mu.Lock()
	a.updater = u
	a.updater_ctx = ctx
	a.updater_mu.Unlock()
}

// Notify_update_changed publishes an event so subscribed windows refresh
// update status immediately.
func (a *Application) Notify_update_changed() {
	if a.bus == nil {
		return
	}
	now := a.now
	if now == nil {
		return
	}
	a.bus.Publish(events.Event{Kind: events.Kind_update_changed, At: now()})
}

func (a *Application) current_updater() (Updater, context.Context) {
	a.updater_mu.RLock()
	defer a.updater_mu.RUnlock()
	return a.updater, a.updater_ctx
}

func (a *Application) Update_status(context.Context) (ipc.Update_status, error) {
	u, _ := a.current_updater()
	if u == nil {
		return ipc.Update_status{
			Enabled:         false,
			Phase:           string(update.Phase_disabled),
			Current_version: buildinfo.Version,
		}, nil
	}
	return snapshot_to_ipc(u.Status()), nil
}

func (a *Application) Check_update(context.Context) (ipc.Update_status, error) {
	u, uctx := a.current_updater()
	if u == nil {
		return ipc.Update_status{}, ipc.Err_update_disabled
	}
	if uctx == nil {
		uctx = context.Background()
	}
	snap, err := u.Start_check(uctx)
	if err != nil {
		return ipc.Update_status{}, map_update_error(err)
	}
	return snapshot_to_ipc(snap), nil
}

func (a *Application) Apply_update(context.Context) (ipc.Update_status, error) {
	u, _ := a.current_updater()
	if u == nil {
		return ipc.Update_status{}, ipc.Err_update_disabled
	}
	snap, err := u.Apply_now()
	if err != nil {
		return ipc.Update_status{}, map_update_error(err)
	}
	return snapshot_to_ipc(snap), nil
}

func (a *Application) Set_auto_update(_ context.Context, params ipc.Set_auto_update_params) (ipc.Update_status, error) {
	u, _ := a.current_updater()
	if u == nil {
		return ipc.Update_status{}, ipc.Err_update_disabled
	}
	snap, err := u.Set_auto_update(params.Enabled)
	if err != nil {
		return ipc.Update_status{}, map_update_error(err)
	}
	return snapshot_to_ipc(snap), nil
}

func snapshot_to_ipc(s update.Snapshot) ipc.Update_status {
	return ipc.Update_status{
		Enabled:          s.Enabled,
		Auto_update:      s.Auto_update,
		Phase:            string(s.Phase),
		Current_version:  s.Current_version,
		Latest_version:   s.Latest_version,
		Staged_version:   s.Staged_version,
		Staged_urgent:    s.Staged_urgent,
		Staged_released:  s.Staged_released,
		Staged_size:      s.Staged_size,
		Downloaded_bytes: s.Downloaded_bytes,
		Total_bytes:      s.Total_bytes,
		Last_checked_at:  s.Last_checked_at,
		Last_error_code:  s.Last_error_code,
		Last_error:       journal.Mask_addresses(s.Last_error),
		Failed_version:   s.Failed_version,
		Failed_at:        s.Failed_at,
	}
}

func map_update_error(err error) error {
	switch {
	case errors.Is(err, update.Err_not_a_release):
		return ipc.Err_update_disabled
	case errors.Is(err, update.Err_no_staged_update):
		return ipc.Err_no_update
	default:
		return err
	}
}
