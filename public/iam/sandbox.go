package iam

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/stackql-labs/omnisdk/public/authorization"
	"github.com/stackql-labs/omnisdk/public/principal"
)

// Sandbox is an additional ceiling for principals marked by the directory.
// It grants no permissions. Requests counts provider attempts per call.
type Sandbox struct {
	Expires  time.Time                  `json:"expires"`
	Requests uint64                     `json:"requests"`
	Allow    []authorization.Permission `json:"allow"`
	Protect  []string                   `json:"protect"`
}

type boundary struct {
	expires  time.Time
	requests uint64
	allow    map[authorization.Permission]bool
	protect  map[string]bool
}

func compileSandboxes(config map[string]Sandbox) (map[string]boundary, error) {
	out := make(map[string]boundary, len(config))
	for name, c := range config {
		if strings.TrimSpace(name) == "" || c.Expires.IsZero() || c.Requests == 0 || len(c.Allow) == 0 {
			return nil, errors.New("incomplete sandbox")
		}
		b := boundary{c.Expires, c.Requests, map[authorization.Permission]bool{}, map[string]bool{}}
		for _, p := range c.Allow {
			if p.Resource == "" || p.Action == "" || strings.ContainsAny(p.Resource+p.Action, "*?[]") {
				return nil, errors.New("sandbox requires exact permissions")
			}
			b.allow[p] = true
		}
		for _, field := range c.Protect {
			key := strings.ToLower(strings.TrimSpace(field))
			if key == "" {
				return nil, errors.New("empty protected field")
			}
			b.protect[key] = true
		}
		out[name] = b
	}
	return out, nil
}

type restricted struct {
	base   authorization.Authorizer
	limits map[string]boundary
}

func (a restricted) Authorize(ctx context.Context, p principal.Principal, resource, action string) error {
	if name, marked := p.Attributes()["sandbox"]; marked {
		b, ok := a.limits[name]
		if !ok || !time.Now().Before(b.expires) || !b.allow[authorization.Permission{Resource: resource, Action: action}] {
			return authorization.ErrDenied
		}
	}
	return a.base.Authorize(ctx, p, resource, action)
}

type restrictedCaller struct {
	authorization.Session
	policy boundary
}

func (c restrictedCaller) RequestLimit() uint64 { return c.policy.requests }
func (c restrictedCaller) ExpiresAt() time.Time { return c.policy.expires }
func (c restrictedCaller) ProtectedField(name string) bool {
	return c.policy.protect[strings.ToLower(strings.TrimSpace(name))]
}
