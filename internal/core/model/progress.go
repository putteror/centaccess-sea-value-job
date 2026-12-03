package model

import "context"

// FetchProgress reports pagination progress for a single API batch fetch.
type FetchProgress struct {
	Page      int
	TotalPage int
	Fetched   int
	Total     int
}

// ProgressCallback receives incremental fetch progress updates.
type ProgressCallback func(FetchProgress)

type progressCallbackContextKey struct{}

// WithProgressCallback attaches a progress callback to ctx for batch fetch reporting.
func WithProgressCallback(ctx context.Context, cb ProgressCallback) context.Context {
	if cb == nil {
		return ctx
	}
	return context.WithValue(ctx, progressCallbackContextKey{}, cb)
}

// ProgressFromContext extracts the progress callback from ctx if present.
func ProgressFromContext(ctx context.Context) ProgressCallback {
	if ctx == nil {
		return nil
	}
	cb, _ := ctx.Value(progressCallbackContextKey{}).(ProgressCallback)
	return cb
}
