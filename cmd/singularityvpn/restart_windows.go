//go:build windows

package main

import (
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/windows"

	"singularity-vpn-app/internal/update"
)

const wait_pid_flag = "--wait-pid"

func wait_pid_arg(args []string) (uint32, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] != wait_pid_flag {
			continue
		}
		pid, err := strconv.ParseUint(args[i+1], 10, 32)
		if err != nil || pid == 0 {
			return 0, false
		}
		return uint32(pid), true
	}
	return 0, false
}

func wait_for_pid(pid uint32, timeout time.Duration) {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return
	}
	defer windows.CloseHandle(handle)
	_, _ = windows.WaitForSingleObject(handle, uint32(timeout/time.Millisecond))
}

// restart_target resolves the newly installed SingularityVPN.exe beside the
// running executable, even when a quiet update renamed the running binary to
// SingularityVPN.exe.old.
func restart_target(self string) string {
	return filepath.Join(filepath.Dir(self), "SingularityVPN.exe")
}

func version_needs_restart(window_version, service_version string) bool {
	win_v, ok1 := update.Parse_version(window_version)
	svc_v, ok2 := update.Parse_version(service_version)
	return ok1 && ok2 && win_v.Less(svc_v)
}
