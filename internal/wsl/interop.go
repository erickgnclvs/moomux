// Package wsl runs Windows desktop helpers from WSL.
package wsl

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Active reports whether this process runs in WSL. WSL sets
// WSL_DISTRO_NAME, but a process started by a systemd user unit, or in a
// tmux server that unit started, doesn't get it; the kernel name says WSL
// then. Set but empty means "not WSL", which tests rely on.
func Active() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if name, ok := os.LookupEnv("WSL_DISTRO_NAME"); ok {
		return name != ""
	}
	release, _ := os.ReadFile(osRelease)
	return strings.Contains(strings.ToLower(string(release)), "microsoft")
}

var osRelease = "/proc/sys/kernel/osrelease"

// Distro names the WSL distro this process runs in, or "" outside WSL.
func Distro() string { return os.Getenv("WSL_DISTRO_NAME") }

// InteropOff reports whether err from PowerShell means Windows interop is
// off: powershell.exe is then missing from PATH (ErrNotFound) or still on
// it but not runnable (ENOEXEC). Callers fall back to Linux tools then.
func InteropOff(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, syscall.ENOEXEC)
}

// PowerShell runs a fixed script on the Windows side and returns its
// stdout. User text goes in through stdin, so PowerShell never parses it as
// part of the script; [Console]::In reads it as UTF-8. A cold PowerShell
// under interop can take several seconds, hence the long timeout.
func PowerShell(script, stdin string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-Command",
		"$ErrorActionPreference = 'Stop'\n[Console]::InputEncoding = [Text.Encoding]::UTF8\n"+script)
	cmd.Stdin = strings.NewReader(stdin)
	return cmd.Output()
}
