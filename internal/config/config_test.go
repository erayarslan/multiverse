package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultMultipassPaths(t *testing.T) {
	linux := DefaultMultipassPaths("linux", "/home/alice", "/custom/xdg", "", "")
	if linux.Addr != "unix:///var/snap/multipass/common/multipass_socket" {
		t.Fatalf("unexpected linux addr: %s", linux.Addr)
	}
	wantLinuxCert := filepath.Join("/home/alice", "snap", "multipass", "current", "data", "multipass-client-certificate", "multipass_cert.pem")
	if linux.CertFile != wantLinuxCert {
		t.Fatalf("linux cert = %q, want %q (must not depend on XDG_CONFIG_HOME)", linux.CertFile, wantLinuxCert)
	}
	if linux.RootCertFile != "/var/snap/multipass/common/data/multipassd/multipass_root_cert.pem" {
		t.Fatalf("unexpected linux root cert: %s", linux.RootCertFile)
	}

	darwin := DefaultMultipassPaths("darwin", "/Users/alice", "/Users/alice/Library/Application Support", "", "")
	if darwin.Addr != "unix:///var/run/multipass_socket" {
		t.Fatalf("unexpected darwin addr: %s", darwin.Addr)
	}
	if !strings.HasSuffix(darwin.KeyFile, filepath.Join("Application Support", "multipass-client-certificate", "multipass_cert_key.pem")) {
		t.Fatalf("unexpected darwin key: %s", darwin.KeyFile)
	}
	if darwin.RootCertFile != "/usr/local/etc/multipassd/multipass_root_cert.pem" {
		t.Fatalf("unexpected darwin root cert: %s", darwin.RootCertFile)
	}

	win := DefaultMultipassPaths("windows", `C:\Users\alice`, `C:\Users\alice\AppData\Roaming`, `C:\Users\alice\AppData\Local`, `C:\ProgramData`)
	if win.Addr != "localhost:25051" {
		t.Fatalf("windows addr = %q, want localhost:25051 (Multipass v1.17+ default)", win.Addr)
	}
	if !strings.Contains(win.CertFile, "multipass-client-certificate") {
		t.Fatalf("unexpected windows cert path: %s", win.CertFile)
	}
	if !strings.Contains(win.RootCertFile, "multipass_root_cert.pem") {
		t.Fatalf("unexpected windows root cert path: %s", win.RootCertFile)
	}
}

func TestParseConfig(t *testing.T) {
	t.Setenv("MULTIVERSE_AUTH_TOKEN", "env-token")

	cfg, err := ParseConfig([]string{
		"-worker",
		"-node-name", "homelab-01",
		"-launch-disk-space", "10G",
		"-launch-image", "24.04",
		"-shell-node-name", "homelab-01",
		"-state-sync-interval", "2s",
	})
	if err != nil {
		t.Fatalf("ParseConfig failed: %v", err)
	}

	if !cfg.IsWorker || cfg.NodeName != "homelab-01" {
		t.Fatalf("unexpected worker config: %+v", cfg)
	}
	if cfg.AuthToken != "env-token" {
		t.Fatalf("expected auth token from env, got %q", cfg.AuthToken)
	}
	if cfg.LaunchDiskSpace != "10G" || cfg.LaunchImage != "24.04" || cfg.ShellNodeName != "homelab-01" {
		t.Fatalf("unexpected launch/shell flags: %+v", cfg)
	}
	if cfg.StateSyncInterval != 2*time.Second {
		t.Fatalf("unexpected sync interval: %s", cfg.StateSyncInterval)
	}

	// Default disk space matches Multipass v1.17+ 5G default.
	defaults, err := ParseConfig(nil)
	if err != nil {
		t.Fatalf("ParseConfig(nil) failed: %v", err)
	}
	if defaults.LaunchDiskSpace != "5G" {
		t.Fatalf("default LaunchDiskSpace = %q, want 5G", defaults.LaunchDiskSpace)
	}

	// Non-positive sync interval rejected.
	if _, err := ParseConfig([]string{"-state-sync-interval", "0s"}); err == nil {
		t.Fatalf("expected error for zero state-sync-interval")
	}

	// Scheduling, reserves, labels, and cordon flags parse cleanly.
	schedCfg, err := ParseConfig([]string{
		"-master",
		"-scheduling-policy", "binpack",
		"-cpu-overcommit", "2.0",
		"-mem-overcommit", "1.5",
		"-disk-overcommit", "1.2",
		"-labels", "env=prod, disk=nvme",
		"-unschedulable",
		"-reserve-cpu", "2",
		"-reserve-mem", "2G",
		"-reserve-disk", "10G",
		"-launch-request-cores", "1",
		"-launch-request-mem", "512M",
		"-launch-node-selector", "disk=nvme",
		"-launch-policy", "spread",
	})
	if err != nil {
		t.Fatalf("ParseConfig(scheduling flags): %v", err)
	}
	if schedCfg.SchedulingPolicy != "binpack" || schedCfg.CPUOvercommit != 2.0 || !schedCfg.Unschedulable || schedCfg.ReserveCPU != 2 {
		t.Fatalf("unexpected scheduling config: %+v", schedCfg)
	}
	if schedCfg.NodeLabels["env"] != "prod" || schedCfg.NodeLabels["disk"] != "nvme" {
		t.Fatalf("unexpected node labels: %+v", schedCfg.NodeLabels)
	}
	if schedCfg.LaunchNodeSelector["disk"] != "nvme" || schedCfg.LaunchPolicy != "spread" {
		t.Fatalf("unexpected launch selector/policy: %+v", schedCfg)
	}

	// Invalid scheduling flags rejected.
	for _, badArgs := range [][]string{
		{"-scheduling-policy", "random"},
		{"-cpu-overcommit", "0.5"},
		{"-labels", "missing-equals"},
		{"-reserve-cpu", "-1"},
		{"-reserve-mem", "bogus"},
	} {
		if _, err := ParseConfig(badArgs); err == nil {
			t.Fatalf("ParseConfig(%v) expected error, got nil", badArgs)
		}
	}
}
