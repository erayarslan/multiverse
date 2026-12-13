package multipass

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/erayarslan/multiverse/internal/grpcutil"
	"github.com/erayarslan/multiverse/internal/units"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	multipasspb "github.com/erayarslan/multiverse/proto/multipass"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type ClientConfig struct {
	Target             string
	CertFile           string
	KeyFile            string
	RootCertFile       string
	InsecureSkipVerify bool
}

type Instance struct {
	Name  string
	State string
	Image string
	Ipv4  []string
}

type InstanceSpecs struct {
	MemoryBytes uint64
	DiskBytes   uint64
	CPUCores    int32
}

type client struct {
	conn      *grpc.ClientConn
	rpcClient multipasspb.RpcClient
}

type Client interface {
	List(ctx context.Context) ([]*Instance, error)
	Get(ctx context.Context, key string) (string, error)
	InstanceSpecs(ctx context.Context, instanceName string) (InstanceSpecs, error)
	SSHInfo(ctx context.Context, instanceName string) (*multipasspb.SSHInfo, error)
	Launch(ctx context.Context, request *commonpb.LaunchRequest) (*commonpb.LaunchReply, error)
	Info(ctx context.Context, request *commonpb.GetInfoRequest) (*commonpb.GetInfoReply, error)
	DaemonInfo(ctx context.Context) (*multipasspb.DaemonInfoReply, error)
	Ping(ctx context.Context) error
	Close() error
}

func FormatInstanceStatus(s multipasspb.InstanceStatus_Status) string {
	switch s {
	case multipasspb.InstanceStatus_RUNNING:
		return "Running"
	case multipasspb.InstanceStatus_STOPPED:
		return "Stopped"
	case multipasspb.InstanceStatus_DELETED:
		return "Deleted"
	case multipasspb.InstanceStatus_STARTING:
		return "Starting"
	case multipasspb.InstanceStatus_RESTARTING:
		return "Restarting"
	case multipasspb.InstanceStatus_DELAYED_SHUTDOWN:
		return "Delayed Shutdown"
	case multipasspb.InstanceStatus_SUSPENDING:
		return "Suspending"
	case multipasspb.InstanceStatus_SUSPENDED:
		return "Suspended"
	case multipasspb.InstanceStatus_UNAVAILABLE:
		return "Unavailable"
	case multipasspb.InstanceStatus_UNKNOWN:
		return "Unknown"
	default:
		return "Unknown"
	}
}

func (c *client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

func (c *client) Ping(ctx context.Context) error {
	_, err := c.rpcClient.Ping(ctx, &multipasspb.PingRequest{})
	return err
}

func (c *client) DaemonInfo(ctx context.Context) (*multipasspb.DaemonInfoReply, error) {
	stream, err := c.rpcClient.DaemonInfo(ctx)
	if err != nil {
		return nil, err
	}

	var result *multipasspb.DaemonInfoReply
	last, err := grpcutil.ExecuteBidiStream(stream, &multipasspb.DaemonInfoRequest{}, func(res *multipasspb.DaemonInfoReply) {
		logMultipassLine(res.GetLogLine())
		if res.GetAvailableSpace() > 0 || res.GetCpus() > 0 || res.GetMemory() > 0 {
			result = res
		}
	})
	if err != nil {
		return nil, err
	}
	if result != nil {
		return result, nil
	}
	if last == nil {
		return &multipasspb.DaemonInfoReply{}, nil
	}
	return last, nil
}

func (c *client) Get(ctx context.Context, key string) (string, error) {
	stream, err := c.rpcClient.Get(ctx)
	if err != nil {
		return "", err
	}

	var value string
	var gotValue bool
	last, err := grpcutil.ExecuteBidiStream(stream, &multipasspb.GetRequest{
		Key: key,
	}, func(res *multipasspb.GetReply) {
		logMultipassLine(res.GetLogLine())
		if v := res.GetValue(); v != "" {
			value = v
			gotValue = true
		}
	})
	if err != nil {
		return "", err
	}
	if !gotValue && last != nil {
		value = last.GetValue()
	}
	return strings.TrimSpace(value), nil
}

// InstanceSpecs queries Multipass daemon settings (local.<name>.cpus/memory/disk)
// to retrieve static VM limits without triggering SSH probes, for both running and stopped VMs.
func (c *client) InstanceSpecs(ctx context.Context, instanceName string) (InstanceSpecs, error) {
	cpuRaw, err := c.Get(ctx, fmt.Sprintf("local.%s.cpus", instanceName))
	if err != nil {
		return InstanceSpecs{}, fmt.Errorf("get cpus for %s: %w", instanceName, err)
	}
	memRaw, err := c.Get(ctx, fmt.Sprintf("local.%s.memory", instanceName))
	if err != nil {
		return InstanceSpecs{}, fmt.Errorf("get memory for %s: %w", instanceName, err)
	}
	diskRaw, err := c.Get(ctx, fmt.Sprintf("local.%s.disk", instanceName))
	if err != nil {
		return InstanceSpecs{}, fmt.Errorf("get disk for %s: %w", instanceName, err)
	}

	cores, err := strconv.ParseInt(cpuRaw, 10, 32)
	if err != nil || cores <= 0 {
		return InstanceSpecs{}, fmt.Errorf("invalid cpu count %q for %s", cpuRaw, instanceName)
	}
	memBytes, err := units.ParseByteSize(memRaw)
	if err != nil || memBytes == 0 {
		return InstanceSpecs{}, fmt.Errorf("invalid memory size %q for %s", memRaw, instanceName)
	}
	diskBytes, err := units.ParseByteSize(diskRaw)
	if err != nil || diskBytes == 0 {
		return InstanceSpecs{}, fmt.Errorf("invalid disk size %q for %s", diskRaw, instanceName)
	}

	return InstanceSpecs{
		CPUCores:    int32(cores),
		MemoryBytes: memBytes,
		DiskBytes:   diskBytes,
	}, nil
}

func (c *client) Info(ctx context.Context, _ *commonpb.GetInfoRequest) (*commonpb.GetInfoReply, error) {
	stream, err := c.rpcClient.Info(ctx)
	if err != nil {
		return nil, err
	}

	var result *multipasspb.InfoReply
	last, err := grpcutil.ExecuteBidiStream(stream, &multipasspb.InfoRequest{}, func(res *multipasspb.InfoReply) {
		logMultipassLine(res.GetLogLine())
		if len(res.GetDetails()) > 0 {
			result = res
		}
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = last
	}

	getInfoReply := &commonpb.GetInfoReply{
		Instances: make([]*commonpb.GetInfoInstance, 0, len(result.GetDetails())),
	}
	for _, detail := range result.GetDetails() {
		instanceInfo := detail.GetInstanceInfo()
		if instanceInfo == nil {
			continue
		}
		getInfoReply.Instances = append(getInfoReply.Instances, &commonpb.GetInfoInstance{
			Id:                instanceInfo.GetId(),
			Name:              detail.GetName(),
			MemoryUsage:       instanceInfo.GetMemoryUsage(),
			MemoryTotal:       detail.GetMemoryTotal(),
			DiskUsage:         instanceInfo.GetDiskUsage(),
			DiskTotal:         detail.GetDiskTotal(),
			Load:              instanceInfo.GetLoad(),
			CpuTimes:          instanceInfo.GetCpuTimes(),
			CpuCount:          detail.GetCpuCount(),
			ImageRelease:      instanceInfo.GetImageRelease(),
			CurrentRelease:    instanceInfo.GetCurrentRelease(),
			Uptime:            instanceInfo.GetUptime(),
			CreationTimestamp: instanceInfo.GetCreationTimestamp(),
			State:             FormatInstanceStatus(detail.GetInstanceStatus().GetStatus()),
			Os:                instanceInfo.GetOs(),
		})
	}

	return getInfoReply, nil
}

func (c *client) Launch(ctx context.Context, request *commonpb.LaunchRequest) (*commonpb.LaunchReply, error) {
	stream, err := c.rpcClient.Launch(ctx)
	if err != nil {
		return nil, err
	}

	launchedName := request.GetInstanceName()
	var passwordRequested bool

	_, err = grpcutil.ExecuteBidiStream(stream, &multipasspb.LaunchRequest{
		InstanceName: request.GetInstanceName(),
		Image:        request.GetImage(),
		NumCores:     request.GetNumCores(),
		MemSize:      request.GetMemSize(),
		DiskSpace:    request.GetDiskSpace(),
	}, func(res *multipasspb.LaunchReply) {
		logMultipassLine(res.GetLogLine())
		if name := res.GetVmInstanceName(); name != "" {
			launchedName = name
		}
		if res.GetPasswordRequested() {
			passwordRequested = true
		}
	})
	if err != nil {
		return nil, err
	}
	if passwordRequested {
		return nil, fmt.Errorf("multipass launch requested interactive password")
	}

	return &commonpb.LaunchReply{
		InstanceName: launchedName,
	}, nil
}

func (c *client) List(ctx context.Context) ([]*Instance, error) {
	stream, err := c.rpcClient.List(ctx)
	if err != nil {
		return nil, err
	}

	var result *multipasspb.ListReply
	last, err := grpcutil.ExecuteBidiStream(stream, &multipasspb.ListRequest{
		VerbosityLevel: 1,
		RequestIpv4:    true,
	}, func(res *multipasspb.ListReply) {
		logMultipassLine(res.GetLogLine())
		if res.GetListContents() != nil {
			result = res
		}
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = last
	}

	multipassInstances := result.GetInstanceList().GetInstances()
	instances := make([]*Instance, 0, len(multipassInstances))
	for _, multipassInstance := range multipassInstances {
		image := multipassInstance.GetCurrentRelease()
		if image == "" {
			image = multipassInstance.GetOs()
		}
		instances = append(instances, &Instance{
			Name:  multipassInstance.GetName(),
			State: FormatInstanceStatus(multipassInstance.GetInstanceStatus().GetStatus()),
			Ipv4:  append([]string(nil), multipassInstance.GetIpv4()...),
			Image: image,
		})
	}

	return instances, nil
}

func (c *client) SSHInfo(ctx context.Context, instanceName string) (*multipasspb.SSHInfo, error) {
	stream, err := c.rpcClient.SshInfo(ctx)
	if err != nil {
		return nil, err
	}

	var result *multipasspb.SSHInfoReply
	last, err := grpcutil.ExecuteBidiStream(stream, &multipasspb.SSHInfoRequest{
		InstanceName: []string{instanceName},
	}, func(res *multipasspb.SSHInfoReply) {
		logMultipassLine(res.GetLogLine())
		if len(res.GetSshInfo()) > 0 {
			result = res
		}
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = last
	}

	info, ok := result.GetSshInfo()[instanceName]
	if !ok || info == nil {
		return nil, fmt.Errorf("instance not found: %s", instanceName)
	}

	return info, nil
}

func logMultipassLine(line string) {
	trimmed := strings.TrimSpace(line)
	if trimmed != "" {
		log.Printf("multipass: %s", trimmed)
	}
}

func NewClient(cfg ClientConfig) (Client, error) {
	multipassCertificate, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load multipass client certificate: %w", err)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{multipassCertificate},
		MinVersion:   tls.VersionTLS12,
		ServerName:   "localhost",
	}

	if cfg.InsecureSkipVerify {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // explicitly opted in via config
	} else {
		if cfg.RootCertFile == "" {
			return nil, fmt.Errorf("multipass root CA certificate path is required unless multipass-insecure is set")
		}
		rootPEM, err := os.ReadFile(cfg.RootCertFile)
		if err != nil {
			return nil, fmt.Errorf(
				"failed to read multipass root cert %q (pass -multipass-insecure to skip verification): %w",
				cfg.RootCertFile,
				err,
			)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(rootPEM) {
			return nil, fmt.Errorf("no valid PEM certificates found in multipass root cert %q", cfg.RootCertFile)
		}
		tlsCfg.RootCAs = pool
	}

	multipassTransportCredentials := credentials.NewTLS(tlsCfg)
	conn, err := grpc.NewClient(cfg.Target, grpc.WithTransportCredentials(multipassTransportCredentials))
	if err != nil {
		return nil, err
	}

	return &client{
		conn:      conn,
		rpcClient: multipasspb.NewRpcClient(conn),
	}, nil
}
