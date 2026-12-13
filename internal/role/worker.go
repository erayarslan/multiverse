package role

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/erayarslan/multiverse/internal/agent"
	"github.com/erayarslan/multiverse/internal/cluster"
	"github.com/erayarslan/multiverse/internal/config"
	"github.com/erayarslan/multiverse/internal/multipass"
	"google.golang.org/grpc"
)

type worker struct {
	cfg             *config.Config
	multipassClient multipass.Client
	agentServer     agent.Server
	clusterClient   cluster.Client
	cancel          context.CancelFunc
	errCh           chan error
	wg              sync.WaitGroup
	mu              sync.Mutex
	stopped         bool
}

func (w *worker) Err() <-chan error {
	return w.errCh
}

func (w *worker) reportErr(err error) {
	select {
	case w.errCh <- err:
	default:
	}
}

func (w *worker) Execute(ctx context.Context) error {
	log.Printf("master to connect addr: %s", w.cfg.MasterAddr)

	multipassClient, err := multipass.NewClient(multipass.ClientConfig{
		Target:             w.cfg.MultipassAddr,
		CertFile:           w.cfg.MultipassCertFilePath,
		KeyFile:            w.cfg.MultipassKeyFilePath,
		RootCertFile:       w.cfg.MultipassRootCertFilePath,
		InsecureSkipVerify: w.cfg.MultipassInsecure,
	})
	if err != nil {
		return fmt.Errorf("error while creating multipass client: %w", err)
	}

	sec := w.cfg.SecurityConfig()
	agentServer, err := agent.NewServer(w.cfg.MultipassProxyBind, multipassClient, sec)
	if err != nil {
		_ = multipassClient.Close()
		return fmt.Errorf("error while creating agent server: %w", err)
	}

	state := agent.NewStateWithOptions(multipassClient, agent.StateOptions{
		Interval:         w.cfg.StateSyncInterval,
		Labels:           w.cfg.NodeLabels,
		Unschedulable:    w.cfg.Unschedulable,
		ReserveCPU:       w.cfg.ReserveCPU,
		ReserveMemBytes:  w.cfg.ReserveMemBytes,
		ReserveDiskBytes: w.cfg.ReserveDiskBytes,
	})
	clusterClient, err := cluster.NewClient(w.cfg.MasterAddr, w.cfg.NodeName, agentServer, state, sec.OutboundClientConfig())
	if err != nil {
		agentServer.GracefulStop()
		_ = multipassClient.Close()
		return fmt.Errorf("error while creating cluster client: %w", err)
	}

	workerCtx, cancel := context.WithCancel(ctx)

	w.mu.Lock()
	w.multipassClient = multipassClient
	w.agentServer = agentServer
	w.clusterClient = clusterClient
	w.cancel = cancel
	w.mu.Unlock()

	w.wg.Add(3)
	go func() {
		defer w.wg.Done()
		state.Run(workerCtx)
	}()

	go func() {
		defer w.wg.Done()
		if err := agentServer.Serve(); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Printf("error while serving agent server: %v", err)
			w.reportErr(fmt.Errorf("agent server: %w", err))
		}
	}()

	go func() {
		defer w.wg.Done()
		if err := clusterClient.Sync(workerCtx); err != nil && workerCtx.Err() == nil {
			log.Printf("error while syncing to master: %v", err)
		}
	}()

	return nil
}

func (w *worker) GracefulShutdown() error {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return nil
	}
	w.stopped = true
	cancel := w.cancel
	clusterClient := w.clusterClient
	agentServer := w.agentServer
	multipassClient := w.multipassClient
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	var errs []error
	if clusterClient != nil {
		if err := clusterClient.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if agentServer != nil {
		agentServer.GracefulStop()
	}
	if multipassClient != nil {
		if err := multipassClient.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	w.wg.Wait()

	return errors.Join(errs...)
}

func NewWorker(cfg *config.Config) Role {
	return &worker{
		cfg:   cfg,
		errCh: make(chan error, 1),
	}
}
