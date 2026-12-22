package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"singularity-vpn-app/internal/events"
	"singularity-vpn-app/internal/ipc"
	"singularity-vpn-app/internal/update"
)

type fake_updater struct {
	status      update.Snapshot
	check_err   error
	apply_err   error
	auto_err    error
	check_calls int
	apply_calls int
	last_auto   *bool
	last_ctx    context.Context
}

func (f *fake_updater) Status() update.Snapshot { return f.status }
func (f *fake_updater) Start_check(ctx context.Context) (update.Snapshot, error) {
	f.check_calls++
	f.last_ctx = ctx
	return f.status, f.check_err
}
func (f *fake_updater) Apply_now() (update.Snapshot, error) {
	f.apply_calls++
	return f.status, f.apply_err
}
func (f *fake_updater) Set_auto_update(enabled bool) (update.Snapshot, error) {
	v := enabled
	f.last_auto = &v
	if f.auto_err != nil {
		return f.status, f.auto_err
	}
	f.status.Auto_update = enabled
	return f.status, nil
}

func Test_application_update_without_updater(t *testing.T) {
	f := new_fixture(t)
	s, err := f.app.Update_status(context.Background())
	if err != nil {
		t.Fatalf("Update_status without updater error = %v", err)
	}
	if s.Enabled || s.Phase != string(update.Phase_disabled) {
		t.Fatalf("Update_status without updater = %+v; want disabled", s)
	}
	if _, err := f.app.Check_update(context.Background()); !errors.Is(err, ipc.Err_update_disabled) {
		t.Fatalf("Check_update without updater = %v, want Err_update_disabled", err)
	}
	if _, err := f.app.Apply_update(context.Background()); !errors.Is(err, ipc.Err_update_disabled) {
		t.Fatalf("Apply_update without updater = %v, want Err_update_disabled", err)
	}
	if _, err := f.app.Set_auto_update(context.Background(), ipc.Set_auto_update_params{Enabled: false}); !errors.Is(err, ipc.Err_update_disabled) {
		t.Fatalf("Set_auto_update without updater = %v, want Err_update_disabled", err)
	}
}

func Test_application_update_delegation_and_events(t *testing.T) {
	f := new_fixture(t)
	long_ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	u := &fake_updater{
		status: update.Snapshot{
			Enabled:         true,
			Auto_update:     true,
			Phase:           update.Phase_ready,
			Current_version: "v0.3.2",
			Staged_version:  "v0.3.3",
			Last_checked_at: &now,
			Last_error:      "connect to 203.0.113.5 failed",
		},
	}
	f.app.Set_updater(u, long_ctx)

	ch, unsub := f.app.Subscribe()
	defer unsub()
	f.app.Notify_update_changed()
	select {
	case ev := <-ch:
		if ev.Kind != events.Kind_update_changed {
			t.Fatalf("event kind = %q, want %q", ev.Kind, events.Kind_update_changed)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Kind_update_changed")
	}

	got, err := f.app.Update_status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != "ready" || got.Staged_version != "v0.3.3" {
		t.Fatalf("Update_status = %+v", got)
	}
	if strings.Contains(got.Last_error, "203.0.113.5") {
		t.Fatalf("Last_error leaked IP: %q", got.Last_error)
	}

	req_ctx, req_cancel := context.WithCancel(context.Background())
	req_cancel()
	if _, err := f.app.Check_update(req_ctx); err != nil {
		t.Fatal(err)
	}
	if u.check_calls != 1 || u.last_ctx != long_ctx {
		t.Fatalf("Check_update calls=%d ctx_match=%v; want service long_ctx", u.check_calls, u.last_ctx == long_ctx)
	}

	if _, err := f.app.Apply_update(context.Background()); err != nil || u.apply_calls != 1 {
		t.Fatalf("Apply_update = %v, calls=%d", err, u.apply_calls)
	}
	toggled, err := f.app.Set_auto_update(context.Background(), ipc.Set_auto_update_params{Enabled: false})
	if err != nil || u.last_auto == nil || *u.last_auto || toggled.Auto_update {
		t.Fatalf("Set_auto_update = %+v, %v", toggled, err)
	}

	u.check_err = update.Err_not_a_release
	if _, err := f.app.Check_update(context.Background()); !errors.Is(err, ipc.Err_update_disabled) {
		t.Fatalf("Check_update error = %v, want Err_update_disabled", err)
	}
	u.apply_err = update.Err_no_staged_update
	if _, err := f.app.Apply_update(context.Background()); !errors.Is(err, ipc.Err_no_update) {
		t.Fatalf("Apply_update error = %v, want Err_no_update", err)
	}
}
