package httputil

import (
	"context"
	"time"
)

type upstreamExecutionKey struct{}

// WithUpstreamExecutionContext attaches an independent execution fence. Client
// cancellation keeps its normal admission semantics; DetachUpstreamContext may
// drain after a disconnect but cannot outlive this execution context.
func WithUpstreamExecutionContext(ctx, execution context.Context) context.Context {
	return context.WithValue(ctx, upstreamExecutionKey{}, execution)
}

type upstreamExecutionContext struct {
	context.Context
	execution context.Context
}

func (c upstreamExecutionContext) Deadline() (time.Time, bool) { return c.execution.Deadline() }
func (c upstreamExecutionContext) Done() <-chan struct{}       { return c.execution.Done() }
func (c upstreamExecutionContext) Err() error                  { return c.execution.Err() }

func retainUpstreamExecutionContext(ctx context.Context) context.Context {
	if execution, ok := ctx.Value(upstreamExecutionKey{}).(context.Context); ok {
		return upstreamExecutionContext{Context: ctx, execution: execution}
	}
	return ctx
}
