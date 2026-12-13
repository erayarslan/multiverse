package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/erayarslan/multiverse/internal/cluster"
	"github.com/erayarslan/multiverse/internal/grpcutil"
	"github.com/erayarslan/multiverse/internal/scheduler"
	apipb "github.com/erayarslan/multiverse/proto/api"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const gracefulStopTimeout = 2 * time.Second

type server struct {
	apipb.UnimplementedRpcServer
	clusterServer cluster.Server
	scheduler     *scheduler.Scheduler
	listener      net.Listener
	grpcServer    *grpc.Server
}

type Server interface {
	Serve() error
	GracefulStop()
	Addr() string
}

func (s *server) Serve() error {
	return s.grpcServer.Serve(s.listener)
}

func (s *server) GracefulStop() {
	done := make(chan struct{})
	go func() {
		s.grpcServer.GracefulStop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(gracefulStopTimeout):
		s.grpcServer.Stop()
		<-done
	}
}

func (s *server) Addr() string {
	return s.listener.Addr().String()
}

func (s *server) Info(ctx context.Context, _ *apipb.GetInfoRequest) (*apipb.GetInfoReply, error) {
	var workers []*cluster.WorkerInfo
	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		workers = append(workers, workerInfo)
		return true
	})

	type workerResult struct {
		nodeName  string
		instances []*commonpb.GetInfoInstance
		err       error
	}

	results := make([]workerResult, len(workers))
	var wg sync.WaitGroup
	for i, w := range workers {
		wg.Add(1)
		go func(idx int, worker *cluster.WorkerInfo) {
			defer wg.Done()
			info, err := worker.AgentClient.Info(ctx, &commonpb.GetInfoRequest{})
			if err != nil {
				log.Printf("failed to get info from worker %s: %v", worker.NodeName, err)
				results[idx] = workerResult{nodeName: worker.NodeName, err: err}
				return
			}
			results[idx] = workerResult{
				nodeName:  worker.NodeName,
				instances: info.GetInstances(),
			}
		}(i, w)
	}
	wg.Wait()

	getInfoReply := &apipb.GetInfoReply{
		Instances: make([]*apipb.GetInfoInstance, 0),
	}
	var failed int
	var firstErr error
	for _, r := range results {
		if r.err != nil {
			failed++
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		for _, instance := range r.instances {
			getInfoReply.Instances = append(getInfoReply.Instances, &apipb.GetInfoInstance{
				NodeName: r.nodeName,
				Instance: instance,
			})
		}
	}
	if len(workers) > 0 && failed == len(workers) {
		return nil, firstErr
	}

	return getInfoReply, nil
}

func (s *server) Instances(_ context.Context, _ *apipb.GetInstancesRequest) (*apipb.GetInstancesReply, error) {
	getInstancesReply := &apipb.GetInstancesReply{
		Instances: make([]*apipb.Instance, 0),
	}

	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		for _, instance := range workerInfo.State.GetInstances() {
			getInstancesReply.Instances = append(getInstancesReply.Instances, &apipb.Instance{
				NodeName: workerInfo.NodeName,
				Instance: instance,
			})
		}
		return true
	})

	return getInstancesReply, nil
}

func (s *server) Nodes(_ context.Context, _ *apipb.GetNodesRequest) (*apipb.GetNodesReply, error) {
	getNodesReply := &apipb.GetNodesReply{
		Nodes: make([]*apipb.Node, 0),
	}

	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		getNodesReply.Nodes = append(getNodesReply.Nodes, &apipb.Node{
			Name:          workerInfo.NodeName,
			LastSync:      workerInfo.LastSync,
			Ipv4:          []string{workerInfo.IPPort},
			Resource:      workerInfo.State.GetResource(),
			Labels:        workerInfo.State.GetLabels(),
			Unschedulable: workerInfo.State.GetUnschedulable(),
		})
		return true
	})

	return getNodesReply, nil
}

func workerHasInstance(w *cluster.WorkerInfo, instanceName string) bool {
	if instanceName == "" {
		return false
	}
	for _, inst := range w.State.GetInstances() {
		if inst.GetName() == instanceName {
			return true
		}
	}
	return false
}

func (s *server) Launch(ctx context.Context, req *commonpb.LaunchRequest) (*commonpb.LaunchReply, error) {
	var allWorkers []*cluster.WorkerInfo
	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		allWorkers = append(allWorkers, workerInfo)
		return true
	})

	reservation, err := s.scheduler.Reserve(allWorkers, req)
	if err != nil {
		return nil, err
	}

	reply, err := reservation.Worker.AgentClient.Launch(ctx, req)
	if err != nil {
		s.scheduler.Release(reservation.ID)
		return nil, err
	}
	if reply == nil {
		reply = &commonpb.LaunchReply{}
	}
	if reply.InstanceName == "" {
		reply.InstanceName = req.GetInstanceName()
	}
	reply.NodeName = reservation.NodeName
	s.scheduler.Confirm(reservation.ID, reply.InstanceName)
	return reply, nil
}

func (s *server) Shell(stream grpc.BidiStreamingServer[commonpb.ShellRequest, commonpb.ShellReply]) error {
	md, ok := metadata.FromIncomingContext(stream.Context())
	if !ok {
		return status.Error(codes.InvalidArgument, "metadata not found in context")
	}

	instanceNames := md.Get("instancename")
	if len(instanceNames) == 0 || instanceNames[0] == "" {
		return status.Error(codes.InvalidArgument, "instance name not found in context")
	}
	instanceName := instanceNames[0]

	var targetNode string
	if nodes := md.Get("nodename"); len(nodes) > 0 {
		targetNode = nodes[0]
	}

	var matches []*cluster.WorkerInfo
	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		if targetNode != "" && workerInfo.NodeName != targetNode {
			return true
		}
		if workerHasInstance(workerInfo, instanceName) {
			matches = append(matches, workerInfo)
		}
		return true
	})

	if len(matches) == 0 {
		if targetNode != "" {
			return status.Errorf(codes.NotFound, "instance %q not found on node %q", instanceName, targetNode)
		}
		return status.Errorf(codes.NotFound, "instance %q not found on any worker", instanceName)
	}
	if len(matches) > 1 {
		nodeNames := make([]string, len(matches))
		for i, m := range matches {
			nodeNames[i] = m.NodeName
		}
		return status.Errorf(
			codes.FailedPrecondition,
			"instance %q exists on multiple nodes (%s); specify -shell-node-name",
			instanceName,
			strings.Join(nodeNames, ", "),
		)
	}

	agentClient := matches[0].AgentClient

	// Forward only explicit shell metadata keys rather than raw HTTP/2 or auth headers.
	outPairs := []string{"instancename", instanceName}
	for _, key := range []string{"width", "height", "term", "pty"} {
		if vals := md.Get(key); len(vals) > 0 {
			outPairs = append(outPairs, key, vals[0])
		}
	}

	agentCtx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	agentStream, err := agentClient.Shell(metadata.NewOutgoingContext(agentCtx, metadata.Pairs(outPairs...)))
	if err != nil {
		return err
	}

	replyDone := make(chan struct{})
	go func() {
		for {
			req, recvErr := stream.Recv()
			if errors.Is(recvErr, io.EOF) {
				_ = agentStream.CloseSend()
				return
			}
			if recvErr != nil {
				cancel()
				if st, ok := status.FromError(recvErr); !ok || st.Code() != codes.Canceled {
					if !errors.Is(recvErr, context.Canceled) {
						log.Printf("failed to listen client shell stream: %v", recvErr)
					}
				}
				return
			}
			select {
			case <-replyDone:
				return
			default:
			}
			if sendErr := agentStream.Send(&commonpb.ShellRequest{
				InBuffer: req.GetInBuffer(),
				Width:    req.GetWidth(),
				Height:   req.GetHeight(),
				Resize:   req.GetResize(),
			}); sendErr != nil {
				// Agent closed its stream (e.g. remote shell exited); do not cancel agentCtx
				// so ListenBidiClient can finish draining remaining output and ExitCode.
				return
			}
		}
	}()

	err = grpcutil.ListenBidiClient(agentStream, func(res *commonpb.ShellReply) error {
		return stream.Send(&commonpb.ShellReply{
			OutBuffer: res.GetOutBuffer(),
			ErrBuffer: res.GetErrBuffer(),
			ExitCode:  res.ExitCode,
		})
	})
	close(replyDone)
	return err
}

func NewServer(addr string, clusterServer cluster.Server, sec grpcutil.SecurityConfig) (Server, error) {
	return NewServerWithScheduler(addr, clusterServer, sec, scheduler.Config{})
}

func NewServerWithScheduler(
	addr string,
	clusterServer cluster.Server,
	sec grpcutil.SecurityConfig,
	schedCfg scheduler.Config,
) (Server, error) {
	sched, err := scheduler.New(schedCfg)
	if err != nil {
		return nil, err
	}

	opts, err := grpcutil.ServerOptions(addr, sec)
	if err != nil {
		return nil, err
	}

	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}

	grpcServer := grpc.NewServer(opts...)
	srv := &server{
		clusterServer: clusterServer,
		scheduler:     sched,
		listener:      lis,
		grpcServer:    grpcServer,
	}
	apipb.RegisterRpcServer(grpcServer, srv)
	return srv, nil
}
