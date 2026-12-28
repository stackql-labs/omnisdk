package omnisdk_test

import (
	"context"
	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/public/authorization"
)

func testClient(ctx context.Context) omnisdk.ClientContext { return callerClient(ctx, nil) }
func callerClient(ctx context.Context, caller authorization.Session) omnisdk.ClientContext {
	if ctx == nil {
		ctx = context.Background()
	}
	b := omnisdk.CallBinding{Issuer: "test", Subject: "test", Tenant: "test", Method: "test", BindingRevision: "test", PolicyRevision: "test"}
	if caller != nil {
		b.Caller = caller
		b.Subject = caller.Principal().ID()
	}
	c, err := testCallFactory.NewCall(ctx, b)
	if err != nil && ctx.Err() != nil {
		c, err = testCallFactory.NewCall(context.WithoutCancel(ctx), b)
		if err == nil {
			return testChild{c, ctx}
		}
	}
	if err != nil {
		panic(err)
	}
	return c
}

type testChild struct {
	omnisdk.ClientContext
	ctx context.Context
}

func (t testChild) Done() <-chan struct{} { return t.ctx.Done() }
func (t testChild) Err() error            { return t.ctx.Err() }

var testCallFactory = omnisdk.NewClientContextFactory(omnisdk.ClientOptions{TrustedLocal: true})
