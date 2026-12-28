package iam_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/public/authentication"
	"github.com/stackql-labs/omnisdk/public/authorization"
	"github.com/stackql-labs/omnisdk/public/iam"
	"github.com/stackql-labs/omnisdk/public/principal"
)

type directory struct{}

func (directory) Resolve(_ context.Context, id principal.Identity) (principal.Principal, error) {
	if id.Issuer() != "test" || id.Subject() != "alice" {
		return nil, authorization.ErrDenied
	}
	return principal.NewPrincipal("mapped", []string{"operators"}, nil)
}

func TestManager(t *testing.T) {
	token := rand.Text()
	digest := sha256.Sum256([]byte(token))
	cfg := iam.Config{Type: "bearer", Issuer: "test", Tokens: []iam.BearerToken{{Subject: "alice", SHA256: hex.EncodeToString(digest[:])}},
		Rules: []authorization.Rule{{Subject: "group:operators", Resource: "inventory", Action: "read"}}, EnforceSessionDeadline: true, MaxSessionSeconds: 60}
	m, err := iam.New(cfg, directory{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = m.Establish(t.Context(), authentication.Evidence{}, true); err == nil {
		t.Fatal("missing credential accepted")
	}
	parent, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	caller, ctx, cancel, err := m.Establish(parent, authentication.Evidence{Token: token}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	want, _ := parent.Deadline()
	got, ok := ctx.Deadline()
	if !ok || !got.Equal(want) || caller.Principal().ID() != "mapped" {
		t.Fatal("lost caller identity or deadline")
	}
	if err = authorization.Check(ctx, "inventory", "read"); err != nil {
		t.Fatal(err)
	}
	if err = authorization.Check(ctx, "inventory", "write"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatal("unexpected write permission")
	}
	cancel()
	if !errors.Is(ctx.Err(), context.Canceled) || parent.Err() != nil {
		t.Fatal("wrong cancellation scope")
	}
}

type external struct{}

func (external) Authenticate(context.Context, authentication.Evidence) (principal.Identity, error) {
	return principal.NewIdentity("other", "alice")
}
func TestManagerRejectsForeignIssuer(t *testing.T) {
	cfg := iam.Config{Type: "transport", Issuer: "test", Rules: []authorization.Rule{{Subject: "user:mapped", Resource: "inventory", Action: "read"}}}
	m, err := iam.NewExternal(cfg, directory{}, external{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = m.Establish(t.Context(), authentication.Evidence{}, true); err == nil {
		t.Fatal("wrong issuer accepted")
	}
	cfg.Type = "local_os"
	if _, err = iam.NewExternal(cfg, directory{}, external{}); err == nil {
		t.Fatal("overrode OS verifier")
	}
	m, err = iam.New(cfg, directory{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = m.Establish(t.Context(), authentication.Evidence{}, true); err == nil {
		t.Fatal("remote OS fallback")
	}
}
