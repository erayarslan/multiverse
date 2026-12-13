package agent

import (
	"context"

	"github.com/erayarslan/multiverse/internal/grpcutil"
	agentpb "github.com/erayarslan/multiverse/proto/agent"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	"google.golang.org/grpc"
)

type client struct {
	conn   *grpc.ClientConn
	client agentpb.RpcClient
}

type Client interface {
	Info(ctx context.Context, request *commonpb.GetInfoRequest) (*commonpb.GetInfoReply, error)
	Shell(ctx context.Context) (grpc.BidiStreamingClient[commonpb.ShellRequest, commonpb.ShellReply], error)
	Close() error
	Launch(ctx context.Context, request *commonpb.LaunchRequest) (*commonpb.LaunchReply, error)
}

func (c *client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

func (c *client) Info(ctx context.Context, request *commonpb.GetInfoRequest) (*commonpb.GetInfoReply, error) {
	return c.client.Info(ctx, request)
}

func (c *client) Launch(ctx context.Context, launchRequest *commonpb.LaunchRequest) (*commonpb.LaunchReply, error) {
	return c.client.Launch(ctx, launchRequest)
}

func (c *client) Shell(ctx context.Context) (grpc.BidiStreamingClient[commonpb.ShellRequest, commonpb.ShellReply], error) {
	return c.client.Shell(ctx)
}

func NewClient(addr string, sec grpcutil.SecurityConfig) (Client, error) {
	opts, err := grpcutil.ClientDialOptions(sec)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(addr, opts...)
	if err != nil {
		return nil, err
	}
	return &client{
		conn:   conn,
		client: agentpb.NewRpcClient(conn),
	}, nil
}
