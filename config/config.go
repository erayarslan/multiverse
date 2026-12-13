package config

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/erayarslan/multiverse/common"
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
	LaunchInstanceName        string
	LaunchImage               string
	LaunchNodeName            string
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
	StateSyncInterval         time.Duration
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

func (c *Config) SecurityConfig() common.SecurityConfig {
	return common.SecurityConfig{
		TLSCertFile:   c.TLSCertFile,
		TLSKeyFile:    c.TLSKeyFile,
		TLSCAFile:     c.TLSCAFile,
		TLSServerName: c.TLSServerName,
		AuthToken:     c.AuthToken,
		Insecure:      c.Insecure,
	}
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

	fs.StringVar(&cfg.TLSCertFile, "tls-cert", "", "tls certificate file for multiverse gRPC")
	fs.StringVar(&cfg.TLSKeyFile, "tls-key", "", "tls private key file for multiverse gRPC")
	fs.StringVar(&cfg.TLSCAFile, "tls-ca", "", "tls CA certificate file for multiverse gRPC verification/mTLS")
	fs.StringVar(&cfg.TLSServerName, "tls-server-name", "", "tls server name override for multiverse gRPC clients")
	fs.StringVar(&cfg.AuthToken, "auth-token", os.Getenv("MULTIVERSE_AUTH_TOKEN"), "shared bearer token for multiverse gRPC auth")
	fs.BoolVar(&cfg.Insecure, "insecure", false, "allow binding non-loopback addresses without TLS and authentication")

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
	fs.StringVar(&cfg.LaunchNumCores, "launch-num-cores", "1", "launch instance num cores")
	fs.StringVar(&cfg.LaunchMemSize, "launch-mem-size", "1G", "launch instance mem size")
	fs.StringVar(&cfg.LaunchDiskSpace, "launch-disk-space", "5G", "launch instance disk space")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	if cfg.StateSyncInterval <= 0 {
		return nil, fmt.Errorf("state-sync-interval must be positive, got %s", cfg.StateSyncInterval)
	}

	return cfg, nil
}

func NewConfig() (*Config, error) {
	return ParseConfig(os.Args[1:])
}
