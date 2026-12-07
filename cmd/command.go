package cmd

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/devsy-org/devsy-provider-aws/pkg/aws"
	"github.com/devsy-org/devsy-provider-aws/pkg/options"
	"github.com/devsy-org/devsy/pkg/ssh"
	"github.com/spf13/cobra"
	gossh "golang.org/x/crypto/ssh"
)

// CommandCmd holds the cmd flags.
type CommandCmd struct{}

// NewCommandCmd defines a command.
func NewCommandCmd() *cobra.Command {
	cmd := &CommandCmd{}
	return &cobra.Command{
		Use:   "command",
		Short: "Command an instance",
		RunE: func(cobraCmd *cobra.Command, args []string) error {
			awsProvider, err := aws.NewProvider(cobraCmd.Context(), true)
			if err != nil {
				return err
			}

			return cmd.Run(cobraCmd.Context(), awsProvider)
		},
	}
}

// Run runs the command logic.
func (cmd *CommandCmd) Run(ctx context.Context, providerAws *aws.AwsProvider) error {
	command := os.Getenv("COMMAND")
	if command == "" {
		return fmt.Errorf("command environment variable is missing")
	}

	// Without this, a signal exits before the deferred strategy Close stops the tunnel.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	// A second signal exits immediately.
	context.AfterFunc(ctx, stop)

	privateKey, err := ssh.GetPrivateKeyRawBase(providerAws.Config.MachineFolder)
	if err != nil {
		return fmt.Errorf("load private key: %w", err)
	}

	instance, err := aws.GetDevsyRunningInstance(
		ctx,
		providerAws.AwsConfig,
		providerAws.Config.MachineID,
	)
	if err != nil {
		return err
	}

	strategy := cmd.selectStrategy(providerAws.Config)
	defer func() { _ = strategy.Close() }()

	client, err := strategy.Connect(ctx, &instance, privateKey)
	if err != nil {
		return err
	}

	err = ssh.Run(ctx, ssh.RunOptions{
		Client:  client,
		Command: command,
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
	})
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

// ConnectionStrategy defines how to connect to an EC2 instance.
type ConnectionStrategy interface {
	Connect(ctx context.Context, instance *aws.Machine, privateKey []byte) (*gossh.Client, error)
	Close() error
	Name() string
}

// baseTunnelStrategy provides common tunnel + SSH client management.
type baseTunnelStrategy struct {
	tunnel *TunnelManager
	client *gossh.Client
	name   string
}

func (s *baseTunnelStrategy) Close() error {
	if s.client != nil {
		_ = s.client.Close()
	}
	if s.tunnel != nil {
		return s.tunnel.Close()
	}
	return nil
}

func (s *baseTunnelStrategy) Name() string {
	return s.name
}

// DirectSSHStrategy connects via direct SSH.
type DirectSSHStrategy struct {
	client *gossh.Client
}

func (s *DirectSSHStrategy) Connect(
	ctx context.Context,
	instance *aws.Machine,
	privateKey []byte,
) (*gossh.Client, error) {
	host := instance.Host()
	client, err := dialSSH(ctx, host+":22", privateKey)
	if err != nil {
		return nil, fmt.Errorf("direct ssh to %s: %w", host, err)
	}
	s.client = client
	return client, nil
}

func (s *DirectSSHStrategy) Close() error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func (s *DirectSSHStrategy) Name() string {
	return "direct-ssh"
}

// InstanceConnectStrategy connects via EC2 Instance Connect.
type InstanceConnectStrategy struct {
	baseTunnelStrategy
	endpointID string
}

func (s *InstanceConnectStrategy) Connect(
	ctx context.Context,
	instance *aws.Machine,
	privateKey []byte,
) (*gossh.Client, error) {
	s.name = "instance-connect"

	port, err := findAvailablePort()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.name, err)
	}

	args := []string{
		"ec2-instance-connect",
		"open-tunnel",
		"--instance-id",
		instance.InstanceID,
		"--local-port",
		strconv.Itoa(port),
	}
	if s.endpointID != "" {
		args = append(args, "--instance-connect-endpoint-id", s.endpointID)
	}

	s.tunnel = &TunnelManager{port: port}
	if err := s.tunnel.Start(ctx, args); err != nil {
		return nil, fmt.Errorf("%s: %w", s.name, err)
	}

	client, err := dialSSH(ctx, s.tunnel.Address(), privateKey)
	if err != nil {
		_ = s.tunnel.Close()
		return nil, fmt.Errorf("%s: ssh connect: %w", s.name, err)
	}
	s.client = client
	return client, nil
}

// SessionManagerStrategy connects via AWS Session Manager.
type SessionManagerStrategy struct {
	baseTunnelStrategy
}

func (s *SessionManagerStrategy) Connect(
	ctx context.Context,
	instance *aws.Machine,
	privateKey []byte,
) (*gossh.Client, error) {
	s.name = "session-manager"

	port, err := findAvailablePort()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.name, err)
	}

	args, err := aws.CommandArgsSSMTunneling(instance.InstanceID, port)
	if err != nil {
		return nil, fmt.Errorf("%s: build args: %w", s.name, err)
	}

	s.tunnel = &TunnelManager{port: port}
	if err := s.tunnel.Start(ctx, args); err != nil {
		return nil, fmt.Errorf("%s: %w", s.name, err)
	}

	client, err := dialSSH(ctx, s.tunnel.Address(), privateKey)
	if err != nil {
		_ = s.tunnel.Close()
		return nil, fmt.Errorf("%s: ssh connect: %w", s.name, err)
	}
	s.client = client
	return client, nil
}

// TunnelManager manages AWS CLI tunnel processes.
type TunnelManager struct {
	cmd *exec.Cmd
	// exited closes once the AWS CLI and session-manager-plugin have both exited.
	exited    chan struct{}
	closeOnce sync.Once
	closeErr  error
	port      int
}

func (t *TunnelManager) Start(ctx context.Context, args []string) error {
	output, outputWriter, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("start tunnel: %w", err)
	}
	// args are internally built tunnel arguments for the fixed "aws" CLI.
	//nolint:gosec // fixed binary, internal args
	t.cmd = exec.Command("aws", args...)
	// The plugin inherits stdout, so the pipe reaches EOF only after both processes exit.
	t.cmd.Stdout, t.cmd.Stderr = outputWriter, outputWriter
	setTunnelProcessGroup(t.cmd)
	err = t.cmd.Start()
	_ = outputWriter.Close()
	if err != nil {
		_ = output.Close()
		return fmt.Errorf("start tunnel: %w", err)
	}
	t.exited = make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, output)
		_ = output.Close()
		close(t.exited)
	}()

	timeoutCtx, cancelFn := context.WithTimeout(ctx, 30*time.Second)
	defer cancelFn()

	if err := waitForPort(timeoutCtx, t.Address()); err != nil {
		_ = t.Close()
		return fmt.Errorf("tunnel port not ready: %w", err)
	}
	return nil
}

func (t *TunnelManager) Address() string {
	// Use 127.0.0.1 (not "localhost") to match the IPv4 loopback that
	// findAvailablePort and the AWS CLI tunnel bind, so waitForPort and the SSH
	// client do not resolve to ::1 on dual-stack hosts.
	return fmt.Sprintf("127.0.0.1:%d", t.port)
}

func (t *TunnelManager) Close() error {
	t.closeOnce.Do(func() {
		if t.cmd == nil || t.cmd.Process == nil {
			return
		}
		// stopTunnel signals the process group before Wait reaps its leader, so the group ID cannot be reused.
		t.closeErr = stopTunnel(t.cmd, t.exited)
		_ = t.cmd.Wait()
	})
	return t.closeErr
}

func dialSSH(ctx context.Context, addr string, privateKey []byte) (*gossh.Client, error) {
	config, err := ssh.ConfigFromKeyBytes(privateKey)
	if err != nil {
		return nil, err
	}
	config.User = "devsy"

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial to %v failed: %w", addr, err)
	}
	// Closing the connection on cancellation interrupts the handshake and any running session.
	context.AfterFunc(ctx, func() { _ = conn.Close() })

	clientConn, chans, reqs, err := gossh.NewClientConn(conn, addr, config)
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("ssh handshake with %v failed: %w", addr, err)
	}
	return gossh.NewClient(clientConn, chans, reqs), nil
}

// selectStrategy chooses the appropriate connection strategy based on config.
func (cmd *CommandCmd) selectStrategy(config *options.Options) ConnectionStrategy {
	if config.UseInstanceConnectEndpoint {
		return &InstanceConnectStrategy{endpointID: config.InstanceConnectEndpointID}
	}
	if config.UseSessionManager {
		return &SessionManagerStrategy{}
	}
	return &DirectSSHStrategy{}
}

func waitForPort(ctx context.Context, addr string) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for port %s", addr)
		case <-ticker.C:
			conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				return nil
			}
		}
	}
}

func findAvailablePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find available port: %w", err)
	}
	defer func() { _ = l.Close() }()

	return l.Addr().(*net.TCPAddr).Port, nil
}
