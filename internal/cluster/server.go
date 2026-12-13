package cluster

import (
	"fmt"
	"log"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/erayarslan/multiverse/internal/agent"
	"github.com/erayarslan/multiverse/internal/grpcutil"
	clusterpb "github.com/erayarslan/multiverse/proto/cluster"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	gracefulStopTimeout  = 2 * time.Second
	keepalivePingTime    = 30 * time.Second
	keepalivePingTimeout = 10 * time.Second
	keepaliveMinTime     = 10 * time.Second
)

type WorkerInfo struct {
	AgentClient agent.Client
	IPPort      string
	State       *clusterpb.State
	LastSync    *timestamppb.Timestamp
	NodeName    string
	UUID        string
}

type server struct {
	clusterpb.UnimplementedRpcServer
	listener      net.Listener
	workerInfoMap map[string]*WorkerInfo
	grpcServer    *grpc.Server
	agentSec      grpcutil.SecurityConfig
	workersMu     sync.RWMutex
}

type Server interface {
	IterateWorkers(callback func(info *WorkerInfo) bool)
	Serve() error
	GracefulStop()
	Addr() string
}

// IterateWorkers snapshots all synced workers under RLock, releases the lock, and invokes
// callback in deterministic order so callbacks may safely perform network RPCs.
func (s *server) IterateWorkers(callback func(info *WorkerInfo) bool) {
	s.workersMu.RLock()
	snapshot := make([]*WorkerInfo, 0, len(s.workerInfoMap))
	for _, workerInfo := range s.workerInfoMap {
		if workerInfo.State == nil {
			continue
		}
		var stateCopy *clusterpb.State
		if workerInfo.State != nil {
			stateCopy = proto.Clone(workerInfo.State).(*clusterpb.State)
		}
		var syncCopy *timestamppb.Timestamp
		if workerInfo.LastSync != nil {
			syncCopy = proto.Clone(workerInfo.LastSync).(*timestamppb.Timestamp)
		}
		snapshot = append(snapshot, &WorkerInfo{
			AgentClient: workerInfo.AgentClient,
			IPPort:      workerInfo.IPPort,
			State:       stateCopy,
			LastSync:    syncCopy,
			NodeName:    workerInfo.NodeName,
			UUID:        workerInfo.UUID,
		})
	}
	s.workersMu.RUnlock()

	sort.Slice(snapshot, func(i, j int) bool {
		if snapshot[i].NodeName != snapshot[j].NodeName {
			return snapshot[i].NodeName < snapshot[j].NodeName
		}
		return snapshot[i].UUID < snapshot[j].UUID
	})

	for _, workerInfo := range snapshot {
		if !callback(workerInfo) {
			break
		}
	}
}

func (s *server) addWorkerInfo(uid string, workerInfo *WorkerInfo) {
	s.workersMu.Lock()
	defer s.workersMu.Unlock()
	s.workerInfoMap[uid] = workerInfo
}

func (s *server) updateState(uid string, state *clusterpb.State) error {
	s.workersMu.Lock()
	defer s.workersMu.Unlock()
	if workerInfo, ok := s.workerInfoMap[uid]; ok {
		workerInfo.State = state
		workerInfo.LastSync = timestamppb.Now()
	}
	return nil
}

func (s *server) removeWorkerInfo(uid string) {
	s.workersMu.Lock()
	workerInfo, ok := s.workerInfoMap[uid]
	delete(s.workerInfoMap, uid)
	s.workersMu.Unlock()

	if ok && workerInfo.AgentClient != nil {
		if err := workerInfo.AgentClient.Close(); err != nil {
			log.Printf("failed to close agent client of worker: %v", err)
		}
	}
}

func (s *server) closeAllWorkers() {
	s.workersMu.Lock()
	clients := make([]agent.Client, 0, len(s.workerInfoMap))
	for uid, info := range s.workerInfoMap {
		if info.AgentClient != nil {
			clients = append(clients, info.AgentClient)
		}
		delete(s.workerInfoMap, uid)
	}
	s.workersMu.Unlock()

	for _, c := range clients {
		_ = c.Close()
	}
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

	s.closeAllWorkers()
}

func (s *server) Addr() string {
	return s.listener.Addr().String()
}

func (s *server) Sync(stream grpc.BidiStreamingServer[clusterpb.SyncRequest, clusterpb.SyncReply]) error {
	id := uuid.Must(uuid.NewRandom()).String()
	defer log.Printf("client disconnected: %s", id)
	defer s.removeWorkerInfo(id)

	ctx := stream.Context()

	p, ok := peer.FromContext(ctx)
	if !ok {
		return status.Error(codes.Internal, "failed to get peer from context")
	}

	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.InvalidArgument, "metadata not found in context")
	}

	nodeName := md.Get("nodename")
	if len(nodeName) == 0 || nodeName[0] == "" {
		return status.Error(codes.InvalidArgument, "node name not found in context")
	}

	agentPort := md.Get("agentport")
	if len(agentPort) == 0 {
		return status.Error(codes.InvalidArgument, "agent port not found in context")
	}
	port, err := strconv.Atoi(agentPort[0])
	if err != nil || port < 1 || port > 65535 {
		return status.Errorf(codes.InvalidArgument, "invalid agent port: %q", agentPort[0])
	}

	host, _, err := net.SplitHostPort(p.Addr.String())
	if err != nil {
		return status.Errorf(codes.Internal, "failed to parse peer address %q: %v", p.Addr.String(), err)
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))

	agentClient, err := agent.NewClient(target, s.agentSec)
	if err != nil {
		return fmt.Errorf("failed to create agent client: %w", err)
	}

	s.addWorkerInfo(id, &WorkerInfo{
		AgentClient: agentClient,
		NodeName:    nodeName[0],
		UUID:        id,
		IPPort:      target,
		LastSync:    timestamppb.Now(),
	})

	if err := stream.Send(&clusterpb.SyncReply{
		Uuid: id,
	}); err != nil {
		return fmt.Errorf("failed to send join reply on master: %w", err)
	}

	log.Printf("joined node name: %s, uuid: %s, agent: %s", nodeName[0], id, target)

	return grpcutil.ListenBidiServer(stream, func(req *clusterpb.SyncRequest) error {
		if req.GetState() == nil {
			return nil
		}
		return s.updateState(id, req.GetState())
	})
}

func NewServer(addr string, sec grpcutil.SecurityConfig) (Server, error) {
	opts, err := grpcutil.ServerOptions(addr, sec)
	if err != nil {
		return nil, err
	}

	opts = append(opts,
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    keepalivePingTime,
			Timeout: keepalivePingTimeout,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             keepaliveMinTime,
			PermitWithoutStream: true,
		}),
	)

	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}

	grpcServer := grpc.NewServer(opts...)
	srv := &server{
		workerInfoMap: make(map[string]*WorkerInfo),
		listener:      lis,
		grpcServer:    grpcServer,
		agentSec:      sec.OutboundClientConfig(),
	}
	clusterpb.RegisterRpcServer(grpcServer, srv)
	return srv, nil
}
