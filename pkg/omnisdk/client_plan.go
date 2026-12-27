package omnisdk

import (
	"context"
	"github.com/stackql-labs/omnisdk/public/authorization"
)

type scopedPlan struct {
	Plan
	key string
}

func (p scopedPlan) Open(c ClientContext) (Rows, error) {
	if err := validateCall(c); err != nil {
		return nil, err
	}
	if scopeKey(c.Scope()) != p.key {
		return nil, authorization.ErrDenied
	}
	return p.Plan.Open(clientOf(c))
}
func bindPlan(c ClientContext, p Plan, err error) (Plan, error) {
	if err != nil || p == nil {
		return nil, err
	}
	return scopedPlan{p, scopeKey(c.Scope())}, nil
}
func checkState(c ClientContext, w WALConfig) error {
	switch l := w.(type) {
	case ledgerWAL:
		return c.Policies().Coordination().AllowState(c.Scope(), l.state, l.collection)
	case journalWAL:
		return c.Policies().Coordination().AllowState(c.Scope(), l.state, "")
	}
	return nil
}

// ClientFromContext retains the authority of an existing call across Go context
// derivations. An unrelated parent has no client authority.
func ClientFromContext(ctx context.Context) ClientContext {
	if ctx == nil {
		return nil
	}
	return clientOf(ctx)
}
func (c *clientCall) Value(key any) any {
	if _, ok := key.(callKey); ok {
		return c
	}
	return c.Context.Value(key)
}
