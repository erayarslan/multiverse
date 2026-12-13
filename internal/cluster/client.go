package cluster

import (
	"context"
	"errors"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/erayarslan/multiverse/internal/agent"
	"github.com/erayarslan/multiverse/internal/grpcutil"
	clusterpb "github.com/erayarslan/multiverse/proto/cluster"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
)

const (
	initialReconnectBackoff = 500 * time.Millisecond
	maxReconnectBackoff     = 15 * time.Second
	readyPollInterval       = 250 * time.Millisecond
	readyWaitTimeout        = 10 * time.Second
)

type client struct {
	stream        grpc.BidiStreamingClient[clusterpb.SyncRequest, clusterpb.SyncReply]
	client        clusterpb.RpcClient
	agentServer   agent.Server
	state         agent.State
	conn          *grpc.ClientConn
	cancel        context.CancelFunc
	stopStateSync chan struct{}
	done          chan struct{}
	uuid          string
	nodeName      string
	mu            sync.Mutex
	sendMu        sync.Mutex
	closed        bool
}

type Client interface {
	Sync(ctx context.Context) error
	Close() error
}

func (c *client) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *client) setStream(stream grpc.BidiStreamingClient[clusterpb.SyncRequest, clusterpb.SyncReply]) {
	c.mu.Lock()
	c.stream = stream
	c.mu.Unlock()
}

func (c *client) getStream() grpc.BidiStreamingClient[clusterpb.SyncRequest, clusterpb.SyncReply] {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stream
}

func (c *client) sendSnapshot(snap agent.Snapshot) {
	if snap.Resource == nil && len(snap.Instances) == 0 {
		return
	}

	c.sendMu.Lock()
	defer c.sendMu.Unlock()

	if c.isClosed() {
		return
	}
	stream := c.getStream()
	if stream == nil {
		return
	}

	if err := stream.Send(&clusterpb.SyncRequest{
		State: &clusterpb.State{
			Instances:     snap.Instances,
			Resource:      snap.Resource,
			Labels:        snap.Labels,
			Unschedulable: snap.Unschedulable,
		},
	}); err != nil {
		log.Printf("error while sending state: %v", err)
	}
}

func (c *client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	cancel := c.cancel
	close(c.stopStateSync)
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	c.sendMu.Lock()
	stream := c.getStream()
	if stream != nil {
		if err := stream.CloseSend(); err != nil {
			log.Printf("error while closing stream: %v", err)
		}
	}
	c.sendMu.Unlock()

	err := c.conn.Close()
	<-c.done
	return err
}

// Sync maintains the cluster sync stream with iterative exponential-backoff reconnects until ctx is canceled or Close is called.
func (c *client) Sync(ctx context.Context) error {
	syncCtx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		return nil
	}
	c.cancel = cancel
	c.mu.Unlock()
	defer cancel()

	backoff := initialReconnectBackoff

	for {
		if syncCtx.Err() != nil || c.isClosed() {
			return nil
		}

		if !c.waitReady(syncCtx) {
			if syncCtx.Err() != nil || c.isClosed() {
				return nil
			}
			log.Printf("master not ready, retrying in %s...", backoff)
			if !sleepWithContext(syncCtx, backoff) {
				return nil
			}
			backoff = nextBackoff(backoff)
			continue
		}

		joined, err := c.syncOnce(syncCtx)
		if syncCtx.Err() != nil || c.isClosed() || errors.Is(err, context.Canceled) {
			return nil
		}
		if joined {
			backoff = initialReconnectBackoff
		}
		if err != nil {
			log.Printf("error while sync: %v; reconnecting in %s...", err, backoff)
		} else {
			log.Printf("sync stream closed by master; reconnecting in %s...", backoff)
			backoff = initialReconnectBackoff
		}

		if !sleepWithContext(syncCtx, backoff) {
			return nil
		}
		backoff = nextBackoff(backoff)
	}
}

func (c *client) waitReady(ctx context.Context) bool {
	waitCtx, cancel := context.WithTimeout(ctx, readyWaitTimeout)
	defer cancel()

	c.conn.Connect()
	if c.conn.GetState() == connectivity.Ready {
		return true
	}

	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.conn.Connect()
			if c.conn.GetState() == connectivity.Ready {
				return true
			}
		case <-waitCtx.Done():
			return false
		}
	}
}

func (c *client) syncOnce(ctx context.Context) (bool, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	outCtx := metadata.NewOutgoingContext(streamCtx, metadata.Pairs(
		"nodeName", c.nodeName,
		"agentPort", strconv.Itoa(c.agentServer.Port()),
	))

	stream, err := c.client.Sync(outCtx)
	if err != nil {
		return false, err
	}

	c.setStream(stream)
	defer c.setStream(nil)

	// Push current snapshot right away so the master doesn't wait a full poll interval after join/reconnect.
	c.sendSnapshot(c.state.GetState())

	joined := false
	err = grpcutil.ListenBidiClient(stream, func(res *clusterpb.SyncReply) error {
		joined = true
		c.mu.Lock()
		c.uuid = res.GetUuid()
		uid := c.uuid
		c.mu.Unlock()
		log.Printf("joined with uuid: %s", uid)
		return nil
	})
	return joined, err
}

func (c *client) stateSync() {
	defer close(c.done)
	ch := c.state.Listen()
	for {
		select {
		case <-c.stopStateSync:
			return
		case snap, ok := <-ch:
			if !ok {
				return
			}
			if c.isClosed() {
				return
			}
			c.sendSnapshot(snap)
		}
	}
}

func nextBackoff(current time.Duration) time.Duration {
	next := current * 2
	if next > maxReconnectBackoff {
		return maxReconnectBackoff
	}
	return next
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func NewClient(
	addr string,
	nodeName string,
	agentServer agent.Server,
	state agent.State,
	sec grpcutil.SecurityConfig,
) (Client, error) {
	opts, err := grpcutil.ClientDialOptions(sec)
	if err != nil {
		return nil, err
	}
	opts = append(opts, grpc.WithKeepaliveParams(keepalive.ClientParameters{
		Time:                keepalivePingTime,
		Timeout:             keepalivePingTimeout,
		PermitWithoutStream: true,
	}))
	conn, err := grpc.NewClient(addr, opts...)
	if err != nil {
		return nil, err
	}
	c := &client{
		conn:          conn,
		client:        clusterpb.NewRpcClient(conn),
		agentServer:   agentServer,
		nodeName:      nodeName,
		state:         state,
		stopStateSync: make(chan struct{}),
		done:          make(chan struct{}),
	}
	go c.stateSync()
	return c, nil
}
