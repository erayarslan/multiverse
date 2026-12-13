//go:build multipass

package integration

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/erayarslan/multiverse/internal/api"
	"github.com/erayarslan/multiverse/internal/config"
	"github.com/erayarslan/multiverse/internal/grpcutil"
	"github.com/erayarslan/multiverse/internal/multipass"
	"github.com/erayarslan/multiverse/internal/role"
	commonpb "github.com/erayarslan/multiverse/proto/common"
)

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// TestRealMultipassE2E exercises multiverse end-to-end against a real Multipass v1.17+ daemon.
// Run with: go test -race -tags=multipass -timeout=20m -v ./test/integration/...
func TestRealMultipassE2E(t *testing.T) {
	homeDir, _ := os.UserHomeDir()
	configDir, _ := os.UserConfigDir()
	defaults := config.DefaultMultipassPaths(
		runtime.GOOS,
		homeDir,
		configDir,
		os.Getenv("LOCALAPPDATA"),
		os.Getenv("ProgramData"),
	)

	mpAddr := envOrDefault("MULTIPASS_ADDR", defaults.Addr)
	mpCert := envOrDefault("MULTIPASS_CERT_FILE", defaults.CertFile)
	mpKey := envOrDefault("MULTIPASS_KEY_FILE", defaults.KeyFile)
	mpRootCert := envOrDefault("MULTIPASS_ROOT_CERT_FILE", defaults.RootCertFile)
	mpInsecure := os.Getenv("MULTIPASS_INSECURE") == "1"

	// If default root CA isn't readable on this host, fall back to insecure for E2E.
	if !mpInsecure {
		f, err := os.Open(mpRootCert)
		if err != nil {
			t.Logf("multipass root cert %q unreadable (%v); using insecure fallback for E2E", mpRootCert, err)
			mpInsecure = true
		} else {
			_ = f.Close()
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	// 1. Direct Multipass v1.17+ gRPC client smoke tests.
	mpClient, err := multipass.NewClient(multipass.ClientConfig{
		Target:             mpAddr,
		CertFile:           mpCert,
		KeyFile:            mpKey,
		RootCertFile:       mpRootCert,
		InsecureSkipVerify: mpInsecure,
	})
	if err != nil {
		t.Fatalf("multipass.NewClient failed: %v", err)
	}
	defer func() { _ = mpClient.Close() }()

	if err := mpClient.Ping(ctx); err != nil {
		t.Fatalf("multipass Ping failed: %v", err)
	}

	di, err := mpClient.DaemonInfo(ctx)
	if err != nil {
		t.Fatalf("multipass DaemonInfo failed: %v", err)
	}
	t.Logf("multipass daemon info: cpus=%d memory=%d available_space=%d", di.GetCpus(), di.GetMemory(), di.GetAvailableSpace())

	// 2. Spin up full multiverse master + worker + client roles against real Multipass.
	freeAddr := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("allocate port: %v", err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		return addr
	}

	masterAddr := freeAddr()
	apiAddr := freeAddr()
	authToken := "multipass-e2e-token"

	baseArgs := []string{
		"-master-addr", masterAddr,
		"-api-server-addr", apiAddr,
		"-multipass-addr", mpAddr,
		"-multipass-cert-file", mpCert,
		"-multipass-key-file", mpKey,
		"-multipass-root-cert-file", mpRootCert,
		"-node-name", "multipass-e2e-node",
		"-auth-token", authToken,
		"-state-sync-interval", "1s",
	}
	if mpInsecure {
		baseArgs = append(baseArgs, "-multipass-insecure")
	}

	masterCfg, err := config.ParseConfig(append([]string{"-master"}, baseArgs...))
	if err != nil {
		t.Fatalf("master ParseConfig: %v", err)
	}
	mRole := role.NewMaster(masterCfg)
	if err := mRole.Execute(ctx); err != nil {
		t.Fatalf("master.Execute: %v", err)
	}
	t.Cleanup(func() {
		if err := mRole.GracefulShutdown(); err != nil {
			t.Errorf("master.GracefulShutdown: %v", err)
		}
	})

	workerCfg, err := config.ParseConfig(append([]string{"-worker"}, baseArgs...))
	if err != nil {
		t.Fatalf("worker ParseConfig: %v", err)
	}
	wRole := role.NewWorker(workerCfg)
	if err := wRole.Execute(ctx); err != nil {
		t.Fatalf("worker.Execute: %v", err)
	}
	t.Cleanup(func() {
		if err := wRole.GracefulShutdown(); err != nil {
			t.Errorf("worker.GracefulShutdown: %v", err)
		}
	})

	apiClient, err := api.NewClient(apiAddr, grpcutil.SecurityConfig{AuthToken: authToken})
	if err != nil {
		t.Fatalf("api.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Close() })

	// Wait for worker sync.
	waitUntil(t, 30*time.Second, "worker synced real multipass state", func() bool {
		nodes, err := apiClient.Nodes(ctx)
		if err != nil || len(nodes.GetNodes()) == 0 {
			return false
		}
		res := nodes.GetNodes()[0].GetResource()
		return res != nil && res.GetCpu().GetTotal() > 0 && res.GetMemory().GetTotal() > 0
	})

	// Check -nodes, -instances, -info via role client.
	runCLI := func(flagName string) string {
		cCfg, err := config.ParseConfig(append([]string{"-client", flagName}, baseArgs...))
		if err != nil {
			t.Fatalf("client ParseConfig(%s): %v", flagName, err)
		}
		var out bytes.Buffer
		cRole := role.NewClientWithWriter(cCfg, nil, &out)
		if err := cRole.Execute(ctx); err != nil {
			t.Fatalf("client.Execute(%s): %v", flagName, err)
		}
		_ = cRole.GracefulShutdown()
		t.Logf("%s output:\n%s", flagName, out.String())
		return out.String()
	}

	nodesOut := runCLI("-nodes")
	if !strings.Contains(nodesOut, "multipass-e2e-node") {
		t.Fatalf("-nodes output missing worker node:\n%s", nodesOut)
	}
	_ = runCLI("-instances")
	_ = runCLI("-info")

	// Find target running instance for shell check (or launch one if MULTIPASS_E2E_LAUNCH=1).
	targetInstance := os.Getenv("MULTIPASS_TEST_INSTANCE")
	if targetInstance == "" {
		instReply, err := apiClient.Instances(ctx)
		if err != nil {
			t.Fatalf("Instances: %v", err)
		}
		for _, inst := range instReply.GetInstances() {
			if inst.GetInstance().GetState() == "Running" {
				targetInstance = inst.GetInstance().GetName()
				break
			}
		}
	}

	if targetInstance == "" || os.Getenv("MULTIPASS_E2E_LAUNCH") == "1" {
		launchedName := "multiverse-e2e-vm"
		reply, err := apiClient.Launch(ctx, &commonpb.LaunchRequest{
			InstanceName: launchedName,
			NumCores:     1,
			MemSize:      "512M",
			DiskSpace:    "5G",
		})
		if err != nil {
			t.Fatalf("Launch(%s) failed: %v", launchedName, err)
		}
		t.Logf("launched real VM %s on node %s", reply.GetInstanceName(), reply.GetNodeName())
		t.Cleanup(func() {
			_ = exec.Command("multipass", "delete", "--purge", launchedName).Run()
		})
		targetInstance = launchedName
		waitUntil(t, 30*time.Second, "launched VM appears in Instances", func() bool {
			insts, err := apiClient.Instances(ctx)
			if err != nil {
				return false
			}
			for _, i := range insts.GetInstances() {
				if i.GetInstance().GetName() == launchedName && i.GetInstance().GetState() == "Running" {
					return true
				}
			}
			return false
		})
	}

	if targetInstance != "" {
		// Verify static per-VM allocation accounting via Multipass Get RPC on real Multipass v1.17+.
		waitUntil(t, 15*time.Second, "worker reports non-zero allocated VM specs", func() bool {
			nodes, err := apiClient.Nodes(ctx)
			if err != nil || len(nodes.GetNodes()) == 0 {
				return false
			}
			res := nodes.GetNodes()[0].GetResource()
			return res != nil &&
				res.GetCpu().GetAllocated() > 0 &&
				res.GetMemory().GetAllocated() > 0 &&
				res.GetDisk().GetAllocated() > 0
		})

		var stdoutBuf, stderrBuf bytes.Buffer
		// Use NoPTY mode and a computed expression so PTY echo cannot produce a false positive.
		err := apiClient.ShellWithIO(ctx, api.ShellIO{
			InstanceName: targetInstance,
			NodeName:     "multipass-e2e-node",
			NoPTY:        true,
			Stdin:        strings.NewReader("echo \"multiverse-$((20+22))-ok\"\nexit 0\n"),
			Stdout:       &stdoutBuf,
			Stderr:       &stderrBuf,
		})
		if err != nil {
			t.Fatalf("ShellWithIO(%s) failed: %v (stdout=%q stderr=%q)", targetInstance, err, stdoutBuf.String(), stderrBuf.String())
		}
		if !strings.Contains(stdoutBuf.String(), "multiverse-42-ok") {
			t.Fatalf("shell output missing computed marker; stdout=%q stderr=%q", stdoutBuf.String(), stderrBuf.String())
		}
	}
}
