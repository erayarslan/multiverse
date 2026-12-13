package agent

import (
	"context"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/erayarslan/multiverse/internal/grpcutil"
	"github.com/erayarslan/multiverse/internal/multipass"
	agentpb "github.com/erayarslan/multiverse/proto/agent"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const gracefulStopTimeout = 2 * time.Second

type Server interface {
	Serve() error
	GracefulStop()
	Port() int
	Addr() string
}

type server struct {
	agentpb.UnimplementedRpcServer
	multipassClient multipass.Client
	listener        net.Listener
	grpcServer      *grpc.Server
	sshMap          map[string]SSH
	sshMu           sync.RWMutex
}

func (s *server) addSSH(uid string, sess SSH) {
	s.sshMu.Lock()
	defer s.sshMu.Unlock()
	s.sshMap[uid] = sess
}

func (s *server) removeSSH(uid string) {
	s.sshMu.Lock()
	sess, ok := s.sshMap[uid]
	delete(s.sshMap, uid)
	s.sshMu.Unlock()

	if ok && sess != nil {
		if err := sess.Close(); err != nil {
			log.Printf("failed to close ssh: %v", err)
		}
	}
}

func (s *server) closeAllSSH() {
	s.sshMu.Lock()
	sessions := make([]SSH, 0, len(s.sshMap))
	for uid, sess := range s.sshMap {
		sessions = append(sessions, sess)
		delete(s.sshMap, uid)
	}
	s.sshMu.Unlock()

	for _, sess := range sessions {
		if sess != nil {
			_ = sess.Close()
		}
	}
}

func (s *server) Serve() error {
	return s.grpcServer.Serve(s.listener)
}

func (s *server) GracefulStop() {
	s.closeAllSSH()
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

func (s *server) Port() int {
	return s.listener.Addr().(*net.TCPAddr).Port
}

func (s *server) Addr() string {
	return s.listener.Addr().String()
}

func (s *server) Launch(ctx context.Context, req *commonpb.LaunchRequest) (*commonpb.LaunchReply, error) {
	return s.multipassClient.Launch(ctx, req)
}

func (s *server) Info(ctx context.Context, req *commonpb.GetInfoRequest) (*commonpb.GetInfoReply, error) {
	return s.multipassClient.Info(ctx, req)
}

type shellReplyWriter struct {
	stream grpc.BidiStreamingServer[commonpb.ShellRequest, commonpb.ShellReply]
	sendMu *sync.Mutex
	isErr  bool
}

func (w *shellReplyWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	payload := append([]byte(nil), p...)
	reply := &commonpb.ShellReply{}
	if w.isErr {
		reply.ErrBuffer = payload
	} else {
		reply.OutBuffer = payload
	}

	w.sendMu.Lock()
	err := w.stream.Send(reply)
	w.sendMu.Unlock()
	if err != nil {
		return 0, err
	}

	return len(p), nil
}

type shellMetadata struct {
	instanceName string
	term         string
	height       int
	width        int
	requestPTY   bool
}

func parseShellMetadata(ctx context.Context) (shellMetadata, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return shellMetadata{}, status.Error(codes.InvalidArgument, "metadata not found in context")
	}

	names := md.Get("instancename")
	if len(names) == 0 || names[0] == "" {
		return shellMetadata{}, status.Error(codes.InvalidArgument, "instance name not found in context")
	}

	requestPTY := true
	if ptyVals := md.Get("pty"); len(ptyVals) > 0 && ptyVals[0] != "" {
		parsed, err := strconv.ParseBool(ptyVals[0])
		if err != nil {
			return shellMetadata{}, status.Errorf(codes.InvalidArgument, "invalid pty value: %q", ptyVals[0])
		}
		requestPTY = parsed
	}

	var h, w int
	if requestPTY {
		heights := md.Get("height")
		if len(heights) == 0 {
			return shellMetadata{}, status.Error(codes.InvalidArgument, "height not found in context")
		}
		var err error
		h, err = strconv.Atoi(heights[0])
		if err != nil || h <= 0 {
			return shellMetadata{}, status.Errorf(codes.InvalidArgument, "invalid height: %q", heights[0])
		}

		widths := md.Get("width")
		if len(widths) == 0 {
			return shellMetadata{}, status.Error(codes.InvalidArgument, "width not found in context")
		}
		w, err = strconv.Atoi(widths[0])
		if err != nil || w <= 0 {
			return shellMetadata{}, status.Errorf(codes.InvalidArgument, "invalid width: %q", widths[0])
		}
	}

	var term string
	if terms := md.Get("term"); len(terms) > 0 {
		term = terms[0]
	}

	return shellMetadata{
		instanceName: names[0],
		term:         term,
		height:       h,
		width:        w,
		requestPTY:   requestPTY,
	}, nil
}

type shellRequestReceiver interface {
	Recv() (*commonpb.ShellRequest, error)
}

func pumpShellInput(
	ctx context.Context,
	done <-chan struct{},
	recv shellRequestReceiver,
	stdin io.WriteCloser,
	requestPTY bool,
	initW, initH int,
	onResize func(height, width int) error,
) {
	defer func() { _ = stdin.Close() }()

	curW, curH := initW, initH
	for {
		in, err := recv.Recv()
		if err != nil {
			return
		}
		select {
		case <-done:
			return
		default:
		}

		rw, rh := int(in.GetWidth()), int(in.GetHeight())
		if requestPTY && rw > 0 && rh > 0 && (in.GetResize() || rw != curW || rh != curH) {
			curW, curH = rw, rh
			if onResize != nil {
				if resizeErr := onResize(rh, rw); resizeErr != nil && !errors.Is(resizeErr, io.EOF) && ctx.Err() == nil {
					log.Printf("failed to resize ssh: %v", resizeErr)
				}
			}
		}

		if data := in.GetInBuffer(); len(data) > 0 {
			if _, writeErr := stdin.Write(data); writeErr != nil {
				return
			}
		}
	}
}

func (s *server) Shell(stream grpc.BidiStreamingServer[commonpb.ShellRequest, commonpb.ShellReply]) error {
	ctx := stream.Context()
	meta, err := parseShellMetadata(ctx)
	if err != nil {
		return err
	}

	info, err := s.multipassClient.SSHInfo(ctx, meta.instanceName)
	if err != nil {
		return err
	}

	var sendMu sync.Mutex
	stdout := &shellReplyWriter{stream: stream, sendMu: &sendMu}
	stderr := &shellReplyWriter{stream: stream, sendMu: &sendMu, isErr: true}

	id := uuid.Must(uuid.NewRandom()).String()
	sess := NewSSH(SSHConfig{
		Host:       info.GetHost(),
		Port:       int(info.GetPort()),
		Username:   info.GetUsername(),
		PEMBytes:   []byte(info.GetPrivKeyBase64()),
		Term:       meta.term,
		Stdout:     stdout,
		Stderr:     stderr,
		Height:     meta.height,
		Width:      meta.width,
		RequestPTY: meta.requestPTY,
	})
	s.addSSH(id, sess)
	defer log.Printf("ssh disconnected: %s", id)
	defer s.removeSSH(id)

	log.Printf("ssh connected: %s", id)
	pumpDone := make(chan struct{})
	exitCode, err := sess.Start(ctx, func(stdin io.WriteCloser) {
		go pumpShellInput(ctx, pumpDone, stream, stdin, meta.requestPTY, meta.width, meta.height, sess.Resize)
	})
	close(pumpDone)
	if err != nil {
		return err
	}

	if exitCode > math.MaxInt32 {
		exitCode = math.MaxInt32
	} else if exitCode < math.MinInt32 {
		exitCode = math.MinInt32
	}
	code := int32(exitCode)
	sendMu.Lock()
	sendErr := stream.Send(&commonpb.ShellReply{ExitCode: &code})
	sendMu.Unlock()
	return sendErr
}

func NewServer(addr string, multipassClient multipass.Client, sec grpcutil.SecurityConfig) (Server, error) {
	bindAddr := net.JoinHostPort(addr, "0")
	opts, err := grpcutil.ServerOptions(bindAddr, sec)
	if err != nil {
		return nil, err
	}

	lis, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return nil, err
	}

	grpcServer := grpc.NewServer(opts...)
	srv := &server{
		multipassClient: multipassClient,
		listener:        lis,
		grpcServer:      grpcServer,
		sshMap:          make(map[string]SSH),
	}
	agentpb.RegisterRpcServer(grpcServer, srv)
	return srv, nil
}
