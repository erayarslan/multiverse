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

	"github.com/erayarslan/multiverse/internal/multipass"
	"github.com/erayarslan/multiverse/internal/units"
	agentpb "github.com/erayarslan/multiverse/proto/agent"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	multipasspb "github.com/erayarslan/multiverse/proto/multipass"
	goSsh "golang.org/x/crypto/ssh"
	"google.golang.org/grpc/metadata"
)

type stubMultipassClient struct {
	mu          sync.Mutex
	instances   []*multipass.Instance
	specs       map[string]multipass.InstanceSpecs
	listErr     error
	specErr     error
	infoCalls   int
	specCalls   int
	specQueried []string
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

func (s *stubMultipassClient) SSHInfo(_ context.Context, _ string) (*multipasspb.SSHInfo, error) {
	return nil, errors.New("not implemented")
}

func (s *stubMultipassClient) Launch(_ context.Context, _ *commonpb.LaunchRequest) (*commonpb.LaunchReply, error) {
	return &commonpb.LaunchReply{}, nil
}

func (s *stubMultipassClient) Get(_ context.Context, _ string) (string, error) {
	return "", errors.New("not implemented")
}

func (s *stubMultipassClient) InstanceSpecs(_ context.Context, name string) (multipass.InstanceSpecs, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.specCalls++
	s.specQueried = append(s.specQueried, name)
	if s.specErr != nil {
		return multipass.InstanceSpecs{}, s.specErr
	}
	if spec, ok := s.specs[name]; ok {
		return spec, nil
	}
	return multipass.InstanceSpecs{}, errors.New("no spec configured")
}

func (s *stubMultipassClient) Info(_ context.Context, _ *commonpb.GetInfoRequest) (*commonpb.GetInfoReply, error) {
	s.mu.Lock()
	s.infoCalls++
	s.mu.Unlock()
	return &commonpb.GetInfoReply{}, nil
}

func (s *stubMultipassClient) DaemonInfo(_ context.Context) (*multipasspb.DaemonInfoReply, error) {
	return &multipasspb.DaemonInfoReply{}, nil
}

func (s *stubMultipassClient) Ping(_ context.Context) error { return nil }
func (s *stubMultipassClient) Close() error                 { return nil }

func TestStateRunConcurrentNoRaceOrDeadlock(t *testing.T) {
	mp := &stubMultipassClient{
		instances: []*multipass.Instance{
			{Name: "vm1", State: "Running", Ipv4: []string{"10.0.0.2"}, Image: "24.04 LTS"},
		},
		specs: map[string]multipass.InstanceSpecs{
			"vm1": {CPUCores: 2, MemoryBytes: 2 * units.GiB, DiskBytes: 10 * units.GiB},
		},
	}

	var calls int
	var mu sync.Mutex
	collector := func() (*agentpb.Resource, error) {
		mu.Lock()
		calls++
		c := calls
		mu.Unlock()
		if c == 2 {
			return nil, errors.New("transient metric failure")
		}
		return &agentpb.Resource{
			Cpu:    &agentpb.CPU{Total: 8, Available: 6},
			Memory: &agentpb.Memory{Total: 16 * units.GiB, Available: 12 * units.GiB},
			Disk:   &agentpb.Disk{Total: 100 * units.GiB, Available: 80 * units.GiB},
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
		if snap.Resource == nil || snap.Resource.GetCpu().GetAvailable() != 6 || snap.Resource.GetCpu().GetAllocated() != 2 {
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

	mp.mu.Lock()
	infoCalls, specCalls := mp.infoCalls, mp.specCalls
	mp.mu.Unlock()
	if infoCalls != 0 {
		t.Fatalf("expected state poller to avoid SSH-based Info calls, got %d", infoCalls)
	}
	if specCalls == 0 {
		t.Fatal("expected state poller to fetch static specs via InstanceSpecs")
	}
}

func TestStateRetainsSpecsOnTransientError(t *testing.T) {
	mp := &stubMultipassClient{
		instances: []*multipass.Instance{
			{Name: "vm-run", State: "Running"},
			{Name: "vm-stop", State: "Stopped"},
			{Name: "vm-del", State: "Deleted"},
		},
		specs: map[string]multipass.InstanceSpecs{
			"vm-run":  {CPUCores: 2, MemoryBytes: 4 * units.GiB, DiskBytes: 20 * units.GiB},
			"vm-stop": {CPUCores: 4, MemoryBytes: 8 * units.GiB, DiskBytes: 30 * units.GiB},
			"vm-del":  {CPUCores: 4, MemoryBytes: 8 * units.GiB, DiskBytes: 50 * units.GiB},
		},
	}

	st := NewStateWithCollector(mp, time.Hour, func() (*agentpb.Resource, error) {
		return &agentpb.Resource{
			Cpu:    &agentpb.CPU{Total: 8, Available: 8},
			Memory: &agentpb.Memory{Total: 16 * units.GiB, Available: 16 * units.GiB},
			Disk:   &agentpb.Disk{Total: 100 * units.GiB, Available: 100 * units.GiB},
		}, nil
	}).(*state)

	// Poll 1: populates running CPU/RAM/disk and stopped disk, skipping Deleted VMs.
	st.pollOnce(context.Background())
	snap := st.GetState()
	if snap.Resource.GetCpu().GetAllocated() != 2 ||
		snap.Resource.GetMemory().GetAllocated() != 4*units.GiB ||
		snap.Resource.GetDisk().GetAllocated() != 50*units.GiB {
		t.Fatalf("unexpected initial allocated resources: %+v", snap.Resource)
	}
	for _, queried := range mp.specQueried {
		if queried == "vm-del" {
			t.Fatal("expected Deleted VM to be skipped during spec queries")
		}
	}

	// Poll 2: transient spec fetch error must preserve prior specs instead of wiping Allocated to 0.
	mp.specErr = errors.New("multipassd busy")
	st.pollOnce(context.Background())
	snap = st.GetState()
	if snap.Resource.GetCpu().GetAllocated() != 2 ||
		snap.Resource.GetMemory().GetAllocated() != 4*units.GiB ||
		snap.Resource.GetDisk().GetAllocated() != 50*units.GiB {
		t.Fatalf("transient spec error wiped allocated resources: %+v", snap.Resource)
	}

	// Poll 3: when vm-run transitions to Stopped, CPU/RAM drop to 0 while Disk stays 50 GiB.
	mp.specErr = nil
	mp.instances[0].State = "Stopped"
	st.pollOnce(context.Background())
	snap = st.GetState()
	if snap.Resource.GetCpu().GetAllocated() != 0 ||
		snap.Resource.GetMemory().GetAllocated() != 0 ||
		snap.Resource.GetDisk().GetAllocated() != 50*units.GiB {
		t.Fatalf("expected stopped VM to release CPU/RAM while retaining disk, got %+v", snap.Resource)
	}
}

type fakeShellReceiver struct {
	reqs []*commonpb.ShellRequest
	idx  int
}

func (f *fakeShellReceiver) Recv() (*commonpb.ShellRequest, error) {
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
	reqs := make([]*commonpb.ShellRequest, 0, 152)
	for i := 1; i <= 150; i++ {
		reqs = append(reqs, &commonpb.ShellRequest{
			Width:  int64(80 + i),
			Height: int64(24 + i),
			Resize: true,
		})
	}
	reqs = append(reqs, &commonpb.ShellRequest{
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
