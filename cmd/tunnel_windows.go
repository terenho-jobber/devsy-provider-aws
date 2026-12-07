//go:build windows

package cmd

import (
	"errors"
	"os"
	"os/exec"
)

func setTunnelProcessGroup(*exec.Cmd) {}

func stopTunnel(cmd *exec.Cmd, _ <-chan struct{}) error {
	err := cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
