//go:build !windows

package cmd

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// Devsy's shell runner kills the provider 2s after interrupting it; the group SIGKILL must happen first.
const tunnelStopTimeout = time.Second

// The AWS CLI runs session-manager-plugin as a child, so the tunnel is signalled as a process group.
func setTunnelProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// SIGINT makes session-manager-plugin terminate its SSM session and exit; the AWS CLI ignores
// SIGINT and exits once the plugin has. SIGKILL clears the group if that takes too long.
func stopTunnel(cmd *exec.Cmd, exited <-chan struct{}) error {
	if err := signalProcessGroup(cmd, syscall.SIGINT); err != nil {
		return errors.Join(err, signalProcessGroup(cmd, syscall.SIGKILL))
	}
	select {
	case <-exited:
		return nil
	case <-time.After(tunnelStopTimeout):
		return signalProcessGroup(cmd, syscall.SIGKILL)
	}
}

func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	err := syscall.Kill(-cmd.Process.Pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
