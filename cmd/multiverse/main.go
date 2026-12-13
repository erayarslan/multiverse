package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/erayarslan/multiverse/internal/api"
	"github.com/erayarslan/multiverse/internal/config"
	"github.com/erayarslan/multiverse/internal/role"
)

func run(args []string) int {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	cfg, err := config.ParseConfig(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		log.Printf("error parsing config: %v", err)
		return 2
	}

	// Trap SIGINT and SIGTERM only so SIGQUIT still prints Go's goroutine dump.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	doneCh := make(chan struct{}, 1)
	var roles []role.Role

	if cfg.IsMaster {
		roles = append(roles, role.NewMaster(cfg))
	}
	if cfg.IsWorker {
		roles = append(roles, role.NewWorker(cfg))
	}
	if cfg.IsClient {
		roles = append(roles, role.NewClient(cfg, doneCh))
	}

	if len(roles) == 0 {
		log.Printf("no role selected (use -master, -worker, or -client)")
		return 2
	}

	defer log.Printf("Multiverse is shutting down")

	started := make([]role.Role, 0, len(roles))
	defer func() {
		// Shut down in reverse startup order so client/worker close before master.
		for i := len(started) - 1; i >= 0; i-- {
			if shutdownErr := started[i].GracefulShutdown(); shutdownErr != nil {
				log.Printf("error while graceful shutdown: %v", shutdownErr)
			}
		}
	}()

	fatalCh := make(chan error, len(roles))
	for _, r := range roles {
		started = append(started, r)
		if err := r.Execute(ctx); err != nil {
			var exitErr *api.ExitCodeError
			if errors.As(err, &exitErr) {
				return exitErr.Code
			}
			log.Printf("error while executing role: %v", err)
			return 1
		}
		if reporter, ok := r.(interface{ Err() <-chan error }); ok {
			go func(ch <-chan error) {
				select {
				case err := <-ch:
					if err != nil {
						select {
						case fatalCh <- err:
						default:
						}
					}
				case <-ctx.Done():
				}
			}(reporter.Err())
		}
	}

	select {
	case <-doneCh:
	case err := <-fatalCh:
		log.Printf("fatal server error: %v", err)
		return 1
	case <-ctx.Done():
	}

	return 0
}

func main() {
	os.Exit(run(os.Args[1:]))
}
