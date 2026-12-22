//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"time"

	"fyne.io/systray"

	"singularity-vpn-app/internal/buildinfo"
	"singularity-vpn-app/internal/ipc"
)

// Update_view is what the page renders for updates: the service's update
// snapshot plus whether this running window executable predates the service.
type Update_view struct {
	Update         *ipc.Update_status `json:"update,omitempty"`
	Window_version string             `json:"window_version,omitempty"`
	Restart_needed bool               `json:"restart_needed,omitempty"`
	Error          *Outcome           `json:"error,omitempty"`
}

func (a *App) update_view(call func(context.Context, *ipc.Client) (ipc.Update_status, error)) Update_view {
	view := Update_view{Window_version: buildinfo.Version}
	var result ipc.Update_status
	outcome := a.act_quietly(func(ctx context.Context, c *ipc.Client) error {
		var err error
		result, err = call(ctx, c)
		return err
	})
	if outcome.Code != "" {
		view.Error = &outcome
		return view
	}
	view.Update = &result
	view.Restart_needed = version_needs_restart(buildinfo.Version, result.Current_version)
	return view
}

func (a *App) Update_status() Update_view {
	return a.update_view(func(ctx context.Context, c *ipc.Client) (ipc.Update_status, error) {
		return c.Update_status(ctx)
	})
}

func (a *App) Check_update() Update_view {
	return a.update_view(func(ctx context.Context, c *ipc.Client) (ipc.Update_status, error) {
		return c.Check_update(ctx)
	})
}

func (a *App) Apply_update() Update_view {
	return a.update_view(func(ctx context.Context, c *ipc.Client) (ipc.Update_status, error) {
		return c.Apply_update(ctx)
	})
}

func (a *App) Set_auto_update(enabled bool) Update_view {
	return a.update_view(func(ctx context.Context, c *ipc.Client) (ipc.Update_status, error) {
		return c.Set_auto_update(ctx, ipc.Set_auto_update_params{Enabled: enabled})
	})
}

// Restart_window launches the newly installed SingularityVPN.exe waiting on
// this process's PID to release SingleInstanceLock, then exits this window.
func (a *App) Restart_window() Outcome {
	self, err := os.Executable()
	if err != nil {
		return Outcome{Code: code_failed, Message: err.Error()}
	}
	target := restart_target(self)
	if _, err := os.Stat(target); err != nil {
		return Outcome{Code: code_failed, Message: err.Error()}
	}
	cmd := exec.Command(target, wait_pid_flag, strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return Outcome{Code: code_failed, Message: err.Error()}
	}
	_ = cmd.Process.Release()
	go func() {
		time.Sleep(50 * time.Millisecond)
		if a.tray != nil {
			systray.Quit()
		}
		a.quit()
	}()
	return Outcome{}
}
