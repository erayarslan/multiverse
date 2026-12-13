package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	osSignal "os/signal"
	"strconv"
	"sync"

	"github.com/erayarslan/multiverse/internal/grpcutil"
	apipb "github.com/erayarslan/multiverse/proto/api"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	"github.com/moby/sys/signal"
	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	defaultShellWidth  = 80
	defaultShellHeight = 24
)

type ShellSize struct {
	Width  int
	Height int
}

type ShellIO struct {
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
	ResizeCh     <-chan ShellSize
	InstanceName string
	NodeName     string
	Term         string
	Width        int
	Height       int
	NoPTY        bool
}

type ExitCodeError struct {
	Code int
}

func (e *ExitCodeError) Error() string {
	return fmt.Sprintf("remote shell exited with status %d", e.Code)
}

type client struct {
	conn   *grpc.ClientConn
	client apipb.RpcClient
}

type Client interface {
	Instances(ctx context.Context) (*apipb.GetInstancesReply, error)
	Nodes(ctx context.Context) (*apipb.GetNodesReply, error)
	Info(ctx context.Context) (*apipb.GetInfoReply, error)
	Shell(ctx context.Context, instanceName, nodeName string) error
	ShellWithIO(ctx context.Context, ioCfg ShellIO) error
	Launch(ctx context.Context, launchRequest *commonpb.LaunchRequest) (*commonpb.LaunchReply, error)
	Close() error
}

func (c *client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

func (c *client) Instances(ctx context.Context) (*apipb.GetInstancesReply, error) {
	return c.client.Instances(ctx, &apipb.GetInstancesRequest{})
}

func (c *client) Nodes(ctx context.Context) (*apipb.GetNodesReply, error) {
	return c.client.Nodes(ctx, &apipb.GetNodesRequest{})
}

func (c *client) Launch(ctx context.Context, launchRequest *commonpb.LaunchRequest) (*commonpb.LaunchReply, error) {
	return c.client.Launch(ctx, launchRequest)
}

func (c *client) Info(ctx context.Context) (*apipb.GetInfoReply, error) {
	return c.client.Info(ctx, &apipb.GetInfoRequest{})
}

type shellRequestWriter struct {
	stream grpc.BidiStreamingClient[commonpb.ShellRequest, commonpb.ShellReply]
	mu     sync.Mutex
	width  int
	height int
	closed bool
}

func (s *shellRequestWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	payload := append([]byte(nil), p...)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	err := s.stream.Send(&commonpb.ShellRequest{
		InBuffer: payload,
		Width:    int64(s.width),
		Height:   int64(s.height),
	})
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *shellRequestWriter) SendResize(width, height int) error {
	if width <= 0 || height <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.width = width
	s.height = height
	return s.stream.Send(&commonpb.ShellRequest{
		Width:  int64(width),
		Height: int64(height),
		Resize: true,
	})
}

func (s *shellRequestWriter) CloseSend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	_ = s.stream.CloseSend()
}

func startResizeForwarder(
	ctx context.Context,
	done <-chan struct{},
	resizeCh <-chan ShellSize,
	writer *shellRequestWriter,
	wg *sync.WaitGroup,
) {
	if resizeCh == nil {
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case sz, ok := <-resizeCh:
				if !ok {
					return
				}
				if err := writer.SendResize(sz.Width, sz.Height); err != nil {
					return
				}
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
}

func startStdinForwarder(ctx context.Context, stdin io.Reader, writer *shellRequestWriter) {
	if stdin == nil {
		return
	}
	go func() {
		if _, copyErr := io.Copy(writer, stdin); copyErr != nil {
			if ctx.Err() == nil && !errors.Is(copyErr, io.ErrClosedPipe) {
				if st, ok := status.FromError(copyErr); !ok || st.Code() != codes.Canceled {
					log.Printf("failed to copy stdin: %v", copyErr)
				}
			}
		}
		writer.CloseSend()
	}()
}

func (c *client) ShellWithIO(ctx context.Context, ioCfg ShellIO) error {
	width := ioCfg.Width
	height := ioCfg.Height
	if width <= 0 {
		width = defaultShellWidth
	}
	if height <= 0 {
		height = defaultShellHeight
	}

	mdPairs := []string{
		"instanceName", ioCfg.InstanceName,
		"pty", strconv.FormatBool(!ioCfg.NoPTY),
	}
	if !ioCfg.NoPTY {
		mdPairs = append(mdPairs,
			"width", strconv.Itoa(width),
			"height", strconv.Itoa(height),
		)
	}
	if ioCfg.NodeName != "" {
		mdPairs = append(mdPairs, "nodeName", ioCfg.NodeName)
	}
	if ioCfg.Term != "" {
		mdPairs = append(mdPairs, "term", ioCfg.Term)
	}

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := c.client.Shell(metadata.NewOutgoingContext(streamCtx, metadata.Pairs(mdPairs...)))
	if err != nil {
		return err
	}

	writer := &shellRequestWriter{
		stream: stream,
		width:  width,
		height: height,
	}

	done := make(chan struct{})
	var resizeWG sync.WaitGroup
	startResizeForwarder(streamCtx, done, ioCfg.ResizeCh, writer, &resizeWG)
	startStdinForwarder(streamCtx, ioCfg.Stdin, writer)

	var exitCode *int32
	listenErr := grpcutil.ListenBidiClient(stream, func(res *commonpb.ShellReply) error {
		if len(res.GetOutBuffer()) > 0 && ioCfg.Stdout != nil {
			if _, err := ioCfg.Stdout.Write(res.GetOutBuffer()); err != nil {
				return err
			}
		}
		if len(res.GetErrBuffer()) > 0 && ioCfg.Stderr != nil {
			if _, err := ioCfg.Stderr.Write(res.GetErrBuffer()); err != nil {
				return err
			}
		}
		if res.ExitCode != nil {
			code := *res.ExitCode
			exitCode = &code
			writer.CloseSend()
		}
		return nil
	})

	close(done)
	writer.CloseSend()
	cancel()
	resizeWG.Wait()

	if listenErr != nil {
		return listenErr
	}
	if exitCode != nil && *exitCode != 0 {
		return &ExitCodeError{Code: int(*exitCode)}
	}
	return nil
}

func (c *client) Shell(ctx context.Context, instanceName, nodeName string) error {
	stdInFd := int(os.Stdin.Fd())   //nolint:gosec // standard fd conversion required by golang.org/x/term
	stdOutFd := int(os.Stdout.Fd()) //nolint:gosec // standard fd conversion required by golang.org/x/term

	width := defaultShellWidth
	height := defaultShellHeight
	isTTY := term.IsTerminal(stdInFd) && term.IsTerminal(stdOutFd)

	var resizeCh chan ShellSize
	if isTTY {
		w, h, err := term.GetSize(stdOutFd)
		if err != nil {
			return fmt.Errorf("failed to get terminal size: %w", err)
		}
		width, height = w, h

		oldState, err := term.MakeRaw(stdInFd)
		if err != nil {
			return fmt.Errorf("failed to set raw terminal mode: %w", err)
		}
		defer func() {
			if restoreErr := term.Restore(stdInFd, oldState); restoreErr != nil {
				log.Printf("failed to restore terminal state: %v", restoreErr)
			}
		}()

		resizeCh = make(chan ShellSize, 1)
		sigCh := make(chan os.Signal, 1)
		osSignal.Notify(sigCh, signal.SIGWINCH)
		stopWinch := make(chan struct{})
		defer func() {
			osSignal.Stop(sigCh)
			close(stopWinch)
		}()

		go func() {
			for {
				select {
				case <-sigCh:
					if nw, nh, err := term.GetSize(stdOutFd); err == nil {
						select {
						case <-resizeCh:
						default:
						}
						select {
						case resizeCh <- ShellSize{Width: nw, Height: nh}:
						default:
						}
					}
				case <-stopWinch:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	return c.ShellWithIO(ctx, ShellIO{
		Stdin:        os.Stdin,
		Stdout:       os.Stdout,
		Stderr:       os.Stderr,
		ResizeCh:     resizeCh,
		InstanceName: instanceName,
		NodeName:     nodeName,
		Term:         os.Getenv("TERM"),
		Width:        width,
		Height:       height,
		NoPTY:        !isTTY,
	})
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
		client: apipb.NewRpcClient(conn),
	}, nil
}
