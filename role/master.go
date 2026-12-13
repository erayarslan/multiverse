package role

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/erayarslan/multiverse/api"
	"github.com/erayarslan/multiverse/cluster"
	"github.com/erayarslan/multiverse/config"
	"google.golang.org/grpc"
)

type master struct {
	cfg           *config.Config
	clusterServer cluster.Server
	apiServer     api.Server
	wg            sync.WaitGroup
	mu            sync.Mutex
	stopped       bool
}

func (m *master) Execute(_ context.Context) error {
	sec := m.cfg.SecurityConfig()

	log.Printf("master addr: %s", m.cfg.MasterAddr)
	clusterServer, err := cluster.NewServer(m.cfg.MasterAddr, sec)
	if err != nil {
		return fmt.Errorf("error while creating cluster server: %w", err)
	}

	log.Printf("api server addr: %s", m.cfg.APIServerAddr)
	apiServer, err := api.NewServer(m.cfg.APIServerAddr, clusterServer, sec)
	if err != nil {
		clusterServer.GracefulStop()
		return fmt.Errorf("error while creating api server: %w", err)
	}

	m.mu.Lock()
	m.clusterServer = clusterServer
	m.apiServer = apiServer
	m.mu.Unlock()

	m.wg.Add(2)
	go func() {
		defer m.wg.Done()
		if err := clusterServer.Serve(); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Printf("error while serving cluster server: %v", err)
		}
	}()

	go func() {
		defer m.wg.Done()
		if err := apiServer.Serve(); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Printf("error while serving api server: %v", err)
		}
	}()

	return nil
}

func (m *master) GracefulShutdown() error {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return nil
	}
	m.stopped = true
	apiServer := m.apiServer
	clusterServer := m.clusterServer
	m.mu.Unlock()

	if apiServer != nil {
		apiServer.GracefulStop()
	}
	if clusterServer != nil {
		clusterServer.GracefulStop()
	}
	m.wg.Wait()
	return nil
}

func NewMaster(cfg *config.Config) Role {
	return &master{
		cfg: cfg,
	}
}
