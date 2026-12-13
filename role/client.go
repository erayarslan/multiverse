package role

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/erayarslan/multiverse/api"
	"github.com/erayarslan/multiverse/common"
	"github.com/erayarslan/multiverse/config"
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

func (c *client) nodes(ctx context.Context) error {
	getNodesReply, err := c.apiClient.Nodes(ctx)
	if err != nil {
		return fmt.Errorf("error while listing nodes: %w", err)
	}

	w := tabwriter.NewWriter(c.out, 10, 1, 5, ' ', 0)
	fs := "%s\t%s\t%s\t%s\t%s\t%s\n"
	if _, err = fmt.Fprintf(w, fs, "Node Name", "IPv4", "Cpu", "Mem", "Disk", "Last Sync"); err != nil {
		return err
	}
	for _, n := range getNodesReply.GetNodes() {
		ipv4 := "-"
		if addrs := n.GetIpv4(); len(addrs) > 0 {
			ipv4 = strings.Join(addrs, ", ")
		}

		cpuStr, memStr, diskStr := "-", "-", "-"
		if res := n.GetResource(); res != nil {
			if res.GetCpu() != nil {
				cpuStr = fmt.Sprintf("%d", res.GetCpu().GetAvailable())
			}
			if res.GetMemory() != nil {
				memStr = common.FormatBytesGiB(res.GetMemory().GetAvailable())
			}
			if res.GetDisk() != nil {
				diskStr = common.FormatBytesGiB(res.GetDisk().GetAvailable())
			}
		}

		lastSync := "-"
		if ts := n.GetLastSync(); ts != nil {
			lastSync = ts.AsTime().UTC().Format("2006-01-02 15:04:05 MST")
		}

		if _, err = fmt.Fprintf(w, fs, n.GetName(), ipv4, cpuStr, memStr, diskStr, lastSync); err != nil {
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
		return fmt.Sprintf("%s out of %s", common.FormatBytesGiB(usage), common.FormatBytesGiB(total))
	case totalErr == nil:
		return fmt.Sprintf("- out of %s", common.FormatBytesGiB(total))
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
	if err != nil || v < 0 {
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

	reply, err := c.apiClient.Launch(ctx, &common.LaunchRequest{
		InstanceName: c.cfg.LaunchInstanceName,
		Image:        c.cfg.LaunchImage,
		NodeName:     c.cfg.LaunchNodeName,
		NumCores:     int32(numCores),
		MemSize:      c.cfg.LaunchMemSize,
		DiskSpace:    c.cfg.LaunchDiskSpace,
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
