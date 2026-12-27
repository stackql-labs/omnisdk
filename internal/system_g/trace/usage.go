package trace

import (
	"context"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

type usageKey struct{}
type usage struct {
	observer facade.SiteObserver
	site     string
}

func WithObserver(ctx context.Context, o facade.SiteObserver) context.Context {
	if o == nil {
		return ctx
	}
	return context.WithValue(ctx, usageKey{}, usage{observer: o})
}

// WithSite scopes measurements to one stage, including nested page requests.
func WithSite(ctx context.Context, site string) context.Context {
	u, ok := ctx.Value(usageKey{}).(usage)
	if !ok {
		return ctx
	}
	u.site = site
	return context.WithValue(ctx, usageKey{}, u)
}

func Charge(ctx context.Context, requests, responseBytes, rows uint64) {
	if u, ok := ctx.Value(usageKey{}).(usage); ok {
		u.observer.ObserveSite(u.site, requests, responseBytes, rows)
	}
}
