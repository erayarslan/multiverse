package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/erayarslan/multiverse/internal/agent"
	"github.com/erayarslan/multiverse/internal/api"
	"github.com/erayarslan/multiverse/internal/cluster"
	"github.com/erayarslan/multiverse/internal/config"
	"github.com/erayarslan/multiverse/internal/grpcutil"
	"github.com/erayarslan/multiverse/internal/multipass"
	"github.com/erayarslan/multiverse/internal/role"
	"github.com/erayarslan/multiverse/internal/scheduler"
	"github.com/erayarslan/multiverse/internal/units"
	agentpb "github.com/erayarslan/multiverse/proto/agent"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	multipasspb "github.com/erayarslan/multiverse/proto/multipass"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func startWorkerHarness(
	t *testing.T,
	masterAddr, bindHost, nodeName string,
	mpClient multipass.Client,
	res *agentpb.Resource,
) {
	t.Helper()

	sec := grpcutil.SecurityConfig{}
	agentSrv, err := agent.NewServer(bindHost, mpClient, sec)
	if err != nil {
		t.Fatalf("agent.NewServer(%s): %v", nodeName, err)
	}
	go func() { _ = agentSrv.Serve() }()

	st := agent.NewStateWithCollector(mpClient, 50*time.Millisecond, func() (*agentpb.Resource, error) {
		return res, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	go st.Run(ctx)

	clusterCli, err := cluster.NewClient(masterAddr, nodeName, agentSrv, st, sec)
	if err != nil {
		cancel()
		agentSrv.GracefulStop()
		t.Fatalf("cluster.NewClient(%s): %v", nodeName, err)
	}
	go func() { _ = clusterCli.Sync(ctx) }()

	t.Cleanup(func() {
		cancel()
		_ = clusterCli.Close()
		agentSrv.GracefulStop()
	})
}

func TestMultipassV117ProtocolAndTLS(t *testing.T) {
	sshSrv := startMockSSHServer(t)
	daemon := startMockMultipassDaemon(t, sshSrv,
		&mockVM{
			Name:      "primary",
			Status:    multipasspb.InstanceStatus_RUNNING,
			Ipv4:      []string{"10.1.0.10", "192.168.100.10"},
			Release:   "24.04 LTS",
			OS:        "Ubuntu",
			CPUCount:  "2",
			Load:      "0.12 0.08 0.05",
			MemUsage:  "536870912",
			MemTotal:  "2147483648",
			DiskUsage: "2147483648",
			DiskTotal: "10737418240",
		},
		&mockVM{
			Name:      "stopped-box",
			Status:    multipasspb.InstanceStatus_STOPPED,
			OS:        "Ubuntu 24.04",
			CPUCount:  "1",
			MemTotal:  "1073741824",
			DiskTotal: "5368709120",
		},
		&mockVM{
			Name:   "offline-zone-vm",
			Status: multipasspb.InstanceStatus_UNAVAILABLE,
			OS:     "Ubuntu",
		},
	)

	// Reject connecting with an untrusted root CA.
	wrongPKI := generateTestPKI(t, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	badCfg := daemon.ClientConfig()
	badCfg.RootCertFile = wrongPKI.CACertPath
	badClient, err := multipass.NewClient(badCfg)
	if err != nil {
		t.Fatalf("NewClient(badCA) unexpected dial setup error: %v", err)
	}
	defer func() { _ = badClient.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := badClient.Ping(ctx); err == nil {
		t.Fatal("expected Ping to fail when multipass root CA does not match server")
	}

	// Reject missing root CA when InsecureSkipVerify is false.
	noCACfg := daemon.ClientConfig()
	noCACfg.RootCertFile = ""
	if _, err := multipass.NewClient(noCACfg); err == nil {
		t.Fatal("expected error when RootCertFile is empty and InsecureSkipVerify is false")
	}

	// Valid root CA succeeds for all Multipass v1.17.2 RPCs.
	mpClient, err := multipass.NewClient(daemon.ClientConfig())
	if err != nil {
		t.Fatalf("multipass.NewClient: %v", err)
	}
	defer func() { _ = mpClient.Close() }()

	if err := mpClient.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	di, err := mpClient.DaemonInfo(ctx)
	if err != nil {
		t.Fatalf("DaemonInfo failed: %v", err)
	}
	if di.GetCpus() != 16 || di.GetMemory() == 0 || di.GetAvailableSpace() == 0 {
		t.Fatalf("unexpected v1.17.2 DaemonInfo: %+v", di)
	}

	list, err := mpClient.List(ctx)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 instances, got %d", len(list))
	}
	byName := make(map[string]*multipass.Instance)
	for _, inst := range list {
		byName[inst.Name] = inst
	}
	if byName["offline-zone-vm"].State != "Unavailable" {
		t.Fatalf("expected v1.17.2 Unavailable state, got %q", byName["offline-zone-vm"].State)
	}
	if byName["stopped-box"].Image != "Ubuntu 24.04" {
		t.Fatalf("expected OS fallback for empty CurrentRelease, got %q", byName["stopped-box"].Image)
	}

	// InstanceSpecs must work via Multipass Get RPC for both Running and Stopped VMs (zero SSH probes).
	primarySpecs, err := mpClient.InstanceSpecs(ctx, "primary")
	if err != nil {
		t.Fatalf("InstanceSpecs(primary) failed: %v", err)
	}
	if primarySpecs.CPUCores != 2 || primarySpecs.MemoryBytes != 2*units.GiB || primarySpecs.DiskBytes != 10*units.GiB {
		t.Fatalf("unexpected primary specs: %+v", primarySpecs)
	}
	stoppedSpecs, err := mpClient.InstanceSpecs(ctx, "stopped-box")
	if err != nil {
		t.Fatalf("InstanceSpecs(stopped-box) failed: %v", err)
	}
	if stoppedSpecs.CPUCores != 1 || stoppedSpecs.MemoryBytes != 1*units.GiB || stoppedSpecs.DiskBytes != 5*units.GiB {
		t.Fatalf("unexpected stopped-box specs: %+v", stoppedSpecs)
	}

	// Launch must drain ALL 4 progress frames before returning.
	launchReply, err := mpClient.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "dev-vm",
		Image:        "24.04",
		NumCores:     2,
		MemSize:      "2G",
		DiskSpace:    "10G",
	})
	if err != nil {
		t.Fatalf("Launch failed: %v", err)
	}
	if launchReply.GetInstanceName() != "dev-vm" {
		t.Fatalf("unexpected launched name: %q", launchReply.GetInstanceName())
	}
	if got := daemon.launchProgressCount.Load(); got != 4 {
		t.Fatalf("expected Launch to drain all 4 progress frames, drained %d", got)
	}

	// Mid-stream launch error must be surfaced (previously missed because ExecuteOnce returned on frame 1).
	daemon.mu.Lock()
	daemon.launchFailAfterProgres = true
	daemon.mu.Unlock()
	if _, err := mpClient.Launch(ctx, &commonpb.LaunchRequest{InstanceName: "fail-vm"}); err == nil {
		t.Fatal("expected mid-stream launch failure to return an error")
	}

	// Password-requested non-interactive launch must fail cleanly.
	daemon.mu.Lock()
	daemon.launchFailAfterProgres = false
	daemon.launchRequirePassword = true
	daemon.mu.Unlock()
	if _, err := mpClient.Launch(ctx, &commonpb.LaunchRequest{InstanceName: "pw-vm"}); err == nil {
		t.Fatal("expected password_requested launch to return an error")
	}

	// Missing instance SSHInfo returns clean error.
	if _, err := mpClient.SSHInfo(ctx, "does-not-exist"); err == nil {
		t.Fatal("expected error for missing SSHInfo instance")
	}
}

func TestClusterMultiWorkerSchedulingAndIPv6(t *testing.T) {
	sec := grpcutil.SecurityConfig{}

	// Listen on IPv6 loopback if supported, otherwise IPv4 loopback.
	bindMaster := "[::1]:0"
	bindAgent := "::1"
	if l, err := net.Listen("tcp", bindMaster); err != nil {
		bindMaster = "127.0.0.1:0"
		bindAgent = "127.0.0.1"
	} else {
		_ = l.Close()
	}

	clusterSrv, err := cluster.NewServer(bindMaster, sec)
	if err != nil {
		t.Fatalf("cluster.NewServer: %v", err)
	}
	go func() { _ = clusterSrv.Serve() }()
	t.Cleanup(clusterSrv.GracefulStop)

	apiSrv, err := api.NewServer(bindMaster, clusterSrv, sec)
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	go func() { _ = apiSrv.Serve() }()
	t.Cleanup(apiSrv.GracefulStop)

	daemonSmall := startMockMultipassDaemon(t, nil, &mockVM{
		Name:      "existing-small",
		Status:    multipasspb.InstanceStatus_RUNNING,
		Ipv4:      []string{"10.0.1.2"},
		Release:   "24.04 LTS",
		CPUCount:  "1",
		MemTotal:  "1073741824",
		DiskTotal: "5368709120",
	})
	daemonLarge := startMockMultipassDaemon(t, nil, &mockVM{
		Name:      "existing-large",
		Status:    multipasspb.InstanceStatus_RUNNING,
		Ipv4:      []string{"10.0.2.2"},
		Release:   "24.04 LTS",
		CPUCount:  "2",
		MemTotal:  "2147483648",
		DiskTotal: "10737418240",
	})
	// Delay Info on small worker to verify IterateWorkers does NOT hold workersMu across RPCs.
	daemonSmall.mu.Lock()
	daemonSmall.infoDelay = 400 * time.Millisecond
	daemonSmall.mu.Unlock()

	mpSmall, err := multipass.NewClient(daemonSmall.ClientConfig())
	if err != nil {
		t.Fatalf("mpSmall: %v", err)
	}
	t.Cleanup(func() { _ = mpSmall.Close() })

	mpLarge, err := multipass.NewClient(daemonLarge.ClientConfig())
	if err != nil {
		t.Fatalf("mpLarge: %v", err)
	}
	t.Cleanup(func() { _ = mpLarge.Close() })

	startWorkerHarness(t, clusterSrv.Addr(), bindAgent, "worker-small", mpSmall, &agentpb.Resource{
		Cpu:    &agentpb.CPU{Total: 2, Available: 2},
		Memory: &agentpb.Memory{Total: 4 * units.GiB, Available: 2 * units.GiB},
		Disk:   &agentpb.Disk{Total: 40 * units.GiB, Available: 20 * units.GiB},
	})
	startWorkerHarness(t, clusterSrv.Addr(), bindAgent, "worker-large", mpLarge, &agentpb.Resource{
		Cpu:    &agentpb.CPU{Total: 8, Available: 8},
		Memory: &agentpb.Memory{Total: 32 * units.GiB, Available: 16 * units.GiB},
		Disk:   &agentpb.Disk{Total: 200 * units.GiB, Available: 100 * units.GiB},
	})

	// Connect a 3rd worker whose State stays nil (never sends SyncRequest).
	// Regression test: previously IterateWorkers used `break` instead of `continue` on State == nil.
	unsyncedDaemon := startMockMultipassDaemon(t, nil)
	mpUnsynced, _ := multipass.NewClient(unsyncedDaemon.ClientConfig())
	t.Cleanup(func() { _ = mpUnsynced.Close() })
	unsyncedAgent, err := agent.NewServer(bindAgent, mpUnsynced, sec)
	if err != nil {
		t.Fatalf("unsynced agent: %v", err)
	}
	go func() { _ = unsyncedAgent.Serve() }()
	t.Cleanup(unsyncedAgent.GracefulStop)

	nilState := agent.NewStateWithCollector(mpUnsynced, time.Hour, func() (*agentpb.Resource, error) {
		return nil, errors.New("not ready")
	})
	unsyncedClusterCli, err := cluster.NewClient(clusterSrv.Addr(), "worker-unsynced", unsyncedAgent, nilState, sec)
	if err != nil {
		t.Fatalf("unsynced cluster client: %v", err)
	}
	unsyncedCtx, unsyncedCancel := context.WithCancel(context.Background())
	go func() { _ = unsyncedClusterCli.Sync(unsyncedCtx) }()
	t.Cleanup(func() {
		unsyncedCancel()
		_ = unsyncedClusterCli.Close()
	})

	apiCli, err := api.NewClient(apiSrv.Addr(), sec)
	if err != nil {
		t.Fatalf("api.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = apiCli.Close() })

	ctx := context.Background()
	waitUntil(t, 5*time.Second, "both synced workers visible despite unsynced worker", func() bool {
		nodes, err := apiCli.Nodes(ctx)
		return err == nil && len(nodes.GetNodes()) == 2
	})

	// Repeated Nodes queries must consistently return BOTH workers (never truncated by nil-State worker).
	for i := 0; i < 10; i++ {
		nodes, err := apiCli.Nodes(ctx)
		if err != nil || len(nodes.GetNodes()) != 2 {
			t.Fatalf("iteration %d: expected 2 synced nodes, got %d (err=%v)", i, len(nodes.GetNodes()), err)
		}
	}

	// Slow worker in Info() must NOT block concurrent Nodes() queries.
	infoDone := make(chan error, 1)
	go func() {
		_, err := apiCli.Info(ctx)
		infoDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	if _, err := apiCli.Nodes(ctx); err != nil {
		t.Fatalf("Nodes failed while Info was running: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Nodes took %s while Info was slow; cluster lock was likely held across RPC", elapsed)
	}
	if err := <-infoDone; err != nil {
		t.Fatalf("Info failed: %v", err)
	}

	// Resource-aware Launch selects worker-large (more headroom).
	reply, err := apiCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "scheduled-vm",
		NumCores:     4,
		MemSize:      "4G",
		DiskSpace:    "10G",
	})
	if err != nil {
		t.Fatalf("Launch failed: %v", err)
	}
	if reply.GetNodeName() != "worker-large" {
		t.Fatalf("expected Launch to select worker-large, picked %q", reply.GetNodeName())
	}

	// Wait for newly launched VM to sync back to master.
	waitUntil(t, 3*time.Second, "launched VM synced to master", func() bool {
		insts, err := apiCli.Instances(ctx)
		if err != nil {
			return false
		}
		for _, inst := range insts.GetInstances() {
			if inst.GetInstance().GetName() == "scheduled-vm" {
				return true
			}
		}
		return false
	})

	// Duplicate instance name rejected with AlreadyExists.
	if _, err := apiCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "scheduled-vm",
		NumCores:     1,
		MemSize:      "1G",
		DiskSpace:    "5G",
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("expected AlreadyExists for duplicate name, got %v", err)
	}

	// Over-provisioned request rejected with ResourceExhausted.
	if _, err := apiCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "too-big",
		NumCores:     32,
		MemSize:      "64G",
		DiskSpace:    "500G",
	}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected ResourceExhausted, got %v", err)
	}

	// Invalid size rejected with InvalidArgument.
	if _, err := apiCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "bad-size",
		MemSize:      "bogus",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got %v", err)
	}

	// Explicit node pinning targets worker-small.
	pinned, err := apiCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "pinned-vm",
		NodeName:     "worker-small",
		NumCores:     1,
		MemSize:      "1G",
		DiskSpace:    "5G",
	})
	if err != nil {
		t.Fatalf("pinned launch failed: %v", err)
	}
	if pinned.GetNodeName() != "worker-small" {
		t.Fatalf("expected pinned launch on worker-small, got %q", pinned.GetNodeName())
	}
}

func TestClusterShellEndToEnd(t *testing.T) {
	sec := grpcutil.SecurityConfig{}
	sshA := startMockSSHServer(t)
	sshB := startMockSSHServer(t)

	daemonA := startMockMultipassDaemon(t, sshA,
		&mockVM{Name: "primary", Status: multipasspb.InstanceStatus_RUNNING, Ipv4: []string{"10.1.0.1"}},
		&mockVM{
			Name:        "broken-ssh",
			Status:      multipasspb.InstanceStatus_RUNNING,
			SSHOverride: true,
			SSHHost:     "127.0.0.1",
			SSHPort:     1,
			SSHUser:     "ubuntu",
			SSHPrivKey:  "invalid-pem",
		},
	)
	daemonB := startMockMultipassDaemon(t, sshB,
		&mockVM{Name: "primary", Status: multipasspb.InstanceStatus_RUNNING, Ipv4: []string{"10.2.0.1"}},
		&mockVM{Name: "unique-b", Status: multipasspb.InstanceStatus_RUNNING, Ipv4: []string{"10.2.0.2"}},
	)

	clusterSrv, err := cluster.NewServer("127.0.0.1:0", sec)
	if err != nil {
		t.Fatalf("cluster.NewServer: %v", err)
	}
	go func() { _ = clusterSrv.Serve() }()
	t.Cleanup(clusterSrv.GracefulStop)

	apiSrv, err := api.NewServer("127.0.0.1:0", clusterSrv, sec)
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	go func() { _ = apiSrv.Serve() }()
	t.Cleanup(apiSrv.GracefulStop)

	mpA, _ := multipass.NewClient(daemonA.ClientConfig())
	mpB, _ := multipass.NewClient(daemonB.ClientConfig())
	t.Cleanup(func() {
		_ = mpA.Close()
		_ = mpB.Close()
	})

	defaultRes := &agentpb.Resource{
		Cpu:    &agentpb.CPU{Total: 4, Available: 4},
		Memory: &agentpb.Memory{Total: 8 * units.GiB, Available: 8 * units.GiB},
		Disk:   &agentpb.Disk{Total: 50 * units.GiB, Available: 50 * units.GiB},
	}
	startWorkerHarness(t, clusterSrv.Addr(), "127.0.0.1", "worker-a", mpA, defaultRes)
	startWorkerHarness(t, clusterSrv.Addr(), "127.0.0.1", "worker-b", mpB, defaultRes)

	apiCli, err := api.NewClient(apiSrv.Addr(), sec)
	if err != nil {
		t.Fatalf("api.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = apiCli.Close() })

	ctx := context.Background()
	waitUntil(t, 5*time.Second, "both workers synced", func() bool {
		nodes, err := apiCli.Nodes(ctx)
		return err == nil && len(nodes.GetNodes()) == 2
	})

	// 1. Ambiguous shell routing without nodeName must return FailedPrecondition.
	err = apiCli.ShellWithIO(ctx, api.ShellIO{
		InstanceName: "primary",
		Stdin:        strings.NewReader("exit 0\n"),
		Stdout:       io.Discard,
		Stderr:       io.Discard,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition for ambiguous instance name, got %v", err)
	}

	// 2. Disambiguated shell with stdout, stderr, large stdin (>64KiB), TERM forwarding, and rapid resizes.
	largePayload := strings.Repeat("A", 70*1024)
	inR, inW := io.Pipe()
	var stdoutBuf, stderrBuf bytes.Buffer
	resizeCh := make(chan api.ShellSize, 32)

	shellDone := make(chan error, 1)
	go func() {
		shellDone <- apiCli.ShellWithIO(ctx, api.ShellIO{
			InstanceName: "primary",
			NodeName:     "worker-b",
			Term:         "xterm-256color",
			Width:        100,
			Height:       30,
			Stdin:        inR,
			Stdout:       &stdoutBuf,
			Stderr:       &stderrBuf,
			ResizeCh:     resizeCh,
		})
	}()

	select {
	case pty := <-sshB.ptyCh:
		if pty.Term != "xterm-256color" || pty.Width != 100 || pty.Height != 30 {
			t.Fatalf("unexpected PTY request on worker-b: %+v", pty)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PTY request on worker-b")
	}

	// Fire concurrent resizes alongside stdin traffic.
	for i := 0; i < 20; i++ {
		resizeCh <- api.ShellSize{Width: 101 + i, Height: 31 + i}
	}
	_, _ = io.WriteString(inW, "echo hello-world\n")
	_, _ = io.WriteString(inW, "err something-stderr\n")
	_, _ = io.WriteString(inW, "len "+largePayload+"\n")
	_, _ = io.WriteString(inW, "exit 42\n")
	_ = inW.Close()

	shellErr := <-shellDone
	var exitErr *api.ExitCodeError
	if !errors.As(shellErr, &exitErr) || exitErr.Code != 42 {
		t.Fatalf("expected ExitCodeError(42), got %v", shellErr)
	}
	if !strings.Contains(stdoutBuf.String(), "hello-world") {
		t.Fatalf("stdout missing hello-world: %q", stdoutBuf.String())
	}
	if !strings.Contains(stdoutBuf.String(), "LEN=71680") {
		t.Fatalf("large stdin payload truncated; stdout=%q", stdoutBuf.String())
	}
	if !strings.Contains(stderrBuf.String(), "something-stderr") {
		t.Fatalf("stderr missing expected line: %q", stderrBuf.String())
	}
	select {
	case <-sshB.resizeCh:
	case <-time.After(time.Second):
		t.Fatal("expected at least one window-change event on SSH server")
	}

	// 3. Abrupt client disconnect while remote shell hangs (with stdin still open) must tear down worker SSH session without panic or leak.
	hangCtx, hangCancel := context.WithCancel(context.Background())
	hangInR, hangInW := io.Pipe()
	hangOutR, hangOutW := io.Pipe()
	hangDone := make(chan error, 1)
	go func() {
		hangDone <- apiCli.ShellWithIO(hangCtx, api.ShellIO{
			InstanceName: "unique-b",
			Stdin:        hangInR,
			Stdout:       hangOutW,
			Stderr:       io.Discard,
		})
	}()
	_, _ = io.WriteString(hangInW, "hang\n")

	buf := make([]byte, 64)
	n, err := hangOutR.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "HANGING") {
		t.Fatalf("expected HANGING banner, got %q (err=%v)", string(buf[:n]), err)
	}
	if sshB.activeSessions.Load() < 1 {
		t.Fatal("expected active SSH session on worker-b")
	}

	// Abruptly cancel client context without closing stdin.
	hangCancel()
	_ = hangInW.Close()
	_ = hangOutR.Close()
	if hangErr := <-hangDone; hangErr == nil {
		t.Fatal("expected error when hanging shell context is canceled")
	}

	waitUntil(t, 3*time.Second, "worker SSH session cleaned up after client disconnect", func() bool {
		return sshB.activeSessions.Load() == 0
	})

	// 4. SSH startup failure (invalid private key) must return clean error without crashing worker in ssh.Close().
	if err := apiCli.ShellWithIO(ctx, api.ShellIO{
		InstanceName: "broken-ssh",
		Stdin:        strings.NewReader(""),
		Stdout:       io.Discard,
		Stderr:       io.Discard,
	}); err == nil {
		t.Fatal("expected error for broken-ssh instance")
	}

	// Worker-a must still be alive and responsive after the failed SSH session.
	var okOut bytes.Buffer
	if err := apiCli.ShellWithIO(ctx, api.ShellIO{
		InstanceName: "primary",
		NodeName:     "worker-a",
		Stdin:        strings.NewReader("echo still-alive\nexit 0\n"),
		Stdout:       &okOut,
		Stderr:       io.Discard,
	}); err != nil {
		t.Fatalf("worker-a unhealthy after SSH error: %v", err)
	}
	if !strings.Contains(okOut.String(), "still-alive") {
		t.Fatalf("expected still-alive output, got %q", okOut.String())
	}

	// 5. Non-TTY piped shell (NoPTY: true) skips pty-req and keeps stdout/stderr clean.
	ptyBefore := sshB.ptyCount.Load()
	var pipeOut, pipeErr bytes.Buffer
	if err := apiCli.ShellWithIO(ctx, api.ShellIO{
		InstanceName: "unique-b",
		NoPTY:        true,
		Stdin:        strings.NewReader("echo raw-stdout\nerr raw-stderr\nexit 0\n"),
		Stdout:       &pipeOut,
		Stderr:       &pipeErr,
	}); err != nil {
		t.Fatalf("non-PTY shell failed: %v", err)
	}
	if sshB.ptyCount.Load() != ptyBefore {
		t.Fatalf("expected no pty-req for NoPTY shell, ptyCount went from %d to %d", ptyBefore, sshB.ptyCount.Load())
	}
	if !strings.Contains(pipeOut.String(), "raw-stdout") || !strings.Contains(pipeErr.String(), "raw-stderr") {
		t.Fatalf("unexpected non-PTY output stdout=%q stderr=%q", pipeOut.String(), pipeErr.String())
	}

	// 6. Concurrent stdin writes/resizes while remote exits must not panic or truncate trailing output/ExitCode.
	for iter := 0; iter < 5; iter++ {
		raceInR, raceInW := io.Pipe()
		raceResizeCh := make(chan api.ShellSize, 64)
		var raceOut bytes.Buffer
		raceDone := make(chan error, 1)
		go func() {
			raceDone <- apiCli.ShellWithIO(ctx, api.ShellIO{
				InstanceName: "unique-b",
				Width:        80,
				Height:       24,
				Stdin:        raceInR,
				Stdout:       &raceOut,
				Stderr:       io.Discard,
				ResizeCh:     raceResizeCh,
			})
		}()

		_, _ = io.WriteString(raceInW, "burst-exit 7\n")
		// Keep sending resizes and stdin right across remote exit to stress proxy & agent teardown.
		stopSpam := make(chan struct{})
		go func() {
			for i := 0; i < 40; i++ {
				select {
				case <-stopSpam:
					return
				default:
				}
				select {
				case raceResizeCh <- api.ShellSize{Width: 90 + i, Height: 30 + i}:
				default:
				}
				_, _ = io.WriteString(raceInW, "noop\n")
				time.Sleep(time.Millisecond)
			}
		}()

		raceErr := <-raceDone
		close(stopSpam)
		_ = raceInW.Close()

		var raceExit *api.ExitCodeError
		if !errors.As(raceErr, &raceExit) || raceExit.Code != 7 {
			t.Fatalf("iter %d: expected ExitCodeError(7) without premature cancel, got %v", iter, raceErr)
		}
		if !strings.Contains(raceOut.String(), "trailing-output-before-exit") {
			t.Fatalf("iter %d: trailing output truncated: %q", iter, raceOut.String())
		}
	}
}

func TestWorkerReconnectAfterMasterRestart(t *testing.T) {
	sec := grpcutil.SecurityConfig{}

	// Reserve a free port, close it, and reuse it across master restarts.
	tmpLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	masterAddr := tmpLis.Addr().String()
	_ = tmpLis.Close()

	master1, err := cluster.NewServer(masterAddr, sec)
	if err != nil {
		t.Fatalf("master1: %v", err)
	}
	go func() { _ = master1.Serve() }()

	daemon := startMockMultipassDaemon(t, nil, &mockVM{
		Name:   "vm-reconnect",
		Status: multipasspb.InstanceStatus_RUNNING,
	})
	mpClient, _ := multipass.NewClient(daemon.ClientConfig())
	t.Cleanup(func() { _ = mpClient.Close() })

	startWorkerHarness(t, masterAddr, "127.0.0.1", "resilient-node", mpClient, &agentpb.Resource{
		Cpu:    &agentpb.CPU{Total: 4, Available: 4},
		Memory: &agentpb.Memory{Total: 8 * units.GiB, Available: 8 * units.GiB},
		Disk:   &agentpb.Disk{Total: 50 * units.GiB, Available: 50 * units.GiB},
	})

	waitUntil(t, 5*time.Second, "worker joined master1", func() bool {
		found := false
		master1.IterateWorkers(func(info *cluster.WorkerInfo) bool {
			if info.NodeName == "resilient-node" {
				found = true
			}
			return true
		})
		return found
	})

	// Stop master1 completely, pause briefly, and bring up master2 on the same address.
	master1.GracefulStop()
	time.Sleep(300 * time.Millisecond)

	master2, err := cluster.NewServer(masterAddr, sec)
	if err != nil {
		t.Fatalf("master2: %v", err)
	}
	go func() { _ = master2.Serve() }()
	t.Cleanup(master2.GracefulStop)

	waitUntil(t, 8*time.Second, "worker reconnected and synced to master2", func() bool {
		found := false
		master2.IterateWorkers(func(info *cluster.WorkerInfo) bool {
			if info.NodeName == "resilient-node" && len(info.State.GetInstances()) == 1 {
				found = true
			}
			return true
		})
		return found
	})
}

func TestClusterMTLSAndAuthTokenSecurity(t *testing.T) {
	pki := generateTestPKI(t, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")})
	otherPKI := generateTestPKI(t, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})

	serverSec := grpcutil.SecurityConfig{
		TLSCertFile:   pki.ServerCert,
		TLSKeyFile:    pki.ServerKey,
		TLSCAFile:     pki.CACertPath,
		TLSClientAuth: true,
		AuthToken:     "super-secret-homelab-token",
	}
	clientSec := grpcutil.SecurityConfig{
		TLSCertFile:   pki.ClientCert,
		TLSKeyFile:    pki.ClientKey,
		TLSCAFile:     pki.CACertPath,
		TLSServerName: "localhost",
		AuthToken:     "super-secret-homelab-token",
	}

	// Non-loopback bind without TLS+auth must fail; with TLS+auth must succeed.
	if _, err := cluster.NewServer("0.0.0.0:0", grpcutil.SecurityConfig{}); err == nil {
		t.Fatal("expected non-loopback cluster server without TLS+auth to fail")
	}

	clusterSrv, err := cluster.NewServer("127.0.0.1:0", serverSec)
	if err != nil {
		t.Fatalf("cluster.NewServer(mTLS): %v", err)
	}
	go func() { _ = clusterSrv.Serve() }()
	t.Cleanup(clusterSrv.GracefulStop)

	apiSrv, err := api.NewServer("127.0.0.1:0", clusterSrv, serverSec)
	if err != nil {
		t.Fatalf("api.NewServer(mTLS): %v", err)
	}
	go func() { _ = apiSrv.Serve() }()
	t.Cleanup(apiSrv.GracefulStop)

	sshSrv := startMockSSHServer(t)
	daemon := startMockMultipassDaemon(t, sshSrv, &mockVM{
		Name:   "secure-vm",
		Status: multipasspb.InstanceStatus_RUNNING,
		Ipv4:   []string{"10.9.0.1"},
	})
	mpClient, _ := multipass.NewClient(daemon.ClientConfig())
	t.Cleanup(func() { _ = mpClient.Close() })

	// Worker's agent uses serverSec (mTLS server) while cluster client uses clientSec (mTLS client).
	agentSrv, err := agent.NewServer("127.0.0.1", mpClient, serverSec)
	if err != nil {
		t.Fatalf("agent.NewServer(mTLS): %v", err)
	}
	go func() { _ = agentSrv.Serve() }()
	t.Cleanup(agentSrv.GracefulStop)

	st := agent.NewStateWithCollector(mpClient, 50*time.Millisecond, func() (*agentpb.Resource, error) {
		return &agentpb.Resource{
			Cpu:    &agentpb.CPU{Total: 4, Available: 4},
			Memory: &agentpb.Memory{Total: 8 * units.GiB, Available: 8 * units.GiB},
			Disk:   &agentpb.Disk{Total: 50 * units.GiB, Available: 50 * units.GiB},
		}, nil
	})
	wCtx, wCancel := context.WithCancel(context.Background())
	go st.Run(wCtx)
	t.Cleanup(wCancel)

	clusterCli, err := cluster.NewClient(clusterSrv.Addr(), "secure-node", agentSrv, st, clientSec)
	if err != nil {
		t.Fatalf("cluster.NewClient(mTLS): %v", err)
	}
	go func() { _ = clusterCli.Sync(wCtx) }()
	t.Cleanup(func() { _ = clusterCli.Close() })

	// Master dials agent with its serverSec (which also includes ServerCert/Key + CA + Token — wait:
	// server cert has ExtKeyUsageServerAuth only, so let's verify client calls on API server with proper mTLS client!).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Plaintext client fails against TLS API server.
	plainCli, err := api.NewClient(apiSrv.Addr(), grpcutil.SecurityConfig{})
	if err != nil {
		t.Fatalf("plain client init: %v", err)
	}
	defer func() { _ = plainCli.Close() }()
	if _, err := plainCli.Nodes(ctx); err == nil {
		t.Fatal("expected plaintext client to fail against mTLS server")
	}

	// 2. Untrusted client certificate fails mTLS handshake.
	untrustedCli, err := api.NewClient(apiSrv.Addr(), grpcutil.SecurityConfig{
		TLSCertFile:   otherPKI.ClientCert,
		TLSKeyFile:    otherPKI.ClientKey,
		TLSCAFile:     pki.CACertPath,
		TLSServerName: "localhost",
		AuthToken:     "super-secret-homelab-token",
	})
	if err != nil {
		t.Fatalf("untrusted client init: %v", err)
	}
	defer func() { _ = untrustedCli.Close() }()
	if _, err := untrustedCli.Nodes(ctx); err == nil {
		t.Fatal("expected untrusted client cert to fail mTLS handshake")
	}

	// 3. Valid mTLS cert with missing/wrong bearer token gets Unauthenticated.
	wrongTokenSec := clientSec
	wrongTokenSec.AuthToken = "wrong-token"
	wrongTokenCli, err := api.NewClient(apiSrv.Addr(), wrongTokenSec)
	if err != nil {
		t.Fatalf("wrong token client init: %v", err)
	}
	defer func() { _ = wrongTokenCli.Close() }()
	if _, err := wrongTokenCli.Nodes(ctx); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated for wrong bearer token, got %v", err)
	}

	// 4. Valid mTLS cert + valid token succeeds!
	authedCli, err := api.NewClient(apiSrv.Addr(), clientSec)
	if err != nil {
		t.Fatalf("authed client init: %v", err)
	}
	defer func() { _ = authedCli.Close() }()

	waitUntil(t, 5*time.Second, "secure worker synced", func() bool {
		nodes, err := authedCli.Nodes(ctx)
		return err == nil && len(nodes.GetNodes()) == 1
	})

	// 5. End-to-end Info, Launch, and Shell all succeed across mTLS + Bearer auth (client -> master -> worker agent).
	if infoReply, err := authedCli.Info(ctx); err != nil || len(infoReply.GetInstances()) != 1 {
		t.Fatalf("mTLS Info failed: reply=%+v err=%v", infoReply, err)
	}
	if launchReply, err := authedCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "mtls-vm",
		NumCores:     1,
		MemSize:      "1G",
		DiskSpace:    "5G",
	}); err != nil || launchReply.GetNodeName() != "secure-node" {
		t.Fatalf("mTLS Launch failed: reply=%+v err=%v", launchReply, err)
	}
	var mtlsShellOut bytes.Buffer
	if err := authedCli.ShellWithIO(ctx, api.ShellIO{
		InstanceName: "secure-vm",
		Stdin:        strings.NewReader("echo mtls-shell-ok\nexit 0\n"),
		Stdout:       &mtlsShellOut,
		Stderr:       io.Discard,
	}); err != nil {
		t.Fatalf("mTLS Shell failed: %v", err)
	}
	if !strings.Contains(mtlsShellOut.String(), "mtls-shell-ok") {
		t.Fatalf("unexpected mTLS shell output: %q", mtlsShellOut.String())
	}
}

func TestClusterServerTLSWithBearerTokenNoMTLS(t *testing.T) {
	pki := generateTestPKI(t, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")})

	// Standard server-only certificates (ExtKeyUsageServerAuth only) + CA for outbound verification + Bearer token (NO mTLS).
	nodeSec := grpcutil.SecurityConfig{
		TLSCertFile:   pki.ServerOnlyCert,
		TLSKeyFile:    pki.ServerOnlyKey,
		TLSCAFile:     pki.CACertPath,
		TLSClientAuth: false,
		AuthToken:     "bearer-only-secret",
	}
	// CLI client has NO client certificate — only CA + Bearer token.
	cliSec := grpcutil.SecurityConfig{
		TLSCAFile:     pki.CACertPath,
		TLSServerName: "localhost",
		AuthToken:     "bearer-only-secret",
	}

	clusterSrv, err := cluster.NewServer("127.0.0.1:0", nodeSec)
	if err != nil {
		t.Fatalf("cluster.NewServer: %v", err)
	}
	go func() { _ = clusterSrv.Serve() }()
	t.Cleanup(clusterSrv.GracefulStop)

	apiSrv, err := api.NewServer("127.0.0.1:0", clusterSrv, nodeSec)
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	go func() { _ = apiSrv.Serve() }()
	t.Cleanup(apiSrv.GracefulStop)

	sshSrv := startMockSSHServer(t)
	daemon := startMockMultipassDaemon(t, sshSrv, &mockVM{
		Name:   "tls-token-vm",
		Status: multipasspb.InstanceStatus_RUNNING,
		Ipv4:   []string{"10.11.0.1"},
	})
	mpClient, _ := multipass.NewClient(daemon.ClientConfig())
	t.Cleanup(func() { _ = mpClient.Close() })

	agentSrv, err := agent.NewServer("127.0.0.1", mpClient, nodeSec)
	if err != nil {
		t.Fatalf("agent.NewServer: %v", err)
	}
	go func() { _ = agentSrv.Serve() }()
	t.Cleanup(agentSrv.GracefulStop)

	st := agent.NewStateWithCollector(mpClient, 50*time.Millisecond, func() (*agentpb.Resource, error) {
		return &agentpb.Resource{
			Cpu:    &agentpb.CPU{Total: 4, Available: 4},
			Memory: &agentpb.Memory{Total: 8 * units.GiB, Available: 8 * units.GiB},
			Disk:   &agentpb.Disk{Total: 50 * units.GiB, Available: 50 * units.GiB},
		}, nil
	})
	wCtx, wCancel := context.WithCancel(context.Background())
	go st.Run(wCtx)
	t.Cleanup(wCancel)

	clusterCli, err := cluster.NewClient(clusterSrv.Addr(), "tls-node", agentSrv, st, nodeSec.OutboundClientConfig())
	if err != nil {
		t.Fatalf("cluster.NewClient: %v", err)
	}
	go func() { _ = clusterCli.Sync(wCtx) }()
	t.Cleanup(func() { _ = clusterCli.Close() })

	apiCli, err := api.NewClient(apiSrv.Addr(), cliSec)
	if err != nil {
		t.Fatalf("api.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = apiCli.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	waitUntil(t, 5*time.Second, "server-TLS worker synced", func() bool {
		nodes, err := apiCli.Nodes(ctx)
		return err == nil && len(nodes.GetNodes()) == 1
	})

	// Master -> worker agent calls succeed using server-TLS + Bearer token without client certs!
	if infoReply, err := apiCli.Info(ctx); err != nil || len(infoReply.GetInstances()) != 1 {
		t.Fatalf("Info over server-TLS+token failed: reply=%+v err=%v", infoReply, err)
	}
	var shellOut bytes.Buffer
	if err := apiCli.ShellWithIO(ctx, api.ShellIO{
		InstanceName: "tls-token-vm",
		NoPTY:        true,
		Stdin:        strings.NewReader("echo server-tls-ok\nexit 0\n"),
		Stdout:       &shellOut,
		Stderr:       io.Discard,
	}); err != nil {
		t.Fatalf("Shell over server-TLS+token failed: %v", err)
	}
	if !strings.Contains(shellOut.String(), "server-tls-ok") {
		t.Fatalf("unexpected shell output: %q", shellOut.String())
	}

	// Verify Info returns an error if all workers' agent servers fail.
	agentSrv.GracefulStop()
	if _, err := apiCli.Info(ctx); err == nil {
		t.Fatal("expected Info to return an error when all workers fail")
	}
}

func TestClusterSchedulerEndToEnd(t *testing.T) {
	sec := grpcutil.SecurityConfig{}

	clusterSrv, err := cluster.NewServer("127.0.0.1:0", sec)
	if err != nil {
		t.Fatalf("cluster.NewServer: %v", err)
	}
	go func() { _ = clusterSrv.Serve() }()
	t.Cleanup(clusterSrv.GracefulStop)

	apiSrv, err := api.NewServerWithScheduler("127.0.0.1:0", clusterSrv, sec, scheduler.Config{
		DefaultPolicy: scheduler.PolicySpread,
	})
	if err != nil {
		t.Fatalf("api.NewServerWithScheduler: %v", err)
	}
	go func() { _ = apiSrv.Serve() }()
	t.Cleanup(apiSrv.GracefulStop)

	startLabeledWorker := func(nodeName string, mpClient multipass.Client, res *agentpb.Resource, labels map[string]string, unschedulable bool, resCPU int32, resMem uint64) {
		agentSrv, err := agent.NewServer("127.0.0.1", mpClient, sec)
		if err != nil {
			t.Fatalf("agent.NewServer(%s): %v", nodeName, err)
		}
		go func() { _ = agentSrv.Serve() }()

		st := agent.NewStateWithOptions(mpClient, agent.StateOptions{
			Interval:        50 * time.Millisecond,
			Labels:          labels,
			Unschedulable:   unschedulable,
			ReserveCPU:      resCPU,
			ReserveMemBytes: resMem,
			ResourceCollector: func() (*agentpb.Resource, error) {
				return res, nil
			},
		})
		wCtx, wCancel := context.WithCancel(context.Background())
		go st.Run(wCtx)

		clusterCli, err := cluster.NewClient(clusterSrv.Addr(), nodeName, agentSrv, st, sec)
		if err != nil {
			wCancel()
			agentSrv.GracefulStop()
			t.Fatalf("cluster.NewClient(%s): %v", nodeName, err)
		}
		go func() { _ = clusterCli.Sync(wCtx) }()

		t.Cleanup(func() {
			wCancel()
			_ = clusterCli.Close()
			agentSrv.GracefulStop()
		})
	}

	daemonNVMe := startMockMultipassDaemon(t, nil,
		&mockVM{
			Name:      "existing-nvme",
			Status:    multipasspb.InstanceStatus_RUNNING,
			CPUCount:  "2",
			MemTotal:  "2147483648", // 2 GiB
			DiskTotal: "10737418240",
		},
		&mockVM{
			Name:      "stopped-nvme",
			Status:    multipasspb.InstanceStatus_STOPPED,
			CPUCount:  "4",
			MemTotal:  "8589934592",  // 8 GiB (must NOT count against active RAM/CPU)
			DiskTotal: "32212254720", // 30 GiB (MUST count against allocated disk!)
		},
	)
	daemonHDD := startMockMultipassDaemon(t, nil)
	daemonCordoned := startMockMultipassDaemon(t, nil)

	mpNVMe, _ := multipass.NewClient(daemonNVMe.ClientConfig())
	mpHDD, _ := multipass.NewClient(daemonHDD.ClientConfig())
	mpCordoned, _ := multipass.NewClient(daemonCordoned.ClientConfig())
	t.Cleanup(func() {
		_ = mpNVMe.Close()
		_ = mpHDD.Close()
		_ = mpCordoned.Close()
	})

	// node-nvme: 8 CPU (2 reserved, 2 allocated -> 4 free), 16 GiB RAM (2 reserved, 2 allocated -> 12 free).
	startLabeledWorker("node-nvme", mpNVMe, &agentpb.Resource{
		Cpu:    &agentpb.CPU{Total: 8, Available: 6},
		Memory: &agentpb.Memory{Total: 16 * units.GiB, Available: 14 * units.GiB},
		Disk:   &agentpb.Disk{Total: 100 * units.GiB, Available: 90 * units.GiB},
	}, map[string]string{"disk": "nvme", "env": "prod"}, false, 2, 2*units.GiB)

	// node-hdd: 8 CPU (0 reserved, 0 allocated -> 8 free), 16 GiB RAM (0 reserved -> 16 free).
	startLabeledWorker("node-hdd", mpHDD, &agentpb.Resource{
		Cpu:    &agentpb.CPU{Total: 8, Available: 8},
		Memory: &agentpb.Memory{Total: 16 * units.GiB, Available: 16 * units.GiB},
		Disk:   &agentpb.Disk{Total: 100 * units.GiB, Available: 100 * units.GiB},
	}, map[string]string{"disk": "hdd", "env": "prod"}, false, 0, 0)

	// node-cordoned: huge host, marked unschedulable.
	startLabeledWorker("node-cordoned", mpCordoned, &agentpb.Resource{
		Cpu:    &agentpb.CPU{Total: 32, Available: 32},
		Memory: &agentpb.Memory{Total: 64 * units.GiB, Available: 64 * units.GiB},
		Disk:   &agentpb.Disk{Total: 500 * units.GiB, Available: 500 * units.GiB},
	}, map[string]string{"disk": "nvme", "env": "prod"}, true, 0, 0)

	apiCli, err := api.NewClient(apiSrv.Addr(), sec)
	if err != nil {
		t.Fatalf("api.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = apiCli.Close() })

	ctx := context.Background()
	waitUntil(t, 5*time.Second, "all 3 labeled workers synced", func() bool {
		nodes, err := apiCli.Nodes(ctx)
		if err != nil || len(nodes.GetNodes()) != 3 {
			return false
		}
		for _, n := range nodes.GetNodes() {
			if n.GetName() == "node-nvme" &&
				n.GetResource().GetCpu().GetAllocated() == 2 &&
				n.GetResource().GetMemory().GetAllocated() == 2*units.GiB &&
				n.GetResource().GetDisk().GetAllocated() == 40*units.GiB {
				return true
			}
		}
		return false
	})

	// 1. Node selector routes exclusively to node-nvme (ignoring cordoned node-cordoned).
	selReply, err := apiCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "nvme-app",
		NumCores:     2,
		MemSize:      "2G",
		DiskSpace:    "10G",
		NodeSelector: map[string]string{"disk": "nvme"},
	})
	if err != nil || selReply.GetNodeName() != "node-nvme" {
		t.Fatalf("expected node_selector={disk:nvme} to pick node-nvme, got reply=%+v err=%v", selReply, err)
	}

	// 2. Binpack policy packs onto the fuller node-nvme (now 2 free cores left) instead of empty node-hdd.
	packReply, err := apiCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName:   "packed-vm",
		NumCores:       4, // burstable limit (<= 6 allocatable on node-nvme)
		RequestCores:   2, // fits remaining 2 free cores on node-nvme!
		MemSize:        "4G",
		RequestMemSize: "2G",
		DiskSpace:      "10G",
		Policy:         "binpack",
	})
	if err != nil || packReply.GetNodeName() != "node-nvme" {
		t.Fatalf("expected binpack burstable launch to pick node-nvme, got reply=%+v err=%v", packReply, err)
	}

	// 3. Now node-nvme has 0 free CPU (2 existing + 2 nvme-app + 2 packed-vm = 6 allocatable);
	// another launch for disk=nvme must immediately fail with ResourceExhausted even before next sync!
	if _, err := apiCli.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName: "nvme-overflow",
		NumCores:     1,
		MemSize:      "1G",
		DiskSpace:    "5G",
		NodeSelector: map[string]string{"disk": "nvme"},
	}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected ResourceExhausted on saturated node-nvme, got %v", err)
	}
}

func TestRoleCLIEndToEnd(t *testing.T) {
	sshSrv := startMockSSHServer(t)
	daemon := startMockMultipassDaemon(t, sshSrv,
		&mockVM{
			Name:      "primary",
			Status:    multipasspb.InstanceStatus_RUNNING,
			Ipv4:      []string{"10.0.0.10", "10.0.0.11"},
			Release:   "24.04 LTS",
			OS:        "Ubuntu",
			CPUCount:  "2",
			Load:      "0.05 0.02 0.01",
			MemUsage:  "536870912",
			MemTotal:  "2147483648",
			DiskUsage: "1073741824",
			DiskTotal: "5368709120",
		},
		&mockVM{
			Name:      "stopped",
			Status:    multipasspb.InstanceStatus_STOPPED,
			OS:        "Ubuntu",
			CPUCount:  "1",
			MemTotal:  "1073741824",
			DiskTotal: "5368709120",
		},
	)

	getPort := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen free port: %v", err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		return addr
	}
	masterAddr := getPort()
	apiAddr := getPort()
	mpCfg := daemon.ClientConfig()

	baseArgs := []string{
		"-master-addr", masterAddr,
		"-api-server-addr", apiAddr,
		"-multipass-addr", mpCfg.Target,
		"-multipass-cert-file", mpCfg.CertFile,
		"-multipass-key-file", mpCfg.KeyFile,
		"-multipass-root-cert-file", mpCfg.RootCertFile,
		"-node-name", "homelab-test",
		"-auth-token", "e2e-token",
		"-state-sync-interval", "100ms",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	masterCfg, err := config.ParseConfig(append([]string{"-master"}, baseArgs...))
	if err != nil {
		t.Fatalf("master config: %v", err)
	}
	mRole := role.NewMaster(masterCfg)
	if err := mRole.Execute(ctx); err != nil {
		t.Fatalf("master.Execute: %v", err)
	}
	t.Cleanup(func() { _ = mRole.GracefulShutdown() })

	workerCfg, err := config.ParseConfig(append([]string{"-worker"}, baseArgs...))
	if err != nil {
		t.Fatalf("worker config: %v", err)
	}
	wRole := role.NewWorker(workerCfg)
	if err := wRole.Execute(ctx); err != nil {
		t.Fatalf("worker.Execute: %v", err)
	}
	t.Cleanup(func() { _ = wRole.GracefulShutdown() })

	runClient := func(extra ...string) string {
		args := append([]string{"-client"}, baseArgs...)
		args = append(args, extra...)
		cCfg, err := config.ParseConfig(args)
		if err != nil {
			t.Fatalf("client config %v: %v", extra, err)
		}
		var out bytes.Buffer
		cRole := role.NewClientWithWriter(cCfg, nil, &out)
		if err := cRole.Execute(ctx); err != nil {
			t.Fatalf("client.Execute(%v): %v", extra, err)
		}
		if err := cRole.GracefulShutdown(); err != nil {
			t.Fatalf("client.GracefulShutdown: %v", err)
		}
		return out.String()
	}

	waitUntil(t, 5*time.Second, "worker visible via role client -nodes", func() bool {
		cCfg, _ := config.ParseConfig(append([]string{"-client", "-nodes"}, baseArgs...))
		var out bytes.Buffer
		cRole := role.NewClientWithWriter(cCfg, nil, &out)
		err := cRole.Execute(ctx)
		_ = cRole.GracefulShutdown()
		return err == nil && strings.Contains(out.String(), "homelab-test")
	})

	nodesOut := runClient("-nodes")
	if !strings.Contains(nodesOut, "homelab-test") || !strings.Contains(nodesOut, "GiB") {
		t.Fatalf("unexpected -nodes output:\n%s", nodesOut)
	}

	instOut := runClient("-instances")
	if !strings.Contains(instOut, "primary") || !strings.Contains(instOut, "10.0.0.10, 10.0.0.11") {
		t.Fatalf("unexpected -instances output:\n%s", instOut)
	}

	infoOut := runClient("-info")
	if !strings.Contains(infoOut, "primary") || !strings.Contains(infoOut, "stopped") || !strings.Contains(infoOut, "1.0GiB out of 5.0GiB") {
		t.Fatalf("unexpected -info output:\n%s", infoOut)
	}

	launchOut := runClient("-launch", "-launch-instance-name", "cli-vm", "-launch-num-cores", "1", "-launch-mem-size", "512M", "-launch-disk-space", "1G")
	if !strings.Contains(launchOut, "instance cli-vm launched on node homelab-test") {
		t.Fatalf("unexpected -launch output:\n%s", launchOut)
	}
}
