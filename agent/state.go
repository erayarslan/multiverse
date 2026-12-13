package agent

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/erayarslan/multiverse/multipass"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"
	"google.golang.org/protobuf/proto"
)

const (
	defaultSyncInterval = 10 * time.Second
	listTimeout         = 10 * time.Second
)

// Snapshot is an immutable point-in-time copy of worker instances and host resources.
type Snapshot struct {
	Resource  *Resource
	Instances []*Instance
}

type ResourceCollector func() (*Resource, error)

type state struct {
	multipassClient   multipass.Client
	resourceCollector ResourceCollector
	stateChan         chan Snapshot
	resource          *Resource
	instances         []*Instance
	interval          time.Duration
	stateMu           sync.RWMutex
}

type State interface {
	Listen() <-chan Snapshot
	GetState() Snapshot
	Run(ctx context.Context)
}

func cloneSnapshot(res *Resource, instances []*Instance) Snapshot {
	var resCopy *Resource
	if res != nil {
		resCopy = proto.Clone(res).(*Resource)
	}
	instCopy := make([]*Instance, len(instances))
	for i, inst := range instances {
		if inst != nil {
			instCopy[i] = proto.Clone(inst).(*Instance)
		}
	}
	return Snapshot{
		Resource:  resCopy,
		Instances: instCopy,
	}
}

func (s *state) GetState() Snapshot {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return cloneSnapshot(s.resource, s.instances)
}

func (s *state) fetchInstances(ctx context.Context) ([]*Instance, error) {
	timeout := listTimeout
	if s.interval < timeout && s.interval > 0 {
		timeout = s.interval
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := s.multipassClient.List(callCtx)
	if err != nil {
		return nil, err
	}

	instances := make([]*Instance, 0, len(res))
	for _, instance := range res {
		instances = append(instances, &Instance{
			Name:  instance.Name,
			State: instance.State,
			Ipv4:  append([]string(nil), instance.Ipv4...),
			Image: instance.Image,
		})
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

func collectHostResources() (*Resource, error) {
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

	return &Resource{
		Cpu: &CPU{
			Total:     totalCores,
			Available: availableCores,
		},
		Memory: &Memory{
			Total:     virtualMemoryStat.Total,
			Available: virtualMemoryStat.Available,
		},
		Disk: &Disk{
			Total:     diskUsage.Total,
			Available: diskUsage.Free,
		},
	}, nil
}

func (s *state) pollOnce(ctx context.Context) {
	instances, instErr := s.fetchInstances(ctx)
	if instErr != nil && ctx.Err() == nil {
		log.Printf("error while listing multipass: %v", instErr)
	}

	resource, resErr := s.resourceCollector()
	if resErr != nil {
		log.Printf("error while getting host resources: %v", resErr)
	}

	s.stateMu.Lock()
	if instErr == nil {
		s.instances = instances
	}
	if resErr == nil && resource != nil {
		s.resource = resource
	}
	snap := cloneSnapshot(s.resource, s.instances)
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

	ticker := time.NewTicker(s.interval)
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
	return NewStateWithCollector(multipassClient, interval, collectHostResources)
}

func NewStateWithCollector(
	multipassClient multipass.Client,
	interval time.Duration,
	collector ResourceCollector,
) State {
	if interval <= 0 {
		interval = defaultSyncInterval
	}
	if collector == nil {
		collector = collectHostResources
	}
	return &state{
		multipassClient:   multipassClient,
		resourceCollector: collector,
		stateChan:         make(chan Snapshot, 1),
		interval:          interval,
	}
}
