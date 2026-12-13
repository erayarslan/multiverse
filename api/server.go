package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/erayarslan/multiverse/cluster"
	"github.com/erayarslan/multiverse/common"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const gracefulStopTimeout = 2 * time.Second

type server struct {
	UnimplementedRpcServer
	clusterServer cluster.Server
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

func (s *server) Info(ctx context.Context, _ *GetInfoRequest) (*GetInfoReply, error) {
	var workers []*cluster.WorkerInfo
	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		workers = append(workers, workerInfo)
		return true
	})

	type workerResult struct {
		nodeName  string
		instances []*common.GetInfoInstance
	}

	results := make([]workerResult, len(workers))
	var wg sync.WaitGroup
	for i, w := range workers {
		wg.Add(1)
		go func(idx int, worker *cluster.WorkerInfo) {
			defer wg.Done()
			info, err := worker.AgentClient.Info(ctx, &common.GetInfoRequest{})
			if err != nil {
				log.Printf("failed to get info from worker %s: %v", worker.NodeName, err)
				return
			}
			results[idx] = workerResult{
				nodeName:  worker.NodeName,
				instances: info.GetInstances(),
			}
		}(i, w)
	}
	wg.Wait()

	getInfoReply := &GetInfoReply{
		Instances: make([]*GetInfoInstance, 0),
	}
	for _, r := range results {
		for _, instance := range r.instances {
			getInfoReply.Instances = append(getInfoReply.Instances, &GetInfoInstance{
				NodeName: r.nodeName,
				Instance: instance,
			})
		}
	}

	return getInfoReply, nil
}

func (s *server) Instances(_ context.Context, _ *GetInstancesRequest) (*GetInstancesReply, error) {
	getInstancesReply := &GetInstancesReply{
		Instances: make([]*Instance, 0),
	}

	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		for _, instance := range workerInfo.State.GetInstances() {
			getInstancesReply.Instances = append(getInstancesReply.Instances, &Instance{
				NodeName: workerInfo.NodeName,
				Instance: instance,
			})
		}
		return true
	})

	return getInstancesReply, nil
}

func (s *server) Nodes(_ context.Context, _ *GetNodesRequest) (*GetNodesReply, error) {
	getNodesReply := &GetNodesReply{
		Nodes: make([]*Node, 0),
	}

	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		getNodesReply.Nodes = append(getNodesReply.Nodes, &Node{
			Name:     workerInfo.NodeName,
			LastSync: workerInfo.LastSync,
			Ipv4:     []string{workerInfo.IPPort},
			Resource: workerInfo.State.GetResource(),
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

func workerMeetsRequirements(w *cluster.WorkerInfo, reqCores int32, reqMem, reqDisk uint64) bool {
	res := w.State.GetResource()
	if res == nil {
		return reqCores == 0 && reqMem == 0 && reqDisk == 0
	}
	if reqCores > 0 && res.GetCpu().GetAvailable() < reqCores {
		return false
	}
	if reqMem > 0 && res.GetMemory().GetAvailable() < reqMem {
		return false
	}
	if reqDisk > 0 && res.GetDisk().GetAvailable() < reqDisk {
		return false
	}
	return true
}

func (s *server) Launch(ctx context.Context, req *common.LaunchRequest) (*common.LaunchReply, error) {
	var reqMem, reqDisk uint64
	var err error
	if req.GetMemSize() != "" {
		reqMem, err = common.ParseByteSize(req.GetMemSize())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid mem_size: %v", err)
		}
	}
	if req.GetDiskSpace() != "" {
		reqDisk, err = common.ParseByteSize(req.GetDiskSpace())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid disk_space: %v", err)
		}
	}
	reqCores := req.GetNumCores()
	if reqCores < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "num_cores must be non-negative")
	}

	var allWorkers []*cluster.WorkerInfo
	s.clusterServer.IterateWorkers(func(workerInfo *cluster.WorkerInfo) bool {
		allWorkers = append(allWorkers, workerInfo)
		return true
	})
	if len(allWorkers) == 0 {
		return nil, status.Error(codes.Unavailable, "no synced workers available")
	}

	targetNode := req.GetNodeName()
	candidates := make([]*cluster.WorkerInfo, 0, len(allWorkers))
	for _, w := range allWorkers {
		if targetNode != "" && w.NodeName != targetNode {
			continue
		}
		if workerHasInstance(w, req.GetInstanceName()) {
			return nil, status.Errorf(
				codes.AlreadyExists,
				"instance %q already exists on node %q",
				req.GetInstanceName(),
				w.NodeName,
			)
		}
		candidates = append(candidates, w)
	}

	if len(candidates) == 0 {
		return nil, status.Errorf(codes.NotFound, "worker node %q not found", targetNode)
	}

	eligible := make([]*cluster.WorkerInfo, 0, len(candidates))
	for _, w := range candidates {
		if workerMeetsRequirements(w, reqCores, reqMem, reqDisk) {
			eligible = append(eligible, w)
		}
	}
	if len(eligible) == 0 {
		return nil, status.Errorf(
			codes.ResourceExhausted,
			"no worker has sufficient resources (cores=%d mem=%s disk=%s)",
			reqCores,
			req.GetMemSize(),
			req.GetDiskSpace(),
		)
	}

	// Pick worker with highest available memory, then CPU, then disk, then node name.
	sort.Slice(eligible, func(i, j int) bool {
		ri := eligible[i].State.GetResource()
		rj := eligible[j].State.GetResource()
		if ri.GetMemory().GetAvailable() != rj.GetMemory().GetAvailable() {
			return ri.GetMemory().GetAvailable() > rj.GetMemory().GetAvailable()
		}
		if ri.GetCpu().GetAvailable() != rj.GetCpu().GetAvailable() {
			return ri.GetCpu().GetAvailable() > rj.GetCpu().GetAvailable()
		}
		if ri.GetDisk().GetAvailable() != rj.GetDisk().GetAvailable() {
			return ri.GetDisk().GetAvailable() > rj.GetDisk().GetAvailable()
		}
		return eligible[i].NodeName < eligible[j].NodeName
	})

	selected := eligible[0]
	reply, err := selected.AgentClient.Launch(ctx, req)
	if err != nil {
		return nil, err
	}
	if reply == nil {
		reply = &common.LaunchReply{}
	}
	if reply.InstanceName == "" {
		reply.InstanceName = req.GetInstanceName()
	}
	reply.NodeName = selected.NodeName
	return reply, nil
}

func (s *server) Shell(stream grpc.BidiStreamingServer[common.ShellRequest, common.ShellReply]) error {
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
			if sendErr := agentStream.Send(&common.ShellRequest{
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

	err = common.ListenBidiClient(agentStream, func(res *common.ShellReply) error {
		return stream.Send(&common.ShellReply{
			OutBuffer: res.GetOutBuffer(),
			ErrBuffer: res.GetErrBuffer(),
			ExitCode:  res.ExitCode,
		})
	})
	close(replyDone)
	return err
}

func NewServer(addr string, clusterServer cluster.Server, sec common.SecurityConfig) (Server, error) {
	opts, err := common.ServerOptions(addr, sec)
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
		listener:      lis,
		grpcServer:    grpcServer,
	}
	RegisterRpcServer(grpcServer, srv)
	return srv, nil
}
