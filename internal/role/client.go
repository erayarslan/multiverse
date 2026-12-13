package role

import (
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/erayarslan/multiverse/internal/api"
	"github.com/erayarslan/multiverse/internal/config"
	"github.com/erayarslan/multiverse/internal/units"
	commonpb "github.com/erayarslan/multiverse/proto/common"
)

type client struct {
	apiClient api.Client
	cfg       *config.Config
	doneCh    chan struct{}
	out       io.Writer
}

func (c *client) instances(ctx context.Context) error {
	getInstancesReply, err := c.apiClient.Instances(ctx)
	if err != nil {
		return fmt.Errorf("error while listing instances: %w", err)
	}

	w := tabwriter.NewWriter(c.out, 10, 1, 5, ' ', 0)
	fs := "%s\t%s\t%s\t%s\t%s\n"
	if _, err = fmt.Fprintf(w, fs, "Node Name", "Instance Name", "State", "IPv4", "Image"); err != nil {
		return err
	}
	for _, n := range getInstancesReply.GetInstances() {
		inst := n.GetInstance()
		ipv4 := "-"
		if addrs := inst.GetIpv4(); len(addrs) > 0 {
			ipv4 = strings.Join(addrs, ", ")
		}
		image := inst.GetImage()
		if image == "" {
			image = "-"
		}
		if _, err = fmt.Fprintf(w, fs, n.GetNodeName(), inst.GetName(), inst.GetState(), ipv4, image); err != nil {
			return err
		}
	}

	return w.Flush()
}

func formatNodeLabels(labels map[string]string, unschedulable bool) string {
	parts := make([]string, 0, len(labels)+1)
	if len(labels) > 0 {
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, labels[k]))
		}
	}
	if unschedulable {
		parts = append(parts, "unschedulable")
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ",")
}

func formatSchedulableBytes(total, reserved, allocated, osAvail uint64) string {
	if total == 0 {
		return units.FormatBytesGiB(osAvail)
	}
	var alloc uint64
	if total > reserved {
		alloc = total - reserved
	}
	var free uint64
	if alloc > allocated {
		free = alloc - allocated
	}
	if osAvail < free {
		free = osAvail
	}
	return fmt.Sprintf("%s/%s", units.FormatBytesGiB(free), units.FormatBytesGiB(alloc))
}

func formatSchedulableCPU(total, reserved, allocated, osAvail int32) string {
	if total <= 0 {
		return fmt.Sprintf("%d", osAvail)
	}
	alloc := total - reserved
	if alloc < 0 {
		alloc = 0
	}
	free := alloc - allocated
	if free < 0 {
		free = 0
	}
	return fmt.Sprintf("%d/%d", free, alloc)
}

func (c *client) nodes(ctx context.Context) error {
	getNodesReply, err := c.apiClient.Nodes(ctx)
	if err != nil {
		return fmt.Errorf("error while listing nodes: %w", err)
	}

	w := tabwriter.NewWriter(c.out, 10, 1, 5, ' ', 0)
	fs := "%s\t%s\t%s\t%s\t%s\t%s\t%s\n"
	if _, err = fmt.Fprintf(w, fs, "Node Name", "IPv4", "Cpu", "Mem", "Disk", "Labels", "Last Sync"); err != nil {
		return err
	}
	for _, n := range getNodesReply.GetNodes() {
		ipv4 := "-"
		if addrs := n.GetIpv4(); len(addrs) > 0 {
			ipv4 = strings.Join(addrs, ", ")
		}

		cpuStr, memStr, diskStr := "-", "-", "-"
		if res := n.GetResource(); res != nil {
			if cpuRes := res.GetCpu(); cpuRes != nil {
				cpuStr = formatSchedulableCPU(cpuRes.GetTotal(), cpuRes.GetReserved(), cpuRes.GetAllocated(), cpuRes.GetAvailable())
			}
			if memRes := res.GetMemory(); memRes != nil {
				memStr = formatSchedulableBytes(memRes.GetTotal(), memRes.GetReserved(), memRes.GetAllocated(), memRes.GetAvailable())
			}
			if diskRes := res.GetDisk(); diskRes != nil {
				diskStr = formatSchedulableBytes(diskRes.GetTotal(), diskRes.GetReserved(), diskRes.GetAllocated(), diskRes.GetAvailable())
			}
		}

		lastSync := "-"
		if ts := n.GetLastSync(); ts != nil {
			lastSync = ts.AsTime().UTC().Format("2006-01-02 15:04:05 MST")
		}

		labelsStr := formatNodeLabels(n.GetLabels(), n.GetUnschedulable())

		if _, err = fmt.Fprintf(w, fs, n.GetName(), ipv4, cpuStr, memStr, diskStr, labelsStr, lastSync); err != nil {
			return err
		}
	}

	return w.Flush()
}

func formatUsagePair(usageStr, totalStr string) string {
	usage, usageErr := parseOptionalBytes(usageStr)
	total, totalErr := parseOptionalBytes(totalStr)

	switch {
	case usageErr == nil && totalErr == nil:
		return fmt.Sprintf("%s out of %s", units.FormatBytesGiB(usage), units.FormatBytesGiB(total))
	case totalErr == nil:
		return fmt.Sprintf("- out of %s", units.FormatBytesGiB(total))
	default:
		return "-"
	}
}

func parseOptionalBytes(raw string) (uint64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("empty")
	}
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v >= float64(math.MaxUint64) {
		return 0, fmt.Errorf("invalid byte value %q", raw)
	}
	return uint64(v), nil
}

func (c *client) info(ctx context.Context) error {
	getInfoReply, err := c.apiClient.Info(ctx)
	if err != nil {
		return fmt.Errorf("error while getting info: %w", err)
	}

	w := tabwriter.NewWriter(c.out, 10, 1, 5, ' ', 0)
	fs := "%s\t%s\t%s\t%s\t%s\t%s\t%s\n"
	if _, err = fmt.Fprintf(w, fs, "Node Name", "Instance Name", "State", "Cpu", "Load", "Disk", "Memory"); err != nil {
		return err
	}
	for _, n := range getInfoReply.GetInstances() {
		inst := n.GetInstance()
		state := inst.GetState()
		if state == "" {
			state = "-"
		}
		cpuCount := inst.GetCpuCount()
		if cpuCount == "" {
			cpuCount = "-"
		}
		load := inst.GetLoad()
		if load == "" {
			load = "-"
		}
		diskStr := formatUsagePair(inst.GetDiskUsage(), inst.GetDiskTotal())
		memStr := formatUsagePair(inst.GetMemoryUsage(), inst.GetMemoryTotal())

		if _, err = fmt.Fprintf(w, fs, n.GetNodeName(), inst.GetName(), state, cpuCount, load, diskStr, memStr); err != nil {
			return err
		}
	}

	return w.Flush()
}

func (c *client) shell(ctx context.Context) error {
	return c.apiClient.Shell(ctx, c.cfg.ShellInstanceName, c.cfg.ShellNodeName)
}

func (c *client) launch(ctx context.Context) error {
	numCores, err := strconv.ParseInt(c.cfg.LaunchNumCores, 10, 32)
	if err != nil || numCores <= 0 {
		return fmt.Errorf("invalid launch-num-cores %q", c.cfg.LaunchNumCores)
	}

	var reqCores int32
	if c.cfg.LaunchRequestCores != "" {
		parsed, parseErr := strconv.ParseInt(c.cfg.LaunchRequestCores, 10, 32)
		if parseErr != nil || parsed <= 0 {
			return fmt.Errorf("invalid launch-request-cores %q", c.cfg.LaunchRequestCores)
		}
		reqCores = int32(parsed)
	}

	reply, err := c.apiClient.Launch(ctx, &commonpb.LaunchRequest{
		InstanceName:     c.cfg.LaunchInstanceName,
		Image:            c.cfg.LaunchImage,
		NodeName:         c.cfg.LaunchNodeName,
		NumCores:         int32(numCores),
		MemSize:          c.cfg.LaunchMemSize,
		DiskSpace:        c.cfg.LaunchDiskSpace,
		RequestCores:     reqCores,
		RequestMemSize:   c.cfg.LaunchRequestMemSize,
		RequestDiskSpace: c.cfg.LaunchRequestDiskSpace,
		NodeSelector:     c.cfg.LaunchNodeSelector,
		Policy:           c.cfg.LaunchPolicy,
	})
	if err != nil {
		return fmt.Errorf("error while launching instance: %w", err)
	}

	name := reply.GetInstanceName()
	if name == "" {
		name = c.cfg.LaunchInstanceName
	}
	if node := reply.GetNodeName(); node != "" {
		_, err = fmt.Fprintf(c.out, "instance %s launched on node %s\n", name, node)
		return err
	}
	_, err = fmt.Fprintf(c.out, "instance %s launched\n", name)
	return err
}

func (c *client) countSelectedActions() int {
	count := 0
	for _, flagVal := range []bool{c.cfg.Instances, c.cfg.Nodes, c.cfg.Shell, c.cfg.Launch, c.cfg.Info} {
		if flagVal {
			count++
		}
	}
	return count
}

func (c *client) Execute(ctx context.Context) error {
	actions := c.countSelectedActions()
	if actions == 0 {
		return fmt.Errorf("no client action specified (use -nodes, -instances, -info, -shell, or -launch)")
	}
	if actions > 1 {
		return fmt.Errorf("multiple client actions specified; choose only one")
	}

	log.Printf("api server addr: %s", c.cfg.APIServerAddr)

	apiClient, err := api.NewClient(c.cfg.APIServerAddr, c.cfg.SecurityConfig())
	if err != nil {
		return fmt.Errorf("error while creating api client: %w", err)
	}
	c.apiClient = apiClient

	switch {
	case c.cfg.Instances:
		err = c.instances(ctx)
	case c.cfg.Nodes:
		err = c.nodes(ctx)
	case c.cfg.Shell:
		err = c.shell(ctx)
	case c.cfg.Launch:
		err = c.launch(ctx)
	case c.cfg.Info:
		err = c.info(ctx)
	}

	if c.doneCh != nil {
		select {
		case c.doneCh <- struct{}{}:
		default:
		}
	}

	return err
}

func (c *client) GracefulShutdown() error {
	if c.apiClient == nil {
		return nil
	}
	return c.apiClient.Close()
}

func NewClient(cfg *config.Config, doneCh chan struct{}) Role {
	return NewClientWithWriter(cfg, doneCh, os.Stdout)
}

func NewClientWithWriter(cfg *config.Config, doneCh chan struct{}, out io.Writer) Role {
	if out == nil {
		out = os.Stdout
	}
	return &client{
		cfg:    cfg,
		doneCh: doneCh,
		out:    out,
	}
}
