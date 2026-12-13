package agent

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/erayarslan/multiverse/internal/multipass"
	agentpb "github.com/erayarslan/multiverse/proto/agent"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"
	"google.golang.org/protobuf/proto"
)

const (
	defaultSyncInterval = 10 * time.Second
	listTimeout         = 10 * time.Second
	minListTimeout      = 2 * time.Second
)

// Snapshot is an immutable point-in-time copy of worker instances, labels, and host resources.
type Snapshot struct {
	Resource      *agentpb.Resource
	Labels        map[string]string
	Instances     []*agentpb.Instance
	Unschedulable bool
}

type ResourceCollector func() (*agentpb.Resource, error)

type StateOptions struct {
	Labels            map[string]string
	ResourceCollector ResourceCollector
	Interval          time.Duration
	ReserveMemBytes   uint64
	ReserveDiskBytes  uint64
	ReserveCPU        int32
	Unschedulable     bool
}

type state struct {
	multipassClient multipass.Client
	opts            StateOptions
	stateChan       chan Snapshot
	resource        *agentpb.Resource
	instances       []*agentpb.Instance
	stateMu         sync.RWMutex
}

type State interface {
	Listen() <-chan Snapshot
	GetState() Snapshot
	Run(ctx context.Context)
}

func cloneLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneSnapshot(res *agentpb.Resource, instances []*agentpb.Instance, labels map[string]string, unschedulable bool) Snapshot {
	var resCopy *agentpb.Resource
	if res != nil {
		resCopy = proto.Clone(res).(*agentpb.Resource)
	}
	instCopy := make([]*agentpb.Instance, len(instances))
	for i, inst := range instances {
		if inst != nil {
			instCopy[i] = proto.Clone(inst).(*agentpb.Instance)
		}
	}
	return Snapshot{
		Resource:      resCopy,
		Instances:     instCopy,
		Labels:        cloneLabels(labels),
		Unschedulable: unschedulable,
	}
}

func (s *state) GetState() Snapshot {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return cloneSnapshot(s.resource, s.instances, s.opts.Labels, s.opts.Unschedulable)
}

// IsActiveInstanceState reports whether a Multipass VM state holds live CPU & memory.
func IsActiveInstanceState(st string) bool {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "running", "starting", "restarting", "delayed shutdown", "suspending":
		return true
	default:
		return false
	}
}

// IsDiskAllocatedState reports whether a Multipass VM state still occupies disk capacity.
func IsDiskAllocatedState(st string) bool {
	return !strings.EqualFold(strings.TrimSpace(st), "deleted")
}

// SumAllocatedResources sums CPU, memory, and disk allocated across instances.
func SumAllocatedResources(instances []*agentpb.Instance) (cpuCores int32, memBytes, diskBytes uint64) {
	for _, inst := range instances {
		if inst == nil {
			continue
		}
		if IsActiveInstanceState(inst.GetState()) {
			if inst.GetCpuCores() > 0 {
				cpuCores += inst.GetCpuCores()
			}
			memBytes += inst.GetMemoryBytes()
		}
		if IsDiskAllocatedState(inst.GetState()) {
			diskBytes += inst.GetDiskBytes()
		}
	}
	return cpuCores, memBytes, diskBytes
}

func (s *state) fetchInstances(ctx context.Context, prevSpecs map[string]multipass.InstanceSpecs) ([]*agentpb.Instance, error) {
	timeout := listTimeout
	if s.opts.Interval < timeout && s.opts.Interval > 0 {
		timeout = s.opts.Interval
	}
	if timeout < minListTimeout {
		timeout = minListTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := s.multipassClient.List(callCtx)
	if err != nil {
		return nil, err
	}

	instances := make([]*agentpb.Instance, 0, len(res))
	for _, instance := range res {
		inst := &agentpb.Instance{
			Name:  instance.Name,
			State: instance.State,
			Ipv4:  append([]string(nil), instance.Ipv4...),
			Image: instance.Image,
		}
		if IsDiskAllocatedState(instance.State) {
			// Query static VM specs via Multipass Get RPC (no SSH probes; works for both running and stopped VMs).
			specs, specErr := s.multipassClient.InstanceSpecs(callCtx, instance.Name)
			if specErr == nil {
				inst.CpuCores = specs.CPUCores
				inst.MemoryBytes = specs.MemoryBytes
				inst.DiskBytes = specs.DiskBytes
			} else {
				if ctx.Err() == nil {
					log.Printf("error while getting specs for instance %s: %v", instance.Name, specErr)
				}
				if prev, ok := prevSpecs[instance.Name]; ok {
					inst.CpuCores = prev.CPUCores
					inst.MemoryBytes = prev.MemoryBytes
					inst.DiskBytes = prev.DiskBytes
				}
			}
		}
		instances = append(instances, inst)
	}
	return instances, nil
}

func defaultDiskPath() string {
	if runtime.GOOS == "windows" {
		if drive := os.Getenv("SystemDrive"); drive != "" {
			return drive + `\`
		}
		return `C:\`
	}
	return "/"
}

func collectHostResources() (*agentpb.Resource, error) {
	virtualMemoryStat, err := mem.VirtualMemory()
	if err != nil {
		return nil, fmt.Errorf("virtual memory: %w", err)
	}

	logicalCores, err := cpu.Counts(true)
	if err != nil || logicalCores <= 0 {
		logicalCores = runtime.NumCPU()
	}
	if logicalCores <= 0 {
		logicalCores = 1
	}

	var cpuPct float64
	if percents, pErr := cpu.Percent(0, false); pErr == nil && len(percents) > 0 {
		cpuPct = percents[0]
		if cpuPct < 0 {
			cpuPct = 0
		}
		if cpuPct > 100 {
			cpuPct = 100
		}
	}

	totalCores := int32(logicalCores)
	usedCores := int32(math.Round(float64(totalCores) * cpuPct / 100))
	availableCores := totalCores - usedCores
	if availableCores < 0 {
		availableCores = 0
	}

	diskUsage, err := disk.Usage(defaultDiskPath())
	if err != nil {
		return nil, fmt.Errorf("disk usage: %w", err)
	}

	return &agentpb.Resource{
		Cpu: &agentpb.CPU{
			Total:     totalCores,
			Available: availableCores,
		},
		Memory: &agentpb.Memory{
			Total:     virtualMemoryStat.Total,
			Available: virtualMemoryStat.Available,
		},
		Disk: &agentpb.Disk{
			Total:     diskUsage.Total,
			Available: diskUsage.Free,
		},
	}, nil
}

func (s *state) applyAllocationsAndReserves(res *agentpb.Resource, instances []*agentpb.Instance) *agentpb.Resource {
	if res == nil {
		return nil
	}
	resCopy := proto.Clone(res).(*agentpb.Resource)
	allocCPU, allocMem, allocDisk := SumAllocatedResources(instances)

	if resCopy.Cpu == nil {
		resCopy.Cpu = &agentpb.CPU{}
	}
	if s.opts.ReserveCPU > 0 {
		resCopy.Cpu.Reserved = s.opts.ReserveCPU
	}
	resCopy.Cpu.Allocated = allocCPU

	if resCopy.Memory == nil {
		resCopy.Memory = &agentpb.Memory{}
	}
	if s.opts.ReserveMemBytes > 0 {
		resCopy.Memory.Reserved = s.opts.ReserveMemBytes
	}
	resCopy.Memory.Allocated = allocMem

	if resCopy.Disk == nil {
		resCopy.Disk = &agentpb.Disk{}
	}
	if s.opts.ReserveDiskBytes > 0 {
		resCopy.Disk.Reserved = s.opts.ReserveDiskBytes
	}
	resCopy.Disk.Allocated = allocDisk

	return resCopy
}

func (s *state) pollOnce(ctx context.Context) {
	s.stateMu.RLock()
	prevSpecs := make(map[string]multipass.InstanceSpecs, len(s.instances))
	for _, inst := range s.instances {
		if inst != nil && (inst.GetCpuCores() > 0 || inst.GetMemoryBytes() > 0 || inst.GetDiskBytes() > 0) {
			prevSpecs[inst.GetName()] = multipass.InstanceSpecs{
				CPUCores:    inst.GetCpuCores(),
				MemoryBytes: inst.GetMemoryBytes(),
				DiskBytes:   inst.GetDiskBytes(),
			}
		}
	}
	s.stateMu.RUnlock()

	instances, instErr := s.fetchInstances(ctx, prevSpecs)
	if instErr != nil && ctx.Err() == nil {
		log.Printf("error while listing multipass: %v", instErr)
	}

	resource, resErr := s.opts.ResourceCollector()
	if resErr != nil {
		log.Printf("error while getting host resources: %v", resErr)
	}

	s.stateMu.Lock()
	if instErr == nil {
		s.instances = instances
	}
	if resErr == nil && resource != nil {
		s.resource = s.applyAllocationsAndReserves(resource, s.instances)
	} else if instErr == nil && s.resource != nil {
		s.resource = s.applyAllocationsAndReserves(s.resource, s.instances)
	}
	snap := cloneSnapshot(s.resource, s.instances, s.opts.Labels, s.opts.Unschedulable)
	s.stateMu.Unlock()

	// Publish latest snapshot without blocking if consumer is slow; drop any stale queued snapshot.
	select {
	case <-s.stateChan:
	default:
	}
	select {
	case s.stateChan <- snap:
	case <-ctx.Done():
	}
}

func (s *state) Run(ctx context.Context) {
	defer close(s.stateChan)

	s.pollOnce(ctx)

	ticker := time.NewTicker(s.opts.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pollOnce(ctx)
		}
	}
}

func (s *state) Listen() <-chan Snapshot {
	return s.stateChan
}

func NewState(multipassClient multipass.Client, interval time.Duration) State {
	return NewStateWithOptions(multipassClient, StateOptions{Interval: interval})
}

func NewStateWithCollector(
	multipassClient multipass.Client,
	interval time.Duration,
	collector ResourceCollector,
) State {
	return NewStateWithOptions(multipassClient, StateOptions{
		Interval:          interval,
		ResourceCollector: collector,
	})
}

func NewStateWithOptions(multipassClient multipass.Client, opts StateOptions) State {
	if opts.Interval <= 0 {
		opts.Interval = defaultSyncInterval
	}
	if opts.ResourceCollector == nil {
		opts.ResourceCollector = collectHostResources
	}
	opts.Labels = cloneLabels(opts.Labels)
	return &state{
		multipassClient: multipassClient,
		opts:            opts,
		stateChan:       make(chan Snapshot, 1),
	}
}
