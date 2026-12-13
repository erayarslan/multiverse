package common

import (
	"testing"
)

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		input   string
		want    uint64
		wantErr bool
	}{
		{input: "512M", want: 512 * MiB},
		{input: "1G", want: GiB},
		{input: "5GiB", want: 5 * GiB},
		{input: "2.5G", want: 2*GiB + 512*MiB},
		{input: "1024K", want: 1024 * KiB},
		{input: "1T", want: TiB},
		{input: "4096", want: 4096},
		{input: "2048B", want: 2048},
		{input: "", wantErr: true},
		{input: "-1G", wantErr: true},
		{input: "not-a-size", wantErr: true},
		{input: "NaNG", wantErr: true},
	}

	for _, tc := range tests {
		got, err := ParseByteSize(tc.input)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseByteSize(%q) expected error, got %d", tc.input, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseByteSize(%q) unexpected error: %v", tc.input, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseByteSize(%q) = %d, want %d", tc.input, got, tc.want)
		}
	}
}

func TestFormatBytesGiB(t *testing.T) {
	if got := FormatBytesGiB(5 * GiB); got != "5.0GiB" {
		t.Fatalf("FormatBytesGiB(5GiB) = %q, want %q", got, "5.0GiB")
	}
	if got := FormatBytesGiB(2*GiB + 512*MiB); got != "2.5GiB" {
		t.Fatalf("FormatBytesGiB(2.5GiB) = %q, want %q", got, "2.5GiB")
	}
}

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
			name:    "non-loopback with mTLS allowed",
			addr:    "0.0.0.0:1337",
			sec:     SecurityConfig{TLSCertFile: "cert.pem", TLSKeyFile: "key.pem", TLSCAFile: "ca.pem"},
			wantErr: false,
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
