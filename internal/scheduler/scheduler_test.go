package scheduler

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erayarslan/multiverse/internal/cluster"
	"github.com/erayarslan/multiverse/internal/units"
	agentpb "github.com/erayarslan/multiverse/proto/agent"
	clusterpb "github.com/erayarslan/multiverse/proto/cluster"
	commonpb "github.com/erayarslan/multiverse/proto/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func makeWorker(
	uuid, name string,
	totalCPU, availCPU, resCPU int32,
	totalMemGiB, availMemGiB, resMemGiB uint64,
	totalDiskGiB, availDiskGiB, resDiskGiB uint64,
	instances []*agentpb.Instance,
	labels map[string]string,
	unschedulable bool,
) *cluster.WorkerInfo {
	return &cluster.WorkerInfo{
		UUID:     uuid,
		NodeName: name,
		State: &clusterpb.State{
			Resource: &agentpb.Resource{
				Cpu:    &agentpb.CPU{Total: totalCPU, Available: availCPU, Reserved: resCPU},
				Memory: &agentpb.Memory{Total: totalMemGiB * units.GiB, Available: availMemGiB * units.GiB, Reserved: resMemGiB * units.GiB},
				Disk:   &agentpb.Disk{Total: totalDiskGiB * units.GiB, Available: availDiskGiB * units.GiB, Reserved: resDiskGiB * units.GiB},
			},
			Instances:     instances,
			Labels:        labels,
			Unschedulable: unschedulable,
		},
	}
}

func TestAllocatableAccountingAndIdleVMOvercommitPrevention(t *testing.T) {
	sched, err := New(Config{})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}

	// Host has 8 CPU (2 reserved -> 6 alloc), 16 GiB RAM (2 reserved -> 14 alloc), 100 GiB disk (10 reserved -> 90 alloc).
	// Existing VMs:
	// - vm-run: Running, 4 CPU, 10 GiB RAM, 40 GiB disk (OS lazily still reports 13 GiB free RAM & 0 free CPU spike!)
	// - vm-stop: Stopped, 4 CPU, 8 GiB RAM, 30 GiB disk (does NOT consume CPU/RAM, DOES consume 30 GiB disk!)
	// - vm-del: Deleted, 4 CPU, 8 GiB RAM, 50 GiB disk (consumes nothing!)
	// Effective free: CPU = 6-4 = 2, RAM = min(14-10, 13) = 4 GiB, Disk = 90-(40+30) = 20 GiB.
	w := makeWorker("u1", "node-1",
		8, 0, 2,
		16, 13, 2,
		100, 80, 10,
		[]*agentpb.Instance{
			{Name: "vm-run", State: "Running", CpuCores: 4, MemoryBytes: 10 * units.GiB, DiskBytes: 40 * units.GiB},
			{Name: "vm-stop", State: "Stopped", CpuCores: 4, MemoryBytes: 8 * units.GiB, DiskBytes: 30 * units.GiB},
			{Name: "vm-del", State: "Deleted", CpuCores: 4, MemoryBytes: 8 * units.GiB, DiskBytes: 50 * units.GiB},
		},
		nil,
		false,
	)

	// 1. Trying to allocate 6 GiB RAM fails even though OS lazily reports 13 GiB free (prevents silent overcommit!).
	_, err = sched.Reserve([]*cluster.WorkerInfo{w}, &commonpb.LaunchRequest{
		InstanceName: "too-much-ram",
		NumCores:     1,
		MemSize:      "6G",
		DiskSpace:    "5G",
	})
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "insufficient memory") {
		t.Fatalf("expected insufficient memory, got %v", err)
	}

	// 2. Trying to allocate 25 GiB disk fails because Stopped vm-stop still occupies 30 GiB (only 20 GiB free).
	_, err = sched.Reserve([]*cluster.WorkerInfo{w}, &commonpb.LaunchRequest{
		InstanceName: "too-much-disk",
		NumCores:     1,
		MemSize:      "2G",
		DiskSpace:    "25G",
	})
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "insufficient disk") {
		t.Fatalf("expected insufficient disk, got %v", err)
	}

	// 3. 2 CPU, 4 GiB RAM, 20 GiB disk succeeds EVEN THOUGH host OS Cpu.Available was 0 (transient spike)!
	res, err := sched.Reserve([]*cluster.WorkerInfo{w}, &commonpb.LaunchRequest{
		InstanceName: "exact-fit",
		NumCores:     2,
		MemSize:      "4G",
		DiskSpace:    "20G",
	})
	if err != nil {
		t.Fatalf("expected exact fit to succeed, got %v", err)
	}
	sched.Release(res.ID)

	// 4. Host non-VM memory pressure (OS available = 2 GiB with 0 VMs) is still respected when overcommit == 1.0.
	wHostBusy := makeWorker("u2", "node-busy",
		8, 8, 0,
		16, 2, 0,
		100, 90, 0,
		nil, nil, false,
	)
	if _, err := sched.Reserve([]*cluster.WorkerInfo{wHostBusy}, &commonpb.LaunchRequest{
		InstanceName: "oom-guard",
		NumCores:     1,
		MemSize:      "4G",
		DiskSpace:    "5G",
	}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected OOM guard rejection when OS free mem is 2G, got %v", err)
	}

	// 5. Completely exhausted OS disk or memory (Available == 0) must still clamp free to 0 (not bypass the guard).
	wDiskFull := makeWorker("u3", "node-disk-full",
		8, 8, 0,
		16, 16, 0,
		100, 0, 0,
		nil, nil, false,
	)
	if _, err := sched.Reserve([]*cluster.WorkerInfo{wDiskFull}, &commonpb.LaunchRequest{
		InstanceName: "disk-full-guard",
		NumCores:     1,
		MemSize:      "1G",
		DiskSpace:    "5G",
	}); status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "insufficient disk") {
		t.Fatalf("expected insufficient disk when OS free disk is 0, got %v", err)
	}
	wMemFull := makeWorker("u4", "node-mem-full",
		8, 8, 0,
		16, 0, 0,
		100, 100, 0,
		nil, nil, false,
	)
	if _, err := sched.Reserve([]*cluster.WorkerInfo{wMemFull}, &commonpb.LaunchRequest{
		InstanceName: "mem-full-guard",
		NumCores:     1,
		MemSize:      "1G",
		DiskSpace:    "5G",
	}); status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "insufficient memory") {
		t.Fatalf("expected insufficient memory when OS free mem is 0, got %v", err)
	}
}

func TestRequestsVsLimitsAndOvercommit(t *testing.T) {
	sched, err := New(Config{CPUOvercommit: 2.0})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}

	// 4 physical cores * 2.0 CPU overcommit = 8 allocatable vCPUs; 4 already allocated -> 4 free.
	// 8 GiB RAM, 4 allocated -> 4 free.
	w := makeWorker("u1", "node-1",
		4, 4, 0,
		8, 6, 0,
		50, 40, 0,
		[]*agentpb.Instance{
			{Name: "existing", State: "Running", CpuCores: 4, MemoryBytes: 4 * units.GiB, DiskBytes: 10 * units.GiB},
		},
		nil, false,
	)

	// Request > limit rejected with InvalidArgument.
	if _, err := sched.Reserve([]*cluster.WorkerInfo{w}, &commonpb.LaunchRequest{
		InstanceName: "bad-req",
		NumCores:     2,
		RequestCores: 4,
		MemSize:      "2G",
		DiskSpace:    "5G",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument when request > limit, got %v", err)
	}

	// Request set without corresponding limit, or explicit zero byte-size strings, rejected with InvalidArgument.
	for _, badReq := range []*commonpb.LaunchRequest{
		{InstanceName: "no-cpu-lim", RequestCores: 2},
		{InstanceName: "no-mem-lim", RequestMemSize: "2G"},
		{InstanceName: "no-disk-lim", RequestDiskSpace: "5G"},
		{InstanceName: "zero-mem-lim", NumCores: 1, MemSize: "0", DiskSpace: "5G"},
		{InstanceName: "zero-disk-lim", NumCores: 1, MemSize: "1G", DiskSpace: "0G"},
		{InstanceName: "zero-mem-req", NumCores: 1, MemSize: "2G", RequestMemSize: "0", DiskSpace: "5G"},
		{InstanceName: "zero-disk-req", NumCores: 1, MemSize: "2G", DiskSpace: "10G", RequestDiskSpace: "0G"},
	} {
		if _, err := sched.Reserve([]*cluster.WorkerInfo{w}, badReq); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument for %s, got %v", badReq.InstanceName, err)
		}
	}

	// Limit exceeding node allocatable rejected even if request fits.
	if _, err := sched.Reserve([]*cluster.WorkerInfo{w}, &commonpb.LaunchRequest{
		InstanceName:   "huge-limit",
		NumCores:       10, // > 8 allocatable
		RequestCores:   2,
		MemSize:        "2G",
		RequestMemSize: "1G",
		DiskSpace:      "5G",
	}); status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "cpu limit exceeds node allocatable") {
		t.Fatalf("expected cpu limit error, got %v", err)
	}

	// Burstable VM: limit = 6 cores / 6 GiB (<= 8 alloc), request = 2 cores / 2 GiB (<= 4 free) -> fits!
	res, err := sched.Reserve([]*cluster.WorkerInfo{w}, &commonpb.LaunchRequest{
		InstanceName:   "burstable-vm",
		NumCores:       6,
		RequestCores:   2,
		MemSize:        "6G",
		RequestMemSize: "2G",
		DiskSpace:      "10G",
	})
	if err != nil {
		t.Fatalf("expected burstable VM to schedule, got %v", err)
	}
	if res.CPU != 2 || res.Memory != 2*units.GiB {
		t.Fatalf("expected reservation to track request (2 CPU, 2GiB), got CPU=%d Mem=%d", res.CPU, res.Memory)
	}
}

func TestSpreadVsBinPackAndSelectorsAndCordon(t *testing.T) {
	sched, err := New(Config{DefaultPolicy: PolicySpread})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}

	// node-fuller: 8 CPU (4 used -> 4 free), 16G RAM (10G used -> 6G free), 100G disk (50G used -> 50G free)
	// node-emptier: 8 CPU (0 used -> 8 free), 16G RAM (0 used -> 16G free), 100G disk (0 used -> 100G free)
	// node-cordoned: huge capacity, but unschedulable!
	wFuller := makeWorker("u1", "node-fuller", 8, 8, 0, 16, 16, 0, 100, 100, 0,
		[]*agentpb.Instance{{Name: "a", State: "Running", CpuCores: 4, MemoryBytes: 10 * units.GiB, DiskBytes: 50 * units.GiB}},
		map[string]string{"disk": "nvme", "env": "prod"}, false)
	wEmptier := makeWorker("u2", "node-emptier", 8, 8, 0, 16, 16, 0, 100, 100, 0,
		nil, map[string]string{"disk": "nvme", "env": "staging"}, false)
	wCordoned := makeWorker("u3", "node-cordoned", 32, 32, 0, 64, 64, 0, 500, 500, 0,
		nil, map[string]string{"disk": "nvme", "env": "prod"}, true)

	workers := []*cluster.WorkerInfo{wFuller, wEmptier, wCordoned}

	// Spread picks node-emptier (ignoring cordoned huge node).
	resSpread, err := sched.Reserve(workers, &commonpb.LaunchRequest{
		InstanceName: "spread-vm",
		NumCores:     2,
		MemSize:      "2G",
		DiskSpace:    "10G",
	})
	if err != nil {
		t.Fatalf("spread reserve failed: %v", err)
	}
	if resSpread.NodeName != "node-emptier" {
		t.Fatalf("spread picked %q, want node-emptier", resSpread.NodeName)
	}
	sched.Release(resSpread.ID)

	// BinPack picks node-fuller (tightest fit among eligible nodes).
	resPack, err := sched.Reserve(workers, &commonpb.LaunchRequest{
		InstanceName: "pack-vm",
		NumCores:     2,
		MemSize:      "2G",
		DiskSpace:    "10G",
		Policy:       string(PolicyBinPack),
	})
	if err != nil {
		t.Fatalf("binpack reserve failed: %v", err)
	}
	if resPack.NodeName != "node-fuller" {
		t.Fatalf("binpack picked %q, want node-fuller", resPack.NodeName)
	}
	sched.Release(resPack.ID)

	// Node selector filters to env=prod -> only node-fuller is eligible (node-cordoned is unschedulable).
	resSel, err := sched.Reserve(workers, &commonpb.LaunchRequest{
		InstanceName: "prod-vm",
		NumCores:     2,
		MemSize:      "2G",
		DiskSpace:    "10G",
		NodeSelector: map[string]string{"disk": "nvme", "env": "prod"},
	})
	if err != nil {
		t.Fatalf("selector reserve failed: %v", err)
	}
	if resSel.NodeName != "node-fuller" {
		t.Fatalf("selector picked %q, want node-fuller", resSel.NodeName)
	}
	sched.Release(resSel.ID)

	// Unmatched selector reports diagnostic reason cleanly.
	_, err = sched.Reserve(workers, &commonpb.LaunchRequest{
		InstanceName: "gpu-vm",
		NumCores:     1,
		MemSize:      "1G",
		DiskSpace:    "5G",
		NodeSelector: map[string]string{"gpu": "rtx3090"},
	})
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "node selector mismatch") {
		t.Fatalf("expected node selector mismatch error, got %v", err)
	}
}

func TestAtomicReservationsAndConfirmSyncGapPruning(t *testing.T) {
	now := time.Now()
	sched, err := New(Config{ConfirmHoldTTL: 10 * time.Second})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	sched.now = func() time.Time { return now }

	// Two nodes, each only able to hold ONE 4-core / 4G VM.
	w1 := makeWorker("u1", "node-1", 4, 4, 0, 4, 4, 0, 20, 20, 0, nil, nil, false)
	w2 := makeWorker("u2", "node-2", 4, 4, 0, 4, 4, 0, 20, 20, 0, nil, nil, false)
	workers := []*cluster.WorkerInfo{w1, w2}

	// Concurrent launches cannot double-book the same node.
	var wg sync.WaitGroup
	chosen := make([]string, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := "vm-a"
			if idx == 1 {
				name = "vm-b"
			}
			res, rErr := sched.Reserve(workers, &commonpb.LaunchRequest{
				InstanceName: name,
				NumCores:     4,
				MemSize:      "4G",
				DiskSpace:    "10G",
			})
			errs[idx] = rErr
			if res != nil {
				chosen[idx] = res.NodeName
				sched.Confirm(res.ID, name)
			}
		}(i)
	}
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("expected both concurrent launches to reserve distinct nodes, errs=%v", errs)
	}
	if chosen[0] == chosen[1] {
		t.Fatalf("concurrent launches double-booked the same node %q", chosen[0])
	}

	// A 3rd launch BEFORE the next worker sync is blocked by the confirmed reservations!
	if _, err := sched.Reserve(workers, &commonpb.LaunchRequest{
		InstanceName: "vm-c",
		NumCores:     2,
		MemSize:      "2G",
		DiskSpace:    "5G",
	}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected 3rd launch to fail while confirmed reservations occupy both nodes, got %v", err)
	}

	// Duplicate instance name in flight rejected with AlreadyExists.
	if _, err := sched.Reserve(workers, &commonpb.LaunchRequest{
		InstanceName: "vm-a",
		NumCores:     1,
		MemSize:      "1G",
		DiskSpace:    "5G",
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("expected AlreadyExists for confirmed instance name during sync gap, got %v", err)
	}

	// Once node-1 syncs with the VM placed on it (using 2 cores / 2 GiB), the old 4-core confirmed reservation is pruned (no double-count!).
	syncedName := "vm-a"
	if chosen[1] == "node-1" {
		syncedName = "vm-b"
	}
	w1Synced := makeWorker("u1", "node-1", 4, 4, 0, 4, 4, 0, 20, 20, 0,
		[]*agentpb.Instance{{Name: syncedName, State: "Running", CpuCores: 2, MemoryBytes: 2 * units.GiB, DiskBytes: 5 * units.GiB}},
		nil, false)
	if res, err := sched.Reserve([]*cluster.WorkerInfo{w1Synced}, &commonpb.LaunchRequest{
		InstanceName: "vm-d",
		NumCores:     2,
		MemSize:      "2G",
		DiskSpace:    "5G",
	}); err != nil {
		t.Fatalf("expected confirmed reservation to be pruned once synced (no double counting), got %v", err)
	} else {
		sched.Release(res.ID)
	}
}

func TestUnconfirmedInFlightReservationNoDoubleCountOnMidLaunchSync(t *testing.T) {
	sched, err := New(Config{})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}

	// 8 CPU / 16 GiB RAM / 100 GiB disk worker.
	wInitial := makeWorker("u1", "node-1", 8, 8, 0, 16, 16, 0, 100, 100, 0, nil, nil, false)
	res1, err := sched.Reserve([]*cluster.WorkerInfo{wInitial}, &commonpb.LaunchRequest{
		InstanceName: "vm-booting",
		NumCores:     4,
		MemSize:      "8G",
		DiskSpace:    "40G",
	})
	if err != nil {
		t.Fatalf("first reserve failed: %v", err)
	}
	defer sched.Release(res1.ID)

	// Mid-launch (before Confirm), worker syncs vm-booting in Starting state with allocated specs.
	wMidLaunch := makeWorker("u1", "node-1", 8, 8, 0, 16, 12, 0, 100, 90, 0,
		[]*agentpb.Instance{{
			Name:        "vm-booting",
			State:       "Starting",
			CpuCores:    4,
			MemoryBytes: 8 * units.GiB,
			DiskBytes:   40 * units.GiB,
		}},
		nil, false)

	// Remaining 4 CPU / 8 GiB / 60 GiB must be available without double-counting vm-booting.
	res2, err := sched.Reserve([]*cluster.WorkerInfo{wMidLaunch}, &commonpb.LaunchRequest{
		InstanceName: "vm-second",
		NumCores:     4,
		MemSize:      "8G",
		DiskSpace:    "40G",
	})
	if err != nil {
		t.Fatalf("expected second VM to fit without mid-launch double-counting, got %v", err)
	}
	sched.Release(res2.ID)

	// A 3rd VM exceeding remaining capacity is still rejected.
	if _, err := sched.Reserve([]*cluster.WorkerInfo{wMidLaunch}, &commonpb.LaunchRequest{
		InstanceName: "vm-too-much",
		NumCores:     5,
		MemSize:      "4G",
		DiskSpace:    "10G",
	}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected ResourceExhausted for 5 cores on 4 remaining, got %v", err)
	}
}
