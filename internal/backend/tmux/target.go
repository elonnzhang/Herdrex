package tmux

import (
	"context"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

func (b *Backend) TargetResolve(ctx context.Context, _ *server.Client, p *backend.TargetResolveParams) (*backend.TargetResolveResult, error) {
	return backend.ResolveTargets(p, func() (*backend.Model, error) { return b.model(ctx) }, b.Srv.Clients())
}

func (b *Backend) TargetComplete(ctx context.Context, _ *server.Client, p *backend.TargetCompleteParams) (*backend.TargetCompleteResult, error) {
	return backend.CompleteTargets(p, func() (*backend.Model, error) { return b.model(ctx) }, b.Srv.Clients())
}

// model is the Rex model of the tmux server now.
func (b *Backend) model(ctx context.Context) (*backend.Model, error) {
	if _, err := b.current(ctx); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.modelLocked(), nil
}
