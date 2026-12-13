package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/erayarslan/multiverse/common"
	"github.com/erayarslan/multiverse/multipass"
	goSsh "golang.org/x/crypto/ssh"
	"google.golang.org/grpc/metadata"
)

type stubMultipassClient struct {
	mu        sync.Mutex
	instances []*multipass.Instance
	listErr   error
}

func (s *stubMultipassClient) List(_ context.Context) ([]*multipass.Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	out := make([]*multipass.Instance, len(s.instances))
	copy(out, s.instances)
	return out, nil
}

func (s *stubMultipassClient) SSHInfo(_ context.Context, _ string) (*multipass.SSHInfo, error) {
	return nil, errors.New("not implemented")
}

func (s *stubMultipassClient) Launch(_ context.Context, _ *common.LaunchRequest) (*common.LaunchReply, error) {
	return &common.LaunchReply{}, nil
}

func (s *stubMultipassClient) Info(_ context.Context, _ *common.GetInfoRequest) (*common.GetInfoReply, error) {
	return &common.GetInfoReply{}, nil
}

func (s *stubMultipassClient) DaemonInfo(_ context.Context) (*multipass.DaemonInfoReply, error) {
	return &multipass.DaemonInfoReply{}, nil
}

func (s *stubMultipassClient) Ping(_ context.Context) error { return nil }
func (s *stubMultipassClient) Close() error                 { return nil }

func TestStateRunConcurrentNoRaceOrDeadlock(t *testing.T) {
	mp := &stubMultipassClient{
		instances: []*multipass.Instance{
			{Name: "vm1", State: "Running", Ipv4: []string{"10.0.0.2"}, Image: "24.04 LTS"},
		},
	}

	var calls int
	var mu sync.Mutex
	collector := func() (*Resource, error) {
		mu.Lock()
		calls++
		c := calls
		mu.Unlock()
		if c == 2 {
			return nil, errors.New("transient metric failure")
		}
		return &Resource{
			Cpu:    &CPU{Total: 8, Available: 6},
			Memory: &Memory{Total: 16 * common.GiB, Available: 12 * common.GiB},
			Disk:   &Disk{Total: 100 * common.GiB, Available: 80 * common.GiB},
		}, nil
	}

	st := NewStateWithCollector(mp, 20*time.Millisecond, collector)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)
		st.Run(ctx)
	}()

	// Intentionally don't read st.Listen() immediately while hammering GetState() concurrently.
	// Before the fix, holding stateMu across unbuffered channel send deadlocked GetState().
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				snap := st.GetState()
				if len(snap.Instances) > 0 {
					// Mutate returned snapshot to verify immutability / isolation from internal state.
					snap.Instances[0].Name = "mutated"
				}
				time.Sleep(3 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	// Verify latest snapshot is consumable and unaffected by caller mutations.
	select {
	case snap := <-st.Listen():
		if snap.Resource == nil || snap.Resource.GetCpu().GetAvailable() != 6 {
			t.Fatalf("unexpected resource snapshot: %+v", snap.Resource)
		}
		if len(snap.Instances) != 1 || snap.Instances[0].GetName() != "vm1" {
			t.Fatalf("unexpected instances snapshot: %+v", snap.Instances)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for snapshot")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("state.Run did not exit after context cancellation")
	}
}

type fakeShellReceiver struct {
	reqs []*common.ShellRequest
	idx  int
}

func (f *fakeShellReceiver) Recv() (*common.ShellRequest, error) {
	if f.idx >= len(f.reqs) {
		return nil, io.EOF
	}
	r := f.reqs[f.idx]
	f.idx++
	return r, nil
}

type recordingWriteCloser struct {
	buf    bytes.Buffer
	closed bool
}

func (r *recordingWriteCloser) Write(p []byte) (int, error) {
	return r.buf.Write(p)
}

func (r *recordingWriteCloser) Close() error {
	r.closed = true
	return nil
}

func TestPumpShellInputResizesAndClose(t *testing.T) {
	reqs := make([]*common.ShellRequest, 0, 152)
	for i := 1; i <= 150; i++ {
		reqs = append(reqs, &common.ShellRequest{
			Width:  int64(80 + i),
			Height: int64(24 + i),
			Resize: true,
		})
	}
	reqs = append(reqs, &common.ShellRequest{
		InBuffer: []byte("0123456789abcdef"),
		Width:    230,
		Height:   174,
	})

	stdin := &recordingWriteCloser{}
	var resizes [][2]int
	done := make(chan struct{})
	pumpShellInput(
		context.Background(),
		done,
		&fakeShellReceiver{reqs: reqs},
		stdin,
		true,
		80,
		24,
		func(h, w int) error {
			resizes = append(resizes, [2]int{w, h})
			return nil
		},
	)

	if stdin.buf.String() != "0123456789abcdef" {
		t.Fatalf("stdin = %q, want %q", stdin.buf.String(), "0123456789abcdef")
	}
	if !stdin.closed {
		t.Fatal("expected stdin pipe to be closed on stream EOF")
	}
	if len(resizes) != 150 {
		t.Fatalf("expected 150 resize callbacks, got %d", len(resizes))
	}
	if last := resizes[len(resizes)-1]; last != [2]int{230, 174} {
		t.Fatalf("last resize = %v, want [230 174]", last)
	}

	// Non-PTY mode ignores resize frames cleanly.
	stdinNoPTY := &recordingWriteCloser{}
	resizeCalled := false
	pumpShellInput(
		context.Background(),
		done,
		&fakeShellReceiver{reqs: reqs},
		stdinNoPTY,
		false,
		0,
		0,
		func(_, _ int) error {
			resizeCalled = true
			return nil
		},
	)
	if resizeCalled {
		t.Fatal("expected resize callback to be skipped in non-PTY mode")
	}
	if stdinNoPTY.buf.String() != "0123456789abcdef" {
		t.Fatalf("non-PTY stdin = %q, want %q", stdinNoPTY.buf.String(), "0123456789abcdef")
	}
}

func generateTestEd25519PEM(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	block, err := goSsh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	return pem.EncodeToMemory(block)
}

func TestSSHHandshakeTimeoutAndCancel(t *testing.T) {
	// Accept TCP connections but never send an SSH banner to simulate a stalled SSH handshake.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen stalled tcp: %v", err)
	}
	defer func() { _ = lis.Close() }()

	var acceptedConns []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			acceptedConns = append(acceptedConns, c)
			mu.Unlock()
		}
	}()
	defer func() {
		mu.Lock()
		for _, c := range acceptedConns {
			_ = c.Close()
		}
		mu.Unlock()
	}()

	tcpAddr := lis.Addr().(*net.TCPAddr)
	pemKey := generateTestEd25519PEM(t)

	// 1. Handshake must respect HandshakeTimeout instead of hanging forever.
	start := time.Now()
	sessTimeout := NewSSH(SSHConfig{
		Host:             tcpAddr.IP.String(),
		Port:             tcpAddr.Port,
		Username:         "ubuntu",
		PEMBytes:         pemKey,
		HandshakeTimeout: 150 * time.Millisecond,
	})
	if _, err := sessTimeout.Start(context.Background(), nil); err == nil {
		t.Fatal("expected handshake timeout error, got nil")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handshake timeout took too long: %s", elapsed)
	}

	// 2. Handshake must abort promptly on context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start = time.Now()
	sessCancel := NewSSH(SSHConfig{
		Host:             tcpAddr.IP.String(),
		Port:             tcpAddr.Port,
		Username:         "ubuntu",
		PEMBytes:         pemKey,
		HandshakeTimeout: 10 * time.Second,
	})
	if _, err := sessCancel.Start(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on handshake cancel, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handshake cancel took too long: %s", elapsed)
	}
}

func TestSSHCloseBeforeStartDoesNotPanic(t *testing.T) {
	sess := NewSSH(SSHConfig{
		Host:     "127.0.0.1",
		Port:     1,
		Username: "ubuntu",
		PEMBytes: []byte("not-a-valid-key"),
	})

	if _, err := sess.Start(context.Background(), nil); err == nil {
		t.Fatal("expected Start to fail with invalid PEM key")
	}
	if err := sess.Resize(40, 120); err != nil {
		t.Fatalf("Resize before active session returned unexpected error: %v", err)
	}
	// Previously panicked with nil pointer dereference on s.session.Close() and s.client.Close().
	if err := sess.Close(); err != nil {
		t.Fatalf("Close returned unexpected error: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close returned unexpected error: %v", err)
	}
}

func TestParseShellMetadataValidation(t *testing.T) {
	cases := []struct {
		name       string
		pairs      []string
		wantPTY    bool
		wantWidth  int
		wantHeight int
		wantTerm   string
		wantErr    bool
	}{
		{
			name:       "valid pty default",
			pairs:      []string{"instancename", "primary", "width", "120", "height", "40", "term", "xterm-256color"},
			wantPTY:    true,
			wantWidth:  120,
			wantHeight: 40,
			wantTerm:   "xterm-256color",
		},
		{
			name:    "valid non-pty without dimensions",
			pairs:   []string{"instancename", "primary", "pty", "false"},
			wantPTY: false,
		},
		{name: "invalid pty value", pairs: []string{"instancename", "primary", "pty", "maybe"}, wantErr: true},
		{name: "missing instance", pairs: []string{"width", "120", "height", "40"}, wantErr: true},
		{name: "non-numeric width", pairs: []string{"instancename", "primary", "width", "abc", "height", "40"}, wantErr: true},
		{name: "zero height", pairs: []string{"instancename", "primary", "width", "120", "height", "0"}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(tc.pairs...))
			meta, err := parseShellMetadata(ctx)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", meta)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if meta.instanceName != "primary" || meta.requestPTY != tc.wantPTY ||
				meta.width != tc.wantWidth || meta.height != tc.wantHeight || meta.term != tc.wantTerm {
				t.Fatalf("unexpected parsed metadata: %+v", meta)
			}
		})
	}
}
