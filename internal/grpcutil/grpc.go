package grpcutil

import (
	"errors"
	"io"

	"google.golang.org/grpc"
)

// ExecuteBidiStream sends req on a bidirectional gRPC stream, half-closes the send
// direction, and drains all server replies until io.EOF. If onReply is non-nil it is
// called for each reply as it arrives. The last reply received before io.EOF is returned.
func ExecuteBidiStream[Req any, Res any](
	stream grpc.BidiStreamingClient[Req, Res],
	req *Req,
	onReply func(res *Res),
) (*Res, error) {
	if err := stream.Send(req); err != nil {
		// In gRPC-Go, Send returning io.EOF indicates the server aborted early;
		// continue to Recv to obtain the actual gRPC status error.
		if !errors.Is(err, io.EOF) {
			return nil, err
		}
	} else if err := stream.CloseSend(); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	var last *Res
	for {
		in, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		last = in
		if onReply != nil {
			onReply(in)
		}
	}

	return last, nil
}

func ListenBidiServer[Req any, Res any](stream grpc.BidiStreamingServer[Req, Res], f func(req *Req) error) error {
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err = f(req); err != nil {
			return err
		}
	}

	return nil
}

func ListenBidiClient[Req any, Res any](stream grpc.BidiStreamingClient[Req, Res], f func(res *Res) error) error {
	for {
		res, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err = f(res); err != nil {
			return err
		}
	}

	return nil
}
