package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync"
	"time"

	goSsh "golang.org/x/crypto/ssh"
)

const sshDialTimeout = 20 * time.Second

type SSHConfig struct {
	Stdout           io.Writer
	Stderr           io.Writer
	HostKeyCallback  goSsh.HostKeyCallback
	Host             string
	Username         string
	Term             string
	PEMBytes         []byte
	HandshakeTimeout time.Duration
	Port             int
	Height           int
	Width            int
	RequestPTY       bool
}

type ssh struct {
	cfg     SSHConfig
	session *goSsh.Session
	client  *goSsh.Client
	mu      sync.Mutex
	pty     bool
}

type SSH interface {
	Start(ctx context.Context, onReady func(stdin io.WriteCloser)) (int, error)
	Resize(height, width int) error
	Close() error
}

func (s *ssh) Start(ctx context.Context, onReady func(stdin io.WriteCloser)) (int, error) {
	signer, err := goSsh.ParsePrivateKey(s.cfg.PEMBytes)
	if err != nil {
		return 0, fmt.Errorf("failed to parse ssh private key: %w", err)
	}

	hostKeyCallback := s.cfg.HostKeyCallback
	if hostKeyCallback == nil {
		// Multipass provisions ephemeral per-VM host keys on local NAT IPs without known_hosts entries.
		hostKeyCallback = goSsh.InsecureIgnoreHostKey() //nolint:gosec
	}

	timeout := s.cfg.HandshakeTimeout
	if timeout <= 0 {
		timeout = sshDialTimeout
	}

	sshCfg := &goSsh.ClientConfig{
		Timeout: timeout,
		User:    s.cfg.Username,
		Auth: []goSsh.AuthMethod{
			goSsh.PublicKeys(signer),
		},
		HostKeyCallback: hostKeyCallback,
	}

	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	dialer := net.Dialer{Timeout: timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, fmt.Errorf("failed to dial ssh %s: %w", addr, err)
	}

	// goSsh.NewClientConn ignores ClientConfig.Timeout and has no context; bound the handshake explicitly.
	if err := rawConn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = rawConn.Close()
		return 0, fmt.Errorf("failed to set ssh handshake deadline: %w", err)
	}

	handshakeDone := make(chan struct{})
	var handshakeWG sync.WaitGroup
	handshakeWG.Add(1)
	go func() {
		defer handshakeWG.Done()
		select {
		case <-ctx.Done():
			_ = rawConn.Close()
		case <-handshakeDone:
		}
	}()

	conn, chans, reqs, err := goSsh.NewClientConn(rawConn, addr, sshCfg)
	close(handshakeDone)
	handshakeWG.Wait()
	if err != nil {
		_ = rawConn.Close()
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("failed ssh handshake %s: %w", addr, err)
	}
	if err := rawConn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return 0, fmt.Errorf("failed to clear ssh handshake deadline: %w", err)
	}

	client := goSsh.NewClient(conn, chans, reqs)

	session, err := client.NewSession()
	if err != nil {
		_ = client.Close()
		return 0, fmt.Errorf("failed to open ssh session: %w", err)
	}

	stdinPipe, err := session.StdinPipe()
	if err != nil {
		_ = session.Close()
		_ = client.Close()
		return 0, fmt.Errorf("failed to open ssh stdin pipe: %w", err)
	}

	s.mu.Lock()
	s.client = client
	s.session = session
	s.pty = s.cfg.RequestPTY
	s.mu.Unlock()

	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			log.Printf("failed to close ssh: %v", closeErr)
		}
	}()

	if s.cfg.RequestPTY {
		modes := goSsh.TerminalModes{
			goSsh.ECHO:          1,
			goSsh.TTY_OP_ISPEED: 14400,
			goSsh.TTY_OP_OSPEED: 14400,
		}

		term := s.cfg.Term
		if term == "" {
			term = "xterm"
		}

		if err := session.RequestPty(term, s.cfg.Height, s.cfg.Width, modes); err != nil {
			return 0, fmt.Errorf("failed to request pty: %w", err)
		}
	}

	session.Stdout = s.cfg.Stdout
	session.Stderr = s.cfg.Stderr

	if err := session.Shell(); err != nil {
		return 0, fmt.Errorf("failed to start remote shell: %w", err)
	}

	if onReady != nil {
		onReady(stdinPipe)
	}

	done := make(chan struct{})
	var wg sync.WaitGroup

	// Ensure context cancellation tears down the SSH session promptly.
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-done:
		}
	}()

	waitErr := session.Wait()
	close(done)
	wg.Wait()

	if waitErr != nil {
		var exitErr *goSsh.ExitError
		if errors.As(waitErr, &exitErr) {
			return exitErr.ExitStatus(), nil
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, waitErr
	}

	return 0, nil
}

func (s *ssh) Resize(height, width int) error {
	if height <= 0 || width <= 0 {
		return nil
	}
	s.mu.Lock()
	session := s.session
	hasPTY := s.pty
	s.mu.Unlock()

	if session == nil || !hasPTY {
		return nil
	}
	return session.WindowChange(height, width)
}

func (s *ssh) Close() error {
	s.mu.Lock()
	session := s.session
	client := s.client
	s.session = nil
	s.client = nil
	s.mu.Unlock()

	var sessionErr, clientErr error
	if session != nil {
		sessionErr = session.Close()
		if errors.Is(sessionErr, io.EOF) || errors.Is(sessionErr, net.ErrClosed) {
			sessionErr = nil
		}
	}
	if client != nil {
		clientErr = client.Close()
		if errors.Is(clientErr, io.EOF) || errors.Is(clientErr, net.ErrClosed) {
			clientErr = nil
		}
	}

	return errors.Join(sessionErr, clientErr)
}

func NewSSH(cfg SSHConfig) SSH {
	return &ssh{
		cfg: cfg,
	}
}
