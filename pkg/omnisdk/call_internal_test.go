package omnisdk

import (
	"context"
)

func testClient(ctx context.Context) ClientContext {
	if ctx == nil {
		ctx = context.Background()
	}
	b := CallBinding{Issuer: "test", Subject: "test", Tenant: "test", Method: "test", BindingRevision: "test", PolicyRevision: "test"}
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
	ClientContext
	ctx context.Context
}

func (t testChild) Done() <-chan struct{} { return t.ctx.Done() }
func (t testChild) Err() error            { return t.ctx.Err() }

var testCallFactory = NewClientContextFactory(ClientOptions{TrustedLocal: true})
