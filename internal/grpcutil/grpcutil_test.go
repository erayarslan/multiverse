package grpcutil

import (
	"io"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIsLoopbackAddr(t *testing.T) {
	loopback := []string{
		"localhost",
		"LOCALHOST:1337",
		"127.0.0.1",
		"127.0.0.1:1338",
		"127.0.1.1:8080",
		"::1",
		"[::1]:1337",
	}
	for _, addr := range loopback {
		if !IsLoopbackAddr(addr) {
			t.Errorf("IsLoopbackAddr(%q) = false, want true", addr)
		}
	}

	nonLoopback := []string{
		"",
		"0.0.0.0",
		"0.0.0.0:1337",
		"::",
		"[::]:1337",
		"192.168.1.50:1337",
		"example.com:1337",
	}
	for _, addr := range nonLoopback {
		if IsLoopbackAddr(addr) {
			t.Errorf("IsLoopbackAddr(%q) = true, want false", addr)
		}
	}
}

func TestValidateServerSecurity(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		sec     SecurityConfig
		wantErr bool
	}{
		{
			name:    "loopback without tls or auth allowed",
			addr:    "localhost:1337",
			sec:     SecurityConfig{},
			wantErr: false,
		},
		{
			name:    "non-loopback without tls or auth rejected",
			addr:    "0.0.0.0:1337",
			sec:     SecurityConfig{},
			wantErr: true,
		},
		{
			name:    "non-loopback with tls only rejected",
			addr:    "0.0.0.0:1337",
			sec:     SecurityConfig{TLSCertFile: "cert.pem", TLSKeyFile: "key.pem"},
			wantErr: true,
		},
		{
			name:    "non-loopback with token only rejected",
			addr:    "192.168.1.10:1337",
			sec:     SecurityConfig{AuthToken: "secret"},
			wantErr: true,
		},
		{
			name:    "non-loopback with tls and token allowed",
			addr:    "0.0.0.0:1337",
			sec:     SecurityConfig{TLSCertFile: "cert.pem", TLSKeyFile: "key.pem", AuthToken: "secret"},
			wantErr: false,
		},
		{
			name:    "non-loopback with tls and ca only without client-auth rejected",
			addr:    "0.0.0.0:1337",
			sec:     SecurityConfig{TLSCertFile: "cert.pem", TLSKeyFile: "key.pem", TLSCAFile: "ca.pem"},
			wantErr: true,
		},
		{
			name:    "non-loopback with mTLS allowed",
			addr:    "0.0.0.0:1337",
			sec:     SecurityConfig{TLSCertFile: "cert.pem", TLSKeyFile: "key.pem", TLSCAFile: "ca.pem", TLSClientAuth: true},
			wantErr: false,
		},
		{
			name:    "tls-client-auth without ca rejected",
			addr:    "localhost:1337",
			sec:     SecurityConfig{TLSCertFile: "cert.pem", TLSKeyFile: "key.pem", TLSClientAuth: true},
			wantErr: true,
		},
		{
			name:    "non-loopback with explicit insecure allowed",
			addr:    "0.0.0.0:1337",
			sec:     SecurityConfig{Insecure: true},
			wantErr: false,
		},
		{
			name:    "mismatched cert without key rejected",
			addr:    "localhost:1337",
			sec:     SecurityConfig{TLSCertFile: "cert.pem"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateServerSecurity(tc.addr, tc.sec)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestOutboundClientConfig(t *testing.T) {
	serverOnly := SecurityConfig{
		TLSCertFile:   "server.pem",
		TLSKeyFile:    "server.key",
		TLSCAFile:     "ca.pem",
		AuthToken:     "tok",
		TLSClientAuth: false,
	}
	out := serverOnly.OutboundClientConfig()
	if out.TLSCertFile != "" || out.TLSKeyFile != "" {
		t.Fatalf("expected server-only cert stripped for outbound non-mTLS dial, got %+v", out)
	}
	if !out.UseTLS {
		t.Fatalf("expected UseTLS=true preserved on outbound config when server had TLS, got %+v", out)
	}
	if out.TLSCAFile != "ca.pem" || out.AuthToken != "tok" {
		t.Fatalf("expected CA and auth token preserved, got %+v", out)
	}

	// System-CA server TLS (no custom TLSCAFile) must still dial with TLS instead of plaintext.
	systemCAServer := SecurityConfig{
		TLSCertFile: "fullchain.pem",
		TLSKeyFile:  "privkey.pem",
		AuthToken:   "tok",
	}
	if outSys := systemCAServer.OutboundClientConfig(); !outSys.UseTLS || outSys.TLSCertFile != "" {
		t.Fatalf("expected UseTLS=true and stripped cert for system-CA outbound dial, got %+v", outSys)
	}

	mtls := serverOnly
	mtls.TLSClientAuth = true
	outMTLS := mtls.OutboundClientConfig()
	if outMTLS.TLSCertFile != "server.pem" || outMTLS.TLSKeyFile != "server.key" || !outMTLS.UseTLS {
		t.Fatalf("expected client cert and UseTLS preserved for mTLS, got %+v", outMTLS)
	}
}

type dummyReq struct{}

type dummyRes struct{}

type fakeEarlyAbortStream struct {
	grpc.ClientStream
	sendErr error
	recvErr error
}

func (f *fakeEarlyAbortStream) Send(_ *dummyReq) error   { return f.sendErr }
func (f *fakeEarlyAbortStream) Recv() (*dummyRes, error) { return nil, f.recvErr }
func (f *fakeEarlyAbortStream) CloseSend() error         { return nil }

func TestExecuteBidiStreamSurfacesStatusOnSendEOF(t *testing.T) {
	wantErr := status.Error(codes.Unauthenticated, "client certificate not authorized")
	stream := &fakeEarlyAbortStream{
		sendErr: io.EOF,
		recvErr: wantErr,
	}
	_, err := ExecuteBidiStream(stream, &dummyReq{}, nil)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated from Recv after Send EOF, got %v", err)
	}
}
