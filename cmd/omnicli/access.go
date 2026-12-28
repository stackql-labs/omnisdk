package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/public/authentication"
	"github.com/stackql-labs/omnisdk/public/authorization"
	"github.com/stackql-labs/omnisdk/public/iam"
	"github.com/stackql-labs/omnisdk/public/principal"
)

// accessConfig is CLI-owned serde, including directory and policy snapshots. Re-read on each CLI
// invocation; no global principal, directory cache, policy reload or provider credential inheritance.
type accessConfig struct {
	Issuer    string               `json:"issuer"`
	Mechanism string               `json:"mechanism"`
	Directory json.RawMessage      `json:"directory"`
	JWT       *jwtConfig           `json:"jwt,omitempty"`
	Tokens    []iam.BearerToken    `json:"tokens,omitempty"`
	Rules     []authorization.Rule `json:"rules"`
}

func accessBinding(ctx context.Context, path, tokenEnv string) (omnisdk.CallBinding, error) {
	if path == "" {
		if tokenEnv != "" {
			return omnisdk.CallBinding{}, errors.New("--caller-token-env requires --access-config")
		}
		return omnisdk.LocalBinding()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return omnisdk.CallBinding{}, err
	}
	var cfg accessConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return omnisdk.CallBinding{}, fmt.Errorf("access configuration: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return omnisdk.CallBinding{}, errors.New("access configuration has trailing data")
	}
	directory, err := principal.NewMemoryDirectoryFromBytes(cfg.Directory)
	if err != nil {
		return omnisdk.CallBinding{}, err
	}
	authz, err := authorization.NewCasbin(cfg.Rules)
	if err != nil {
		return omnisdk.CallBinding{}, err
	}
	var authn authentication.Authenticator
	var evidence authentication.Evidence
	switch cfg.Mechanism {
	case "bearer":
		if cfg.JWT != nil {
			return omnisdk.CallBinding{}, errors.New("bearer authentication accepts no JWT configuration")
		}
		if tokenEnv == "" {
			return omnisdk.CallBinding{}, errors.New("bearer authentication requires --caller-token-env")
		}
		evidence.Token = os.Getenv(tokenEnv)
		authn, _, err = iam.ConfiguredAuthenticator(iam.Config{Type: "bearer", Issuer: cfg.Issuer, Tokens: cfg.Tokens})
	case "jwt":
		if tokenEnv == "" || len(cfg.Tokens) > 0 {
			return omnisdk.CallBinding{}, errors.New("JWT authentication requires --caller-token-env and accepts no static tokens")
		}
		evidence.Token = os.Getenv(tokenEnv)
		authn, err = configuredJWT(cfg.Issuer, cfg.JWT)
	case "os":
		if tokenEnv != "" || len(cfg.Tokens) > 0 || cfg.JWT != nil {
			return omnisdk.CallBinding{}, errors.New("OS authentication accepts no bearer configuration")
		}
		authn, err = authentication.NewLocalOS(cfg.Issuer)
	default:
		return omnisdk.CallBinding{}, errors.New("CLI access mechanism must be bearer, jwt or os")
	}
	if err != nil {
		return omnisdk.CallBinding{}, err
	}
	identity, err := authn.Authenticate(ctx, evidence)
	if err != nil {
		return omnisdk.CallBinding{}, err
	}
	session, err := authorization.NewSession(ctx, identity, directory, authz)
	if err != nil {
		return omnisdk.CallBinding{}, err
	}
	p := session.Principal()
	tenant := p.Attributes()["tenant"]
	if tenant == "" {
		tenant = p.ID()
	}
	return omnisdk.CallBinding{Subject: p.ID(), Tenant: tenant, Issuer: identity.Issuer(), Method: cfg.Mechanism, Caller: session}, nil
}

func currentCaller(call omnisdk.ClientContext) (principal.Principal, error) {
	if call == nil || call.Policies().IAM().Caller() == nil {
		return nil, errors.New("no authenticated caller; supply --access-config")
	}
	return call.Policies().IAM().Caller().Principal(), nil
}
