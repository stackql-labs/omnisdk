package omnisdk_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/public/authentication"
	"github.com/stackql-labs/omnisdk/public/authorization"
	"github.com/stackql-labs/omnisdk/public/iam"
	"github.com/stackql-labs/omnisdk/public/principal"
)

func TestSandboxCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, err := principal.NewMemoryDirectoryFromBytes([]byte(`{"groups":[],"principals":[{"id":"agent","identities":[{"issuer":"test","subject":"a"}],"attributes":{"sandbox":"lab"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte("test"))
		cfg := iam.Config{Type: "bearer", Issuer: "test", Tokens: []iam.BearerToken{{Subject: "a", SHA256: hex.EncodeToString(digest[:])}}, Rules: []authorization.Rule{{Subject: "user:agent", Resource: "inventory", Action: "*"}}}
		login := func() (authorization.Session, context.Context, error) {
			m, e := iam.New(cfg, dir)
			if e != nil {
				t.Fatal(e)
			}
			s, ctx, cancel, e := m.Establish(t.Context(), authentication.Evidence{Token: "test"}, true)
			if e == nil {
				t.Cleanup(cancel)
			}
			return s, ctx, e
		}
		if _, _, e := login(); e == nil {
			t.Fatal("unknown sandbox accepted")
		}
		cfg.Sandboxes = map[string]iam.Sandbox{"lab": {Expires: time.Now().Add(time.Minute), Requests: 1, Protect: []string{"secret"}, Allow: []authorization.Permission{{Resource: "inventory", Action: "read"}, {Resource: "ungranted", Action: "read"}}}}
		s, ctx, err := login()
		if err != nil {
			t.Fatal(err)
		}
		if authorization.Check(ctx, "inventory", "read") != nil || authorization.Check(ctx, "inventory", "write") == nil || authorization.Check(ctx, "ungranted", "read") == nil {
			t.Fatal("sandbox must intersect base permissions")
		}
		f := sdk.NewClientContextFactory(sdk.ClientOptions{})
		b := fixtureBinding("lab")
		b.Subject = "agent"
		b.Caller = s
		call, e := f.NewCall(t.Context(), b)
		if e != nil {
			t.Fatal(e)
		}
		defer call.Close()
		if !call.Policies().Disclosure().Redaction().Drop("Secret", false) {
			t.Fatal("field disclosed")
		}
		d := sdk.Demand{Attempt: true, Provider: "one"}
		token, e := call.Acquire(ctx, d)
		if e != nil {
			t.Fatal(e)
		}
		token.Release()
		if v, e := call.Acquire(ctx, d); e == nil {
			v.Release()
			t.Fatal("budget bypass")
		} else if !errors.Is(e, sdk.ErrClientLimit) {
			t.Fatal(e)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if ctx.Err() == nil || call.Err() == nil {
			t.Fatal("expired execution remains active")
		}
		if _, _, e := login(); e == nil {
			t.Fatal("expired login accepted")
		}
	})
}
