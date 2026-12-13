package grpcutil

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"net"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	authMetadataKey = "authorization"
	bearerPrefix    = "Bearer "
)

type SecurityConfig struct {
	TLSCertFile   string
	TLSKeyFile    string
	TLSCAFile     string
	TLSServerName string
	AuthToken     string `json:"-"` //nolint:gosec // runtime config field, excluded from JSON serialization
	UseTLS        bool
	TLSClientAuth bool
	Insecure      bool
}

func (s SecurityConfig) HasTLS() bool {
	return s.TLSCertFile != "" || s.TLSKeyFile != ""
}

func (s SecurityConfig) HasAuth() bool {
	return s.AuthToken != "" || (s.HasTLS() && s.TLSClientAuth && s.TLSCAFile != "")
}

// OutboundClientConfig returns the SecurityConfig a server node (master or worker)
// should use for outbound gRPC dials. Client certificates are presented only when
// TLSClientAuth (mTLS) is enabled, so server-only certs work cleanly with server-TLS + auth-token.
func (s SecurityConfig) OutboundClientConfig() SecurityConfig {
	out := s
	if s.HasTLS() {
		out.UseTLS = true
	}
	if !s.TLSClientAuth {
		out.TLSCertFile = ""
		out.TLSKeyFile = ""
	}
	return out
}

// IsLoopbackAddr reports whether addr (either host:port or bare host) targets a loopback interface.
func IsLoopbackAddr(addr string) bool {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func ValidateServerSecurity(addr string, sec SecurityConfig) error {
	if (sec.TLSCertFile == "") != (sec.TLSKeyFile == "") {
		return fmt.Errorf("both tls-cert and tls-key must be specified together")
	}
	if sec.TLSClientAuth && sec.TLSCAFile == "" {
		return fmt.Errorf("tls-client-auth requires -tls-ca")
	}
	if sec.TLSClientAuth && !sec.HasTLS() {
		return fmt.Errorf("tls-client-auth requires -tls-cert and -tls-key")
	}

	if !IsLoopbackAddr(addr) && !sec.Insecure {
		if !sec.HasTLS() || !sec.HasAuth() {
			return fmt.Errorf(
				"refusing to bind non-loopback address %q without TLS and authentication "+
					"(set -tls-cert, -tls-key, and -auth-token or -tls-ca with -tls-client-auth, or pass -insecure explicitly)",
				addr,
			)
		}
	} else if (!sec.HasTLS() || !sec.HasAuth()) && !sec.Insecure {
		log.Printf("warning: listening on loopback %q without TLS/authentication", addr)
	}

	return nil
}

func ServerOptions(addr string, sec SecurityConfig) ([]grpc.ServerOption, error) {
	if err := ValidateServerSecurity(addr, sec); err != nil {
		return nil, err
	}

	var opts []grpc.ServerOption

	if sec.HasTLS() {
		cert, err := tls.LoadX509KeyPair(sec.TLSCertFile, sec.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load server tls keypair: %w", err)
		}
		tlsCfg := &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
		if sec.TLSClientAuth {
			pool, err := loadCertPool(sec.TLSCAFile)
			if err != nil {
				return nil, fmt.Errorf("failed to load client ca cert: %w", err)
			}
			tlsCfg.ClientCAs = pool
			tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
		}
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsCfg)))
	}

	var unaryInterceptors []grpc.UnaryServerInterceptor
	var streamInterceptors []grpc.StreamServerInterceptor

	if sec.AuthToken != "" {
		unaryInterceptors = append(unaryInterceptors, authUnaryServerInterceptor(sec.AuthToken))
		streamInterceptors = append(streamInterceptors, authStreamServerInterceptor(sec.AuthToken))
	}

	if len(unaryInterceptors) > 0 {
		opts = append(opts, grpc.ChainUnaryInterceptor(unaryInterceptors...))
	}
	if len(streamInterceptors) > 0 {
		opts = append(opts, grpc.ChainStreamInterceptor(streamInterceptors...))
	}

	return opts, nil
}

func ClientDialOptions(sec SecurityConfig) ([]grpc.DialOption, error) {
	if (sec.TLSCertFile == "") != (sec.TLSKeyFile == "") {
		return nil, fmt.Errorf("both tls-cert and tls-key must be specified together")
	}

	var opts []grpc.DialOption

	if sec.UseTLS || sec.TLSCAFile != "" || sec.HasTLS() || sec.TLSServerName != "" {
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: sec.TLSServerName,
		}
		if sec.TLSCAFile != "" {
			pool, err := loadCertPool(sec.TLSCAFile)
			if err != nil {
				return nil, fmt.Errorf("failed to load ca cert: %w", err)
			}
			tlsCfg.RootCAs = pool
		}
		if sec.HasTLS() {
			cert, err := tls.LoadX509KeyPair(sec.TLSCertFile, sec.TLSKeyFile)
			if err != nil {
				return nil, fmt.Errorf("failed to load client tls keypair: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	} else {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	if sec.AuthToken != "" {
		opts = append(opts,
			grpc.WithChainUnaryInterceptor(authUnaryClientInterceptor(sec.AuthToken)),
			grpc.WithChainStreamInterceptor(authStreamClientInterceptor(sec.AuthToken)),
		)
	}

	return opts, nil
}

func loadCertPool(caFile string) (*x509.CertPool, error) {
	pemBytes, err := os.ReadFile(caFile) //nolint:gosec // user-configured CA path
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("no valid PEM certificates found in %s", caFile)
	}
	return pool, nil
}

func verifyBearerToken(ctx context.Context, expected string) error {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "missing metadata")
	}
	vals := md.Get(authMetadataKey)
	if len(vals) == 0 {
		return status.Error(codes.Unauthenticated, "missing authorization token")
	}
	got := strings.TrimPrefix(vals[0], bearerPrefix)
	if got == vals[0] {
		return status.Error(codes.Unauthenticated, "invalid authorization scheme")
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		return status.Error(codes.Unauthenticated, "invalid authorization token")
	}
	return nil
}

func authUnaryServerInterceptor(token string) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		_ *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		if err := verifyBearerToken(ctx, token); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

func authStreamServerInterceptor(token string) grpc.StreamServerInterceptor {
	return func(
		srv any,
		ss grpc.ServerStream,
		_ *grpc.StreamServerInfo,
		handler grpc.StreamHandler,
	) error {
		if err := verifyBearerToken(ss.Context(), token); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

func authUnaryClientInterceptor(token string) grpc.UnaryClientInterceptor {
	headerVal := bearerPrefix + token
	return func(
		ctx context.Context,
		method string,
		req, reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		ctx = metadata.AppendToOutgoingContext(ctx, authMetadataKey, headerVal)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func authStreamClientInterceptor(token string) grpc.StreamClientInterceptor {
	headerVal := bearerPrefix + token
	return func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		opts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		ctx = metadata.AppendToOutgoingContext(ctx, authMetadataKey, headerVal)
		return streamer(ctx, desc, cc, method, opts...)
	}
}
