//go:build !windows

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devsy-org/devsy/pkg/shell"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The test binary doubles as a fake provider, `aws` CLI and session-manager-plugin, selected by these variables.
const (
	fakeRoleEnv       = "DEVSY_PROVIDER_AWS_TEST_FAKE_ROLE"
	fakePluginModeEnv = "DEVSY_PROVIDER_AWS_TEST_PLUGIN_MODE"
	fakePluginPIDEnv  = "DEVSY_PROVIDER_AWS_TEST_PLUGIN_PID_FILE"

	fakeProvider            = "provider"
	fakeCLI                 = "cli"
	pluginExitsOnInterrupt  = "plugin"
	pluginIgnoresInterrupts = "stubborn-plugin"
)

func TestMain(m *testing.M) {
	switch os.Getenv(fakeRoleEnv) {
	case fakeProvider:
		os.Exit(runFakeProvider())
	case fakeCLI:
		os.Exit(runFakeAWSCLI())
	case pluginExitsOnInterrupt, pluginIgnoresInterrupts:
		os.Exit(runFakePlugin())
	}
	os.Exit(m.Run())
}

func TestTunnelManagerCloseStopsPlugin(t *testing.T) {
	pidFile := installFakeAWS(t, pluginExitsOnInterrupt)
	tunnel := startFakeTunnel(t)
	pluginPID := readPluginPID(t, pidFile)

	started := time.Now()
	require.NoError(t, tunnel.Close())
	require.NoError(t, tunnel.Close())

	assert.Less(t, time.Since(started), tunnelStopTimeout, "plugin should exit on SIGINT")
	assertStopped(t, tunnel.Address(), pluginPID)
}

func TestTunnelManagerCloseKillsPluginThatIgnoresInterrupt(t *testing.T) {
	pidFile := installFakeAWS(t, pluginIgnoresInterrupts)
	tunnel := startFakeTunnel(t)
	pluginPID := readPluginPID(t, pidFile)

	require.NoError(t, tunnel.Close())

	assertStopped(t, tunnel.Address(), pluginPID)
}

// Devsy runs provider commands through its emulated shell, which interrupts the
// provider on cancellation and kills it shortly after.
func TestTunnelStopsWhenDevsyShellRunnerCancelsProvider(t *testing.T) {
	for _, mode := range []string{pluginExitsOnInterrupt, pluginIgnoresInterrupts} {
		t.Run(mode, func(t *testing.T) {
			pidFile := installFakeAWS(t, mode)
			port, err := findAvailablePort()
			require.NoError(t, err)
			self, err := os.Executable()
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = shell.RunEmulatedShell(ctx, &shell.CommandRunner{
					Command: fmt.Sprintf("%s=%s %q %d", fakeRoleEnv, fakeProvider, self, port),
					Stdout:  io.Discard,
					Stderr:  io.Discard,
				})
			}()

			pluginPID := readPluginPID(t, pidFile)
			addr := fmt.Sprintf("127.0.0.1:%d", port)
			waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
			defer waitCancel()
			require.NoError(t, waitForPort(waitCtx, addr))

			cancel()
			<-done

			assertStopped(t, addr, pluginPID)
		})
	}
}

func installFakeAWS(t *testing.T, pluginMode string) string {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)

	dir := t.TempDir()
	require.NoError(t, os.Symlink(self, filepath.Join(dir, "aws")))
	pidFile := filepath.Join(dir, "plugin.pid")

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(fakeRoleEnv, fakeCLI)
	t.Setenv(fakePluginModeEnv, pluginMode)
	t.Setenv(fakePluginPIDEnv, pidFile)
	// Race-enabled fakes otherwise sleep 1s on exit, as long as tunnelStopTimeout.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Cleanup(func() { killLeftoverPlugin(pidFile) })
	return pidFile
}

func startFakeTunnel(t *testing.T) *TunnelManager {
	t.Helper()
	port, err := findAvailablePort()
	require.NoError(t, err)

	tunnel := &TunnelManager{port: port}
	require.NoError(t, tunnel.Start(context.Background(), []string{strconv.Itoa(port)}))
	return tunnel
}

func readPluginPID(t *testing.T, pidFile string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile) //nolint:gosec // test-owned temp file
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(string(data))
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "session-manager-plugin did not start")
	return pid
}

func killLeftoverPlugin(pidFile string) {
	data, err := os.ReadFile(pidFile) //nolint:gosec // test-owned temp file
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(string(data)); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func assertStopped(t *testing.T, addr string, pluginPID int) {
	t.Helper()
	assert.Eventually(t, func() bool {
		return !processRunning(t, pluginPID)
	}, 5*time.Second, 20*time.Millisecond, "session-manager-plugin is still running")

	listener, err := net.Listen("tcp", addr)
	require.NoError(t, err, "tunnel port is still held")
	_ = listener.Close()
}

// A killed plugin can stay a zombie when nothing reaps orphans (e.g. a container without an init).
func processRunning(t *testing.T, pid int) bool {
	t.Helper()
	//nolint:gosec // fixed binary, numeric argument
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if _, ok := errors.AsType[*exec.ExitError](err); ok {
		return false
	}
	require.NoError(t, err)
	return !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

func runFakeProvider() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := os.Setenv(fakeRoleEnv, fakeCLI); err != nil {
		return 1
	}
	port, err := strconv.Atoi(os.Args[len(os.Args)-1])
	if err != nil {
		return 1
	}
	tunnel := &TunnelManager{port: port}
	if err := tunnel.Start(ctx, []string{strconv.Itoa(port)}); err != nil {
		return 1
	}
	<-ctx.Done()
	_ = tunnel.Close()
	return 0
}

func runFakeAWSCLI() int {
	signal.Ignore(os.Interrupt)

	self, err := os.Executable()
	if err != nil {
		return 1
	}
	//nolint:gosec // test helper re-executes its own binary
	plugin := exec.Command(self, os.Args[1:]...)
	plugin.Stdout, plugin.Stderr = os.Stdout, os.Stderr
	plugin.Env = append(os.Environ(), fakeRoleEnv+"="+os.Getenv(fakePluginModeEnv))
	if err := plugin.Run(); err != nil {
		return 1
	}
	return 0
}

func runFakePlugin() int {
	interrupts := make(chan os.Signal, 1)
	if os.Getenv(fakeRoleEnv) == pluginIgnoresInterrupts {
		signal.Ignore(os.Interrupt)
	} else {
		signal.Notify(interrupts, os.Interrupt)
	}

	pid := fmt.Appendf(nil, "%d", os.Getpid())
	//nolint:gosec // path is a temp file set by the parent test
	if err := os.WriteFile(os.Getenv(fakePluginPIDEnv), pid, 0o600); err != nil {
		return 1
	}

	listener, err := net.Listen("tcp", "127.0.0.1:"+os.Args[len(os.Args)-1])
	if err != nil {
		return 1
	}
	defer func() { _ = listener.Close() }()
	go acceptAndDiscard(listener)

	<-interrupts
	return 0
}

func acceptAndDiscard(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_ = conn.Close()
	}
}
