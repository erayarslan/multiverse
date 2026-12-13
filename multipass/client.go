package multipass

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/erayarslan/multiverse/common"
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

type client struct {
	conn      *grpc.ClientConn
	rpcClient RpcClient
}

type Client interface {
	List(ctx context.Context) ([]*Instance, error)
	SSHInfo(ctx context.Context, instanceName string) (*SSHInfo, error)
	Launch(ctx context.Context, request *common.LaunchRequest) (*common.LaunchReply, error)
	Info(ctx context.Context, request *common.GetInfoRequest) (*common.GetInfoReply, error)
	DaemonInfo(ctx context.Context) (*DaemonInfoReply, error)
	Ping(ctx context.Context) error
	Close() error
}

func (s InstanceStatus_Status) ToString() string {
	switch s {
	case InstanceStatus_RUNNING:
		return "Running"
	case InstanceStatus_STOPPED:
		return "Stopped"
	case InstanceStatus_DELETED:
		return "Deleted"
	case InstanceStatus_STARTING:
		return "Starting"
	case InstanceStatus_RESTARTING:
		return "Restarting"
	case InstanceStatus_DELAYED_SHUTDOWN:
		return "Delayed Shutdown"
	case InstanceStatus_SUSPENDING:
		return "Suspending"
	case InstanceStatus_SUSPENDED:
		return "Suspended"
	case InstanceStatus_UNAVAILABLE:
		return "Unavailable"
	case InstanceStatus_UNKNOWN:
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
	_, err := c.rpcClient.Ping(ctx, &PingRequest{})
	return err
}

func (c *client) DaemonInfo(ctx context.Context) (*DaemonInfoReply, error) {
	stream, err := c.rpcClient.DaemonInfo(ctx)
	if err != nil {
		return nil, err
	}

	var result *DaemonInfoReply
	last, err := common.ExecuteBidiStream(stream, &DaemonInfoRequest{}, func(res *DaemonInfoReply) {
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
		return &DaemonInfoReply{}, nil
	}
	return last, nil
}

func (c *client) Info(ctx context.Context, _ *common.GetInfoRequest) (*common.GetInfoReply, error) {
	stream, err := c.rpcClient.Info(ctx)
	if err != nil {
		return nil, err
	}

	var result *InfoReply
	last, err := common.ExecuteBidiStream(stream, &InfoRequest{}, func(res *InfoReply) {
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

	getInfoReply := &common.GetInfoReply{
		Instances: make([]*common.GetInfoInstance, 0, len(result.GetDetails())),
	}
	for _, detail := range result.GetDetails() {
		instanceInfo := detail.GetInstanceInfo()
		if instanceInfo == nil {
			continue
		}
		getInfoReply.Instances = append(getInfoReply.Instances, &common.GetInfoInstance{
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
			State:             detail.GetInstanceStatus().GetStatus().ToString(),
			Os:                instanceInfo.GetOs(),
		})
	}

	return getInfoReply, nil
}

func (c *client) Launch(ctx context.Context, request *common.LaunchRequest) (*common.LaunchReply, error) {
	stream, err := c.rpcClient.Launch(ctx)
	if err != nil {
		return nil, err
	}

	launchedName := request.GetInstanceName()
	var passwordRequested bool

	_, err = common.ExecuteBidiStream(stream, &LaunchRequest{
		InstanceName: request.GetInstanceName(),
		Image:        request.GetImage(),
		NumCores:     request.GetNumCores(),
		MemSize:      request.GetMemSize(),
		DiskSpace:    request.GetDiskSpace(),
	}, func(res *LaunchReply) {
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

	return &common.LaunchReply{
		InstanceName: launchedName,
	}, nil
}

func (c *client) List(ctx context.Context) ([]*Instance, error) {
	stream, err := c.rpcClient.List(ctx)
	if err != nil {
		return nil, err
	}

	var result *ListReply
	last, err := common.ExecuteBidiStream(stream, &ListRequest{
		VerbosityLevel: 1,
		RequestIpv4:    true,
	}, func(res *ListReply) {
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
			State: multipassInstance.GetInstanceStatus().GetStatus().ToString(),
			Ipv4:  append([]string(nil), multipassInstance.GetIpv4()...),
			Image: image,
		})
	}

	return instances, nil
}

func (c *client) SSHInfo(ctx context.Context, instanceName string) (*SSHInfo, error) {
	stream, err := c.rpcClient.SshInfo(ctx)
	if err != nil {
		return nil, err
	}

	var result *SSHInfoReply
	last, err := common.ExecuteBidiStream(stream, &SSHInfoRequest{
		InstanceName: []string{instanceName},
	}, func(res *SSHInfoReply) {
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
		rpcClient: NewRpcClient(conn),
	}, nil
}
