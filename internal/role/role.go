package role

import "context"

type Role interface {
	Execute(ctx context.Context) error
	GracefulShutdown() error
}
