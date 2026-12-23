package wdk

import (
	"context"
	"time"
)

type broadcastWaitLimitKey struct{}

// WithBroadcastWaitLimit bounds how long a broadcast made with ctx may wait for the
// broadcaster to accept posts again after it pushed back (HTTP 429/503). A caller that
// waits on the broadcast sets it short: past the limit the broadcast returns a retryable
// service error instead of holding the caller.
func WithBroadcastWaitLimit(ctx context.Context, limit time.Duration) context.Context {
	return context.WithValue(ctx, broadcastWaitLimitKey{}, limit)
}

// BroadcastWaitLimit returns the limit set by WithBroadcastWaitLimit, if any.
func BroadcastWaitLimit(ctx context.Context) (time.Duration, bool) {
	limit, ok := ctx.Value(broadcastWaitLimitKey{}).(time.Duration)
	return limit, ok
}
