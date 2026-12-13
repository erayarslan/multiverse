package role

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/erayarslan/multiverse/internal/api"
	"github.com/erayarslan/multiverse/internal/config"
	"github.com/erayarslan/multiverse/internal/units"
	agentpb "github.com/erayarslan/multiverse/proto/agent"
	apipb "github.com/erayarslan/multiverse/proto/api"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type stubAPIClient struct {
	instancesReply *apipb.GetInstancesReply
	nodesReply     *apipb.GetNodesReply
	infoReply      *apipb.GetInfoReply
	launchReply    *commonpb.LaunchReply
	closed         bool
}

func (s *stubAPIClient) Instances(_ context.Context) (*apipb.GetInstancesReply, error) {
	return s.instancesReply, nil
}

func (s *stubAPIClient) Nodes(_ context.Context) (*apipb.GetNodesReply, error) {
	return s.nodesReply, nil
}

func (s *stubAPIClient) Info(_ context.Context) (*apipb.GetInfoReply, error) {
	return s.infoReply, nil
}

func (s *stubAPIClient) Shell(_ context.Context, _, _ string) error { return nil }

func (s *stubAPIClient) ShellWithIO(_ context.Context, _ api.ShellIO) error {
	return nil
}

func (s *stubAPIClient) Launch(_ context.Context, _ *commonpb.LaunchRequest) (*commonpb.LaunchReply, error) {
	return s.launchReply, nil
}

func (s *stubAPIClient) Close() error {
	s.closed = true
	return nil
}

func TestClientFormattingEdgeCases(t *testing.T) {
	t.Run("instances joins multiple IPv4 with commas without breaking rows", func(t *testing.T) {
		var out bytes.Buffer
		c := &client{
			apiClient: &stubAPIClient{
				instancesReply: &apipb.GetInstancesReply{
					Instances: []*apipb.Instance{
						{
							NodeName: "node-1",
							Instance: &agentpb.Instance{
								Name:  "primary",
								State: "Running",
								Ipv4:  []string{"10.0.0.10", "192.168.1.10"},
								Image: "24.04 LTS",
							},
						},
					},
				},
			},
			out: &out,
		}
		if err := c.instances(context.Background()); err != nil {
			t.Fatalf("instances failed: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lines (header + 1 instance), got %d:\n%s", len(lines), out.String())
		}
		if !strings.Contains(lines[1], "10.0.0.10, 192.168.1.10") {
			t.Fatalf("expected comma-joined IPs on same row, got: %q", lines[1])
		}
	})

	t.Run("nodes handles nil resource and formats GiB", func(t *testing.T) {
		var out bytes.Buffer
		c := &client{
			apiClient: &stubAPIClient{
				nodesReply: &apipb.GetNodesReply{
					Nodes: []*apipb.Node{
						{
							Name:     "node-empty",
							Ipv4:     []string{"127.0.0.1:40001"},
							Resource: nil,
						},
						{
							Name:     "node-ok",
							Ipv4:     []string{"127.0.0.1:40002"},
							LastSync: timestamppb.New(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
							Labels:   map[string]string{"disk": "nvme"},
							Resource: &agentpb.Resource{
								Cpu:    &agentpb.CPU{Total: 8, Reserved: 2, Allocated: 2, Available: 8},
								Memory: &agentpb.Memory{Total: 16 * units.GiB, Reserved: 2 * units.GiB, Allocated: 4 * units.GiB, Available: 7*units.GiB + 512*units.MiB},
								Disk:   &agentpb.Disk{Total: 100 * units.GiB, Reserved: 10 * units.GiB, Allocated: 20 * units.GiB, Available: 42 * units.GiB},
							},
						},
						{
							Name: "node-full-disk",
							Ipv4: []string{"127.0.0.1:40003"},
							Resource: &agentpb.Resource{
								Cpu:    &agentpb.CPU{Total: 4, Available: 4},
								Memory: &agentpb.Memory{Total: 8 * units.GiB, Available: 8 * units.GiB},
								Disk:   &agentpb.Disk{Total: 100 * units.GiB, Available: 0},
							},
						},
					},
				},
			},
			out: &out,
		}
		if err := c.nodes(context.Background()); err != nil {
			t.Fatalf("nodes failed: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "4/6") || !strings.Contains(got, "7.5GiB/14.0GiB") || !strings.Contains(got, "42.0GiB/90.0GiB") || !strings.Contains(got, "disk=nvme") {
			t.Fatalf("expected schedulable free/allocatable formatting and labels, got:\n%s", got)
		}
		if !strings.Contains(got, "0.0GiB/100.0GiB") {
			t.Fatalf("expected zero available disk to format as 0.0GiB/100.0GiB, got:\n%s", got)
		}
		if !strings.Contains(got, "node-empty") {
			t.Fatalf("expected node-empty row, got:\n%s", got)
		}
	})

	t.Run("info handles stopped instances with empty usage strings", func(t *testing.T) {
		var out bytes.Buffer
		c := &client{
			apiClient: &stubAPIClient{
				infoReply: &apipb.GetInfoReply{
					Instances: []*apipb.GetInfoInstance{
						{
							NodeName: "node-1",
							Instance: &commonpb.GetInfoInstance{
								Name:        "stopped-vm",
								State:       "Stopped",
								CpuCount:    "2",
								Load:        "",
								DiskUsage:   "",
								DiskTotal:   "5368709120",
								MemoryUsage: "",
								MemoryTotal: "1073741824",
							},
						},
						{
							NodeName: "node-1",
							Instance: &commonpb.GetInfoInstance{
								Name:        "running-vm",
								State:       "Running",
								CpuCount:    "2",
								Load:        "0.10 0.05 0.01",
								DiskUsage:   "2147483648",
								DiskTotal:   "5368709120",
								MemoryUsage: "536870912",
								MemoryTotal: "1073741824",
							},
						},
					},
				},
			},
			out: &out,
		}
		if err := c.info(context.Background()); err != nil {
			t.Fatalf("info failed on stopped instance: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "stopped-vm") || !strings.Contains(got, "- out of 5.0GiB") {
			t.Fatalf("unexpected stopped VM info output:\n%s", got)
		}
		if !strings.Contains(got, "2.0GiB out of 5.0GiB") || !strings.Contains(got, "0.5GiB out of 1.0GiB") {
			t.Fatalf("unexpected running VM info output:\n%s", got)
		}
	})
}

func TestClientActionValidationAndNilShutdown(t *testing.T) {
	cfg, err := config.ParseConfig([]string{"-client"})
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	cl := NewClientWithWriter(cfg, nil, &bytes.Buffer{})
	if err := cl.Execute(context.Background()); err == nil {
		t.Fatal("expected error when no client action flag is set")
	}
	// Must not panic when apiClient was never initialized.
	if err := cl.GracefulShutdown(); err != nil {
		t.Fatalf("GracefulShutdown on unstarted client failed: %v", err)
	}

	cfgMulti, _ := config.ParseConfig([]string{"-client", "-nodes", "-instances"})
	if err := NewClientWithWriter(cfgMulti, nil, &bytes.Buffer{}).Execute(context.Background()); err == nil {
		t.Fatal("expected error when multiple client actions are specified")
	}

	// Unstarted master & worker shutdown must not panic.
	if err := NewMaster(cfg).GracefulShutdown(); err != nil {
		t.Fatalf("GracefulShutdown on unstarted master failed: %v", err)
	}
	if err := NewWorker(cfg).GracefulShutdown(); err != nil {
		t.Fatalf("GracefulShutdown on unstarted worker failed: %v", err)
	}

	// NaN / Inf / negative values rejected in parseOptionalBytes.
	for _, bad := range []string{"", "NaN", "+Inf", "-Inf", "-10", "abc"} {
		if _, err := parseOptionalBytes(bad); err == nil {
			t.Fatalf("parseOptionalBytes(%q) expected error, got nil", bad)
		}
	}
}
