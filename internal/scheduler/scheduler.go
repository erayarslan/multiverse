package scheduler

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/erayarslan/multiverse/internal/agent"
	"github.com/erayarslan/multiverse/internal/cluster"
	"github.com/erayarslan/multiverse/internal/units"
	agentpb "github.com/erayarslan/multiverse/proto/agent"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type Policy string

const (
	PolicySpread  Policy = "spread"
	PolicyBinPack Policy = "binpack"

	defaultConfirmHoldTTL = 30 * time.Second
	scoreEpsilon          = 1e-9
)

type Config struct {
	DefaultPolicy  Policy
	CPUOvercommit  float64
	MemOvercommit  float64
	DiskOvercommit float64
	ConfirmHoldTTL time.Duration
}

type Reservation struct {
	Worker       *cluster.WorkerInfo
	ID           string
	InstanceName string
	NodeUUID     string
	NodeName     string
	CPU          int32
	Memory       uint64
	Disk         uint64
}

type reservationRecord struct {
	expiresAt    time.Time
	id           string
	nodeUUID     string
	nodeName     string
	instanceName string
	cpu          int32
	memory       uint64
	disk         uint64
	confirmed    bool
}

type parsedDemand struct {
	policy     Policy
	limitCores int32
	reqCores   int32
	limitMem   uint64
	reqMem     uint64
	limitDisk  uint64
	reqDisk    uint64
}

type nodeCapacity struct {
	allocCPU  int32
	freeCPU   int32
	allocMem  uint64
	freeMem   uint64
	allocDisk uint64
	freeDisk  uint64
}

type Scheduler struct {
	cfg          Config
	reservations map[string]*reservationRecord
	now          func() time.Time
	mu           sync.Mutex
}

func ParsePolicy(raw string) (Policy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(PolicySpread):
		return PolicySpread, nil
	case string(PolicyBinPack):
		return PolicyBinPack, nil
	default:
		return "", fmt.Errorf("invalid scheduling policy %q (expected %q or %q)", raw, PolicySpread, PolicyBinPack)
	}
}

func New(cfg Config) (*Scheduler, error) {
	if cfg.DefaultPolicy == "" {
		cfg.DefaultPolicy = PolicySpread
	}
	if _, err := ParsePolicy(string(cfg.DefaultPolicy)); err != nil {
		return nil, err
	}
	if cfg.CPUOvercommit == 0 {
		cfg.CPUOvercommit = 1.0
	}
	if cfg.MemOvercommit == 0 {
		cfg.MemOvercommit = 1.0
	}
	if cfg.DiskOvercommit == 0 {
		cfg.DiskOvercommit = 1.0
	}
	if cfg.CPUOvercommit < 1.0 || math.IsNaN(cfg.CPUOvercommit) || math.IsInf(cfg.CPUOvercommit, 0) {
		return nil, fmt.Errorf("cpu-overcommit must be >= 1.0, got %v", cfg.CPUOvercommit)
	}
	if cfg.MemOvercommit < 1.0 || math.IsNaN(cfg.MemOvercommit) || math.IsInf(cfg.MemOvercommit, 0) {
		return nil, fmt.Errorf("mem-overcommit must be >= 1.0, got %v", cfg.MemOvercommit)
	}
	if cfg.DiskOvercommit < 1.0 || math.IsNaN(cfg.DiskOvercommit) || math.IsInf(cfg.DiskOvercommit, 0) {
		return nil, fmt.Errorf("disk-overcommit must be >= 1.0, got %v", cfg.DiskOvercommit)
	}
	if cfg.ConfirmHoldTTL <= 0 {
		cfg.ConfirmHoldTTL = defaultConfirmHoldTTL
	}
	return &Scheduler{
		cfg:          cfg,
		reservations: make(map[string]*reservationRecord),
		now:          time.Now,
	}, nil
}

// AllocatedResources sums CPU, memory, and disk allocated to VMs on a worker.
func AllocatedResources(instances []*agentpb.Instance) (cpuCores int32, memBytes, diskBytes uint64) {
	return agent.SumAllocatedResources(instances)
}

func parseByteDemand(limitField, reqField, limitRaw, reqRaw string) (limit, req uint64, err error) {
	if limitRaw != "" {
		limit, err = units.ParseByteSize(limitRaw)
		if err != nil {
			return 0, 0, status.Errorf(codes.InvalidArgument, "invalid %s: %v", limitField, err)
		}
		if limit == 0 {
			return 0, 0, status.Errorf(codes.InvalidArgument, "%s must be greater than 0", limitField)
		}
	}
	if reqRaw == "" {
		return limit, limit, nil
	}
	req, err = units.ParseByteSize(reqRaw)
	if err != nil {
		return 0, 0, status.Errorf(codes.InvalidArgument, "invalid %s: %v", reqField, err)
	}
	if req == 0 {
		return 0, 0, status.Errorf(codes.InvalidArgument, "%s must be greater than 0", reqField)
	}
	if limit == 0 {
		return 0, 0, status.Errorf(codes.InvalidArgument, "%s requires %s limit to be set", reqField, limitField)
	}
	if req > limit {
		return 0, 0, status.Errorf(codes.InvalidArgument, "%s (%s) exceeds %s limit (%s)", reqField, reqRaw, limitField, limitRaw)
	}
	return limit, req, nil
}

func (s *Scheduler) parseDemand(req *commonpb.LaunchRequest) (parsedDemand, error) {
	var d parsedDemand
	var err error

	policyStr := req.GetPolicy()
	if policyStr == "" {
		d.policy = s.cfg.DefaultPolicy
	} else {
		d.policy, err = ParsePolicy(policyStr)
		if err != nil {
			return d, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	d.limitCores = req.GetNumCores()
	if d.limitCores < 0 {
		return d, status.Error(codes.InvalidArgument, "num_cores must be non-negative")
	}
	d.reqCores = req.GetRequestCores()
	if d.reqCores < 0 {
		return d, status.Error(codes.InvalidArgument, "request_cores must be non-negative")
	}
	if d.reqCores == 0 {
		d.reqCores = d.limitCores
	} else if d.limitCores == 0 {
		return d, status.Error(codes.InvalidArgument, "request_cores requires num_cores limit to be set")
	}
	if d.limitCores > 0 && d.reqCores > d.limitCores {
		return d, status.Errorf(codes.InvalidArgument, "request_cores (%d) exceeds num_cores limit (%d)", d.reqCores, d.limitCores)
	}

	d.limitMem, d.reqMem, err = parseByteDemand("mem_size", "request_mem_size", req.GetMemSize(), req.GetRequestMemSize())
	if err != nil {
		return d, err
	}

	d.limitDisk, d.reqDisk, err = parseByteDemand("disk_space", "request_disk_space", req.GetDiskSpace(), req.GetRequestDiskSpace())
	if err != nil {
		return d, err
	}

	return d, nil
}

func saturatingSub(a, b uint64) uint64 {
	if b >= a {
		return 0
	}
	return a - b
}

func saturatingSub32(a, b int32) int32 {
	if b >= a {
		return 0
	}
	return a - b
}

func scaleUint64(v uint64, factor float64) uint64 {
	scaled := math.Floor(float64(v) * factor)
	if scaled >= float64(math.MaxUint64) {
		return math.MaxUint64
	}
	if scaled <= 0 {
		return 0
	}
	return uint64(scaled)
}

func scaleInt32(v int32, factor float64) int32 {
	scaled := math.Floor(float64(v) * factor)
	if scaled >= float64(math.MaxInt32) {
		return math.MaxInt32
	}
	if scaled <= 0 {
		return 0
	}
	return int32(scaled)
}

func findWorkerInstance(w *cluster.WorkerInfo, name string) *agentpb.Instance {
	if name == "" {
		return nil
	}
	for _, inst := range w.State.GetInstances() {
		if inst.GetName() == name {
			return inst
		}
	}
	return nil
}

func workerHasInstance(w *cluster.WorkerInfo, name string) bool {
	return findWorkerInstance(w, name) != nil
}

func matchesSelector(labels, selector map[string]string) bool {
	for k, want := range selector {
		if got, ok := labels[k]; !ok || got != want {
			return false
		}
	}
	return true
}

func (s *Scheduler) pruneReservationsLocked(workers []*cluster.WorkerInfo) {
	now := s.now()
	byUUID := make(map[string]*cluster.WorkerInfo, len(workers))
	for _, w := range workers {
		byUUID[w.UUID] = w
	}

	for id, rec := range s.reservations {
		w, ok := byUUID[rec.nodeUUID]
		if !ok {
			delete(s.reservations, id)
			continue
		}
		if rec.confirmed {
			if !rec.expiresAt.IsZero() && now.After(rec.expiresAt) {
				delete(s.reservations, id)
				continue
			}
			if rec.instanceName != "" && workerHasInstance(w, rec.instanceName) {
				delete(s.reservations, id)
				continue
			}
		}
	}
}

func (s *Scheduler) pendingForNodeLocked(w *cluster.WorkerInfo) (cpu int32, mem, disk uint64) {
	for _, rec := range s.reservations {
		if rec.nodeUUID != w.UUID {
			continue
		}
		recCPU, recMem, recDisk := rec.cpu, rec.memory, rec.disk
		if synced := findWorkerInstance(w, rec.instanceName); synced != nil {
			if agent.IsActiveInstanceState(synced.GetState()) {
				if synced.GetCpuCores() > 0 {
					recCPU = saturatingSub32(recCPU, synced.GetCpuCores())
				}
				recMem = saturatingSub(recMem, synced.GetMemoryBytes())
			}
			if agent.IsDiskAllocatedState(synced.GetState()) {
				recDisk = saturatingSub(recDisk, synced.GetDiskBytes())
			}
		}
		cpu += recCPU
		mem += recMem
		disk += recDisk
	}
	return cpu, mem, disk
}

func (s *Scheduler) hasPendingInstanceLocked(nodeUUID, name string) bool {
	if name == "" {
		return false
	}
	for _, rec := range s.reservations {
		if rec.nodeUUID == nodeUUID && rec.instanceName == name {
			return true
		}
	}
	return false
}

func (s *Scheduler) computeNodeCapacityLocked(w *cluster.WorkerInfo) nodeCapacity {
	res := w.State.GetResource()
	if res == nil {
		return nodeCapacity{}
	}

	instCPU, instMem, instDisk := AllocatedResources(w.State.GetInstances())
	allocCPUUsed := instCPU
	if res.GetCpu().GetAllocated() > allocCPUUsed {
		allocCPUUsed = res.GetCpu().GetAllocated()
	}
	allocMemUsed := instMem
	if res.GetMemory().GetAllocated() > allocMemUsed {
		allocMemUsed = res.GetMemory().GetAllocated()
	}
	allocDiskUsed := instDisk
	if res.GetDisk().GetAllocated() > allocDiskUsed {
		allocDiskUsed = res.GetDisk().GetAllocated()
	}

	pendCPU, pendMem, pendDisk := s.pendingForNodeLocked(w)

	var capInfo nodeCapacity

	// CPU: Kubernetes-style allocatable minus allocated & pending (immune to transient host CPU spikes).
	if total := res.GetCpu().GetTotal(); total > 0 {
		base := saturatingSub32(total, res.GetCpu().GetReserved())
		capInfo.allocCPU = scaleInt32(base, s.cfg.CPUOvercommit)
		capInfo.freeCPU = saturatingSub32(saturatingSub32(capInfo.allocCPU, allocCPUUsed), pendCPU)
	} else {
		capInfo.allocCPU = res.GetCpu().GetAvailable()
		capInfo.freeCPU = saturatingSub32(capInfo.allocCPU, pendCPU)
	}

	// Memory: allocatable minus allocated & pending; when overcommit == 1.0 also bounded by OS available minus pending.
	if total := res.GetMemory().GetTotal(); total > 0 {
		base := saturatingSub(total, res.GetMemory().GetReserved())
		capInfo.allocMem = scaleUint64(base, s.cfg.MemOvercommit)
		capInfo.freeMem = saturatingSub(saturatingSub(capInfo.allocMem, allocMemUsed), pendMem)
		if s.cfg.MemOvercommit <= 1.0 {
			osFree := saturatingSub(res.GetMemory().GetAvailable(), pendMem)
			if osFree < capInfo.freeMem {
				capInfo.freeMem = osFree
			}
		}
	} else {
		capInfo.allocMem = res.GetMemory().GetAvailable()
		capInfo.freeMem = saturatingSub(capInfo.allocMem, pendMem)
	}

	// Disk: allocatable minus allocated & pending; when overcommit == 1.0 also bounded by OS free disk minus pending.
	if total := res.GetDisk().GetTotal(); total > 0 {
		base := saturatingSub(total, res.GetDisk().GetReserved())
		capInfo.allocDisk = scaleUint64(base, s.cfg.DiskOvercommit)
		capInfo.freeDisk = saturatingSub(saturatingSub(capInfo.allocDisk, allocDiskUsed), pendDisk)
		if s.cfg.DiskOvercommit <= 1.0 {
			osFree := saturatingSub(res.GetDisk().GetAvailable(), pendDisk)
			if osFree < capInfo.freeDisk {
				capInfo.freeDisk = osFree
			}
		}
	} else {
		capInfo.allocDisk = res.GetDisk().GetAvailable()
		capInfo.freeDisk = saturatingSub(capInfo.allocDisk, pendDisk)
	}

	return capInfo
}

func checkNodeFit(c nodeCapacity, d parsedDemand) string {
	// VM limits cannot exceed the host's allocatable capacity.
	if d.limitCores > 0 && d.limitCores > c.allocCPU {
		return "cpu limit exceeds node allocatable"
	}
	if d.limitMem > 0 && d.limitMem > c.allocMem {
		return "memory limit exceeds node allocatable"
	}
	if d.limitDisk > 0 && d.limitDisk > c.allocDisk {
		return "disk limit exceeds node allocatable"
	}

	// VM requests must fit within currently free schedulable capacity.
	if d.reqCores > 0 && d.reqCores > c.freeCPU {
		return "insufficient cpu"
	}
	if d.reqMem > 0 && d.reqMem > c.freeMem {
		return "insufficient memory"
	}
	if d.reqDisk > 0 && d.reqDisk > c.freeDisk {
		return "insufficient disk"
	}
	return ""
}

func scoreNode(c nodeCapacity, d parsedDemand) float64 {
	var sum float64
	var dims int

	if c.allocCPU > 0 {
		rem := saturatingSub32(c.freeCPU, d.reqCores)
		sum += float64(rem) / float64(c.allocCPU)
		dims++
	}
	if c.allocMem > 0 {
		rem := saturatingSub(c.freeMem, d.reqMem)
		sum += float64(rem) / float64(c.allocMem)
		dims++
	}
	if c.allocDisk > 0 {
		rem := saturatingSub(c.freeDisk, d.reqDisk)
		sum += float64(rem) / float64(c.allocDisk)
		dims++
	}
	if dims == 0 {
		return 0
	}
	return sum / float64(dims)
}

// Reserve atomically selects the best eligible worker for req and reserves its requested resources.
// Call Confirm on successful Launch or Release on failure.
func (s *Scheduler) Reserve(workers []*cluster.WorkerInfo, req *commonpb.LaunchRequest) (*Reservation, error) {
	demand, err := s.parseDemand(req)
	if err != nil {
		return nil, err
	}

	if len(workers) == 0 {
		return nil, status.Error(codes.Unavailable, "no synced workers available")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.pruneReservationsLocked(workers)

	targetNode := req.GetNodeName()
	candidates := make([]*cluster.WorkerInfo, 0, len(workers))
	for _, w := range workers {
		if targetNode != "" && w.NodeName != targetNode {
			continue
		}
		if workerHasInstance(w, req.GetInstanceName()) || s.hasPendingInstanceLocked(w.UUID, req.GetInstanceName()) {
			return nil, status.Errorf(
				codes.AlreadyExists,
				"instance %q already exists or is launching on node %q",
				req.GetInstanceName(),
				w.NodeName,
			)
		}
		candidates = append(candidates, w)
	}

	if len(candidates) == 0 {
		return nil, status.Errorf(codes.NotFound, "worker node %q not found", targetNode)
	}

	type scoredCandidate struct {
		worker *cluster.WorkerInfo
		cap    nodeCapacity
		score  float64
	}

	eligible := make([]scoredCandidate, 0, len(candidates))
	reasons := make(map[string]int)

	for _, w := range candidates {
		if w.State.GetUnschedulable() {
			reasons["unschedulable"]++
			continue
		}
		if len(req.GetNodeSelector()) > 0 && !matchesSelector(w.State.GetLabels(), req.GetNodeSelector()) {
			reasons["node selector mismatch"]++
			continue
		}
		capInfo := s.computeNodeCapacityLocked(w)
		if failReason := checkNodeFit(capInfo, demand); failReason != "" {
			reasons[failReason]++
			continue
		}
		eligible = append(eligible, scoredCandidate{
			worker: w,
			cap:    capInfo,
			score:  scoreNode(capInfo, demand),
		})
	}

	if len(eligible) == 0 {
		return nil, status.Errorf(
			codes.ResourceExhausted,
			"0/%d workers eligible: %s",
			len(candidates),
			formatReasons(reasons),
		)
	}

	sort.Slice(eligible, func(i, j int) bool {
		diff := eligible[i].score - eligible[j].score
		if math.Abs(diff) > scoreEpsilon {
			if demand.policy == PolicyBinPack {
				return eligible[i].score < eligible[j].score
			}
			return eligible[i].score > eligible[j].score
		}
		if eligible[i].cap.freeMem != eligible[j].cap.freeMem {
			if demand.policy == PolicyBinPack {
				return eligible[i].cap.freeMem < eligible[j].cap.freeMem
			}
			return eligible[i].cap.freeMem > eligible[j].cap.freeMem
		}
		if eligible[i].worker.NodeName != eligible[j].worker.NodeName {
			return eligible[i].worker.NodeName < eligible[j].worker.NodeName
		}
		return eligible[i].worker.UUID < eligible[j].worker.UUID
	})

	selected := eligible[0].worker
	resID := uuid.Must(uuid.NewRandom()).String()
	s.reservations[resID] = &reservationRecord{
		id:           resID,
		nodeUUID:     selected.UUID,
		nodeName:     selected.NodeName,
		instanceName: req.GetInstanceName(),
		cpu:          demand.reqCores,
		memory:       demand.reqMem,
		disk:         demand.reqDisk,
	}

	return &Reservation{
		ID:           resID,
		Worker:       selected,
		InstanceName: req.GetInstanceName(),
		NodeUUID:     selected.UUID,
		NodeName:     selected.NodeName,
		CPU:          demand.reqCores,
		Memory:       demand.reqMem,
		Disk:         demand.reqDisk,
	}, nil
}

// Confirm retains a succeeded launch reservation until the worker's next state sync includes instanceName (or TTL expires).
func (s *Scheduler) Confirm(reservationID, instanceName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.reservations[reservationID]
	if !ok {
		return
	}
	if instanceName != "" {
		rec.instanceName = instanceName
	}
	rec.confirmed = true
	rec.expiresAt = s.now().Add(s.cfg.ConfirmHoldTTL)
}

// Release immediately removes a reservation (e.g., when Launch fails).
func (s *Scheduler) Release(reservationID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.reservations, reservationID)
}

func formatReasons(reasons map[string]int) string {
	keys := make([]string, 0, len(reasons))
	for k := range reasons {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d %s", reasons[k], k))
	}
	return strings.Join(parts, ", ")
}
