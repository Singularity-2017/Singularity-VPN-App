//go:build windows

package main

import (
	"path/filepath"
	"testing"
)

func Test_wait_pid_arg(t *testing.T) {
	if pid, ok := wait_pid_arg([]string{"--tray", "--wait-pid", "4242"}); !ok || pid != 4242 {
		t.Fatalf("wait_pid_arg valid = (%d, %v), want (4242, true)", pid, ok)
	}
	for _, args := range [][]string{
		nil,
		{"--wait-pid"},
		{"--wait-pid", "0"},
		{"--wait-pid", "not-a-pid"},
	} {
		if pid, ok := wait_pid_arg(args); ok {
			t.Fatalf("wait_pid_arg(%v) = (%d, true), want false", args, pid)
		}
	}
}

func Test_restart_target(t *testing.T) {
	dir := filepath.Join(`C:\Program Files`, "Singularity VPN")
	for _, self := range []string{
		filepath.Join(dir, "SingularityVPN.exe"),
		filepath.Join(dir, "SingularityVPN.exe.old"),
	} {
		got := restart_target(self)
		want := filepath.Join(dir, "SingularityVPN.exe")
		if got != want {
			t.Fatalf("restart_target(%q) = %q, want %q", self, got, want)
		}
	}
}

func Test_version_needs_restart(t *testing.T) {
	if !version_needs_restart("v0.3.2", "v0.3.3") {
		t.Fatal("v0.3.2 < v0.3.3 should need restart")
	}
	if version_needs_restart("v0.3.3", "v0.3.3") {
		t.Fatal("v0.3.3 == v0.3.3 should not need restart")
	}
	if version_needs_restart("v0.3.4", "v0.3.3") {
		t.Fatal("v0.3.4 > v0.3.3 should not need restart")
	}
	if version_needs_restart("", "v0.3.3") || version_needs_restart("v0.3.2-dev", "v0.3.3") {
		t.Fatal("non-release window version should not report restart needed")
	}
}
