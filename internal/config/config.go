package config

import (
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/erayarslan/multiverse/internal/grpcutil"
	"github.com/erayarslan/multiverse/internal/scheduler"
	"github.com/erayarslan/multiverse/internal/units"
)

const (
	// Multipass v1.17+ default gRPC TCP listen address on Windows.
	defaultWindowsMultipassAddr = "localhost:25051"                                    //nolint:gosec // socket address, not a credential
	defaultUnixMultipassAddr    = "unix:///var/run/multipass_socket"                   //nolint:gosec // socket address, not a credential
	defaultSnapMultipassAddr    = "unix:///var/snap/multipass/common/multipass_socket" //nolint:gosec // socket address, not a credential
)

type MultipassPaths struct {
	Addr         string
	CertFile     string
	KeyFile      string
	RootCertFile string
}

type Config struct {
	NodeLabels                map[string]string
	LaunchNodeSelector        map[string]string
	LaunchInstanceName        string
	LaunchImage               string
	LaunchNodeName            string
	LaunchRequestCores        string
	LaunchRequestMemSize      string
	LaunchRequestDiskSpace    string
	LaunchPolicy              string
	MultipassKeyFilePath      string
	MultipassAddr             string
	MultipassProxyBind        string
	MultipassCertFilePath     string
	MultipassRootCertFilePath string
	MasterAddr                string
	ShellInstanceName         string
	ShellNodeName             string
	APIServerAddr             string
	NodeName                  string
	LaunchDiskSpace           string
	LaunchMemSize             string
	LaunchNumCores            string
	TLSCertFile               string
	TLSKeyFile                string
	TLSCAFile                 string
	TLSServerName             string
	AuthToken                 string `json:"-"` //nolint:gosec // runtime config field, excluded from JSON serialization
	SchedulingPolicy          scheduler.Policy
	CPUOvercommit             float64
	MemOvercommit             float64
	DiskOvercommit            float64
	StateSyncInterval         time.Duration
	ReserveMemBytes           uint64
	ReserveDiskBytes          uint64
	ReserveCPU                int32
	Unschedulable             bool
	UseTLS                    bool
	TLSClientAuth             bool
	MultipassInsecure         bool
	Insecure                  bool
	IsMaster                  bool
	IsWorker                  bool
	Shell                     bool
	Instances                 bool
	Nodes                     bool
	Launch                    bool
	Info                      bool
	IsClient                  bool
}

func (c *Config) SecurityConfig() grpcutil.SecurityConfig {
	return grpcutil.SecurityConfig{
		TLSCertFile:   c.TLSCertFile,
		TLSKeyFile:    c.TLSKeyFile,
		TLSCAFile:     c.TLSCAFile,
		TLSServerName: c.TLSServerName,
		AuthToken:     c.AuthToken,
		UseTLS:        c.UseTLS,
		TLSClientAuth: c.TLSClientAuth,
		Insecure:      c.Insecure,
	}
}

func (c *Config) SchedulerConfig() scheduler.Config {
	return scheduler.Config{
		DefaultPolicy:  c.SchedulingPolicy,
		CPUOvercommit:  c.CPUOvercommit,
		MemOvercommit:  c.MemOvercommit,
		DiskOvercommit: c.DiskOvercommit,
	}
}

// ParseLabels parses comma-separated key=value pairs (e.g. "env=prod,disk=nvme").
func ParseLabels(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	labels := make(map[string]string, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("invalid label %q (expected key=value)", part)
		}
		labels[k] = v
	}
	return labels, nil
}

// DefaultMultipassPaths resolves platform-appropriate Multipass v1.17+ socket and certificate paths.
func DefaultMultipassPaths(goos, homeDir, configDir, localAppData, programData string) MultipassPaths {
	const (
		certDirName  = "multipass-client-certificate"
		certFileName = "multipass_cert.pem"
		keyFileName  = "multipass_cert_key.pem"
		rootCertName = "multipass_root_cert.pem"
	)

	switch goos {
	case "windows":
		baseCertDir := localAppData
		if baseCertDir == "" && configDir != "" {
			baseCertDir = filepath.Join(filepath.Dir(configDir), "Local")
		}
		if programData == "" {
			programData = `C:\ProgramData`
		}
		return MultipassPaths{
			Addr:         defaultWindowsMultipassAddr,
			CertFile:     filepath.Join(baseCertDir, certDirName, certFileName),
			KeyFile:      filepath.Join(baseCertDir, certDirName, keyFileName),
			RootCertFile: filepath.Join(programData, "Multipass", "data", rootCertName),
		}
	case "linux":
		var certBase string
		if homeDir != "" {
			certBase = filepath.Join(homeDir, "snap", "multipass", "current", "data", certDirName)
		} else if configDir != "" {
			certBase = filepath.Join(filepath.Dir(configDir), "snap", "multipass", "current", "data", certDirName)
		}
		return MultipassPaths{
			Addr:         defaultSnapMultipassAddr,
			CertFile:     filepath.Join(certBase, certFileName),
			KeyFile:      filepath.Join(certBase, keyFileName),
			RootCertFile: filepath.Join("/var/snap/multipass/common/data/multipassd", rootCertName),
		}
	default:
		// macOS / other Unix
		certBase := filepath.Join(configDir, certDirName)
		return MultipassPaths{
			Addr:         defaultUnixMultipassAddr,
			CertFile:     filepath.Join(certBase, certFileName),
			KeyFile:      filepath.Join(certBase, keyFileName),
			RootCertFile: filepath.Join("/usr/local/etc/multipassd", rootCertName),
		}
	}
}

func ParseConfig(args []string) (*Config, error) {
	cfg := &Config{}

	homeDir, _ := os.UserHomeDir()
	configDir, _ := os.UserConfigDir()
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}

	mpPaths := DefaultMultipassPaths(
		runtime.GOOS,
		homeDir,
		configDir,
		os.Getenv("LOCALAPPDATA"),
		os.Getenv("ProgramData"),
	)

	var (
		rawLabels           string
		rawLaunchSelector   string
		rawReserveCPU       int
		rawReserveMem       string
		rawReserveDisk      string
		rawSchedulingPolicy string
	)

	fs := flag.NewFlagSet("multiverse", flag.ContinueOnError)
	fs.BoolVar(&cfg.IsMaster, "master", false, "run as master")
	fs.BoolVar(&cfg.IsWorker, "worker", false, "run as worker")
	fs.BoolVar(&cfg.IsClient, "client", false, "run as client")
	fs.StringVar(&cfg.NodeName, "node-name", hostname, "worker node name")
	fs.StringVar(&cfg.MasterAddr, "master-addr", "localhost:1337", "master addr to listen on or connect to")
	fs.StringVar(&cfg.APIServerAddr, "api-server-addr", "localhost:1338", "api server addr to listen on or connect to")
	fs.StringVar(&cfg.MultipassAddr, "multipass-addr", mpPaths.Addr, "multipass addr to connect")
	fs.StringVar(&cfg.MultipassProxyBind, "multipass-proxy-bind", "localhost", "multipass proxy bind host to listen on")
	fs.StringVar(&cfg.MultipassCertFilePath, "multipass-cert-file", mpPaths.CertFile, "multipass client cert file for tls")
	fs.StringVar(&cfg.MultipassKeyFilePath, "multipass-key-file", mpPaths.KeyFile, "multipass client key file for tls")
	fs.StringVar(
		&cfg.MultipassRootCertFilePath,
		"multipass-root-cert-file",
		mpPaths.RootCertFile,
		"multipass daemon root ca cert file for tls verification",
	)
	fs.BoolVar(&cfg.MultipassInsecure, "multipass-insecure", false, "skip tls server certificate verification for multipass daemon")
	fs.DurationVar(&cfg.StateSyncInterval, "state-sync-interval", 10*time.Second, "worker state sync interval")

	// Master scheduler & overcommit flags
	fs.StringVar(&rawSchedulingPolicy, "scheduling-policy", string(scheduler.PolicySpread), "default VM scheduling policy (spread or binpack)")
	fs.Float64Var(&cfg.CPUOvercommit, "cpu-overcommit", 1.0, "CPU overcommit ratio (>= 1.0)")
	fs.Float64Var(&cfg.MemOvercommit, "mem-overcommit", 1.0, "memory overcommit ratio (>= 1.0)")
	fs.Float64Var(&cfg.DiskOvercommit, "disk-overcommit", 1.0, "disk overcommit ratio (>= 1.0)")

	// Worker node allocatable reserve, labels, and cordon flags
	fs.StringVar(&rawLabels, "labels", "", "comma-separated worker node labels (e.g. env=prod,disk=nvme)")
	fs.BoolVar(&cfg.Unschedulable, "unschedulable", false, "mark worker as unschedulable (cordon)")
	fs.IntVar(&rawReserveCPU, "reserve-cpu", 0, "host CPU cores reserved for system (excluded from allocatable)")
	fs.StringVar(&rawReserveMem, "reserve-mem", "", "host memory reserved for system (e.g. 2G)")
	fs.StringVar(&rawReserveDisk, "reserve-disk", "", "host disk space reserved for system (e.g. 10G)")

	// Security flags
	fs.BoolVar(&cfg.UseTLS, "tls", false, "enable TLS using system root CAs for multiverse gRPC clients")
	fs.StringVar(&cfg.TLSCertFile, "tls-cert", "", "tls certificate file for multiverse gRPC")
	fs.StringVar(&cfg.TLSKeyFile, "tls-key", "", "tls private key file for multiverse gRPC")
	fs.StringVar(&cfg.TLSCAFile, "tls-ca", "", "tls CA certificate file for verifying peers/servers")
	fs.BoolVar(&cfg.TLSClientAuth, "tls-client-auth", false, "require client certificates (mTLS) verified against -tls-ca")
	fs.StringVar(&cfg.TLSServerName, "tls-server-name", "", "tls server name override for multiverse gRPC clients")
	fs.StringVar(&cfg.AuthToken, "auth-token", os.Getenv("MULTIVERSE_AUTH_TOKEN"), "shared bearer token for multiverse gRPC auth")
	fs.BoolVar(&cfg.Insecure, "insecure", false, "allow binding non-loopback addresses without TLS and authentication")

	// Client actions & flags
	fs.BoolVar(&cfg.Instances, "instances", false, "list instances")
	fs.BoolVar(&cfg.Nodes, "nodes", false, "list nodes")
	fs.BoolVar(&cfg.Shell, "shell", false, "run interactive shell")
	fs.BoolVar(&cfg.Launch, "launch", false, "launch instance")
	fs.BoolVar(&cfg.Info, "info", false, "get instance info")
	fs.StringVar(&cfg.ShellInstanceName, "shell-instance-name", "primary", "shell instance name")
	fs.StringVar(&cfg.ShellNodeName, "shell-node-name", "", "optional target worker node name for shell")
	fs.StringVar(&cfg.LaunchInstanceName, "launch-instance-name", "primary", "launch instance name")
	fs.StringVar(&cfg.LaunchImage, "launch-image", "", "optional multipass image/release to launch")
	fs.StringVar(&cfg.LaunchNodeName, "launch-node-name", "", "optional target worker node name for launch")
	fs.StringVar(&cfg.LaunchNumCores, "launch-num-cores", "1", "launch instance CPU limit (vCPUs)")
	fs.StringVar(&cfg.LaunchMemSize, "launch-mem-size", "1G", "launch instance memory limit")
	fs.StringVar(&cfg.LaunchDiskSpace, "launch-disk-space", "5G", "launch instance disk limit")
	fs.StringVar(&cfg.LaunchRequestCores, "launch-request-cores", "", "optional scheduling CPU request (defaults to limit)")
	fs.StringVar(&cfg.LaunchRequestMemSize, "launch-request-mem", "", "optional scheduling memory request (defaults to limit)")
	fs.StringVar(&cfg.LaunchRequestDiskSpace, "launch-request-disk", "", "optional scheduling disk request (defaults to limit)")
	fs.StringVar(&rawLaunchSelector, "launch-node-selector", "", "comma-separated node label selector for launch (e.g. disk=nvme)")
	fs.StringVar(&cfg.LaunchPolicy, "launch-policy", "", "optional per-launch scheduling policy override (spread or binpack)")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	if cfg.StateSyncInterval <= 0 {
		return nil, fmt.Errorf("state-sync-interval must be positive, got %s", cfg.StateSyncInterval)
	}

	cfg.SchedulingPolicy, err = scheduler.ParsePolicy(rawSchedulingPolicy)
	if err != nil {
		return nil, err
	}
	if cfg.LaunchPolicy != "" {
		if _, err := scheduler.ParsePolicy(cfg.LaunchPolicy); err != nil {
			return nil, err
		}
	}
	if cfg.CPUOvercommit < 1.0 || math.IsNaN(cfg.CPUOvercommit) || math.IsInf(cfg.CPUOvercommit, 0) {
		return nil, fmt.Errorf("cpu-overcommit must be >= 1.0, got %v", cfg.CPUOvercommit)
	}
	if cfg.MemOvercommit < 1.0 || math.IsNaN(cfg.MemOvercommit) || math.IsInf(cfg.MemOvercommit, 0) {
		return nil, fmt.Errorf("mem-overcommit must be >= 1.0, got %v", cfg.MemOvercommit)
	}
	if cfg.DiskOvercommit < 1.0 || math.IsNaN(cfg.DiskOvercommit) || math.IsInf(cfg.DiskOvercommit, 0) {
		return nil, fmt.Errorf("disk-overcommit must be >= 1.0, got %v", cfg.DiskOvercommit)
	}

	if rawReserveCPU < 0 || rawReserveCPU > math.MaxInt32 {
		return nil, fmt.Errorf("reserve-cpu must be between 0 and %d, got %d", math.MaxInt32, rawReserveCPU)
	}
	cfg.ReserveCPU = int32(rawReserveCPU)

	if rawReserveMem != "" {
		cfg.ReserveMemBytes, err = units.ParseByteSize(rawReserveMem)
		if err != nil {
			return nil, fmt.Errorf("invalid reserve-mem: %w", err)
		}
	}
	if rawReserveDisk != "" {
		cfg.ReserveDiskBytes, err = units.ParseByteSize(rawReserveDisk)
		if err != nil {
			return nil, fmt.Errorf("invalid reserve-disk: %w", err)
		}
	}

	cfg.NodeLabels, err = ParseLabels(rawLabels)
	if err != nil {
		return nil, fmt.Errorf("invalid labels: %w", err)
	}
	cfg.LaunchNodeSelector, err = ParseLabels(rawLaunchSelector)
	if err != nil {
		return nil, fmt.Errorf("invalid launch-node-selector: %w", err)
	}

	return cfg, nil
}
