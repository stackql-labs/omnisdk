package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

// Bearer exchanges an assertion on demand and caches the scoped result until renewal.
type Bearer struct {
	assertion             Assertion
	endpoint              string
	fields                url.Values
	assertionField        string
	impersonationEndpoint string
	impersonationScopes   []string

	gate      chan struct{}
	token     string
	refreshAt time.Time
}

func NewBearer(assertion Assertion, endpoint string, fields url.Values, assertionField string,
	impersonationEndpoint string, scopes []string) *Bearer {
	return &Bearer{assertion: assertion, endpoint: endpoint, fields: fields, assertionField: assertionField,
		impersonationEndpoint: impersonationEndpoint, impersonationScopes: scopes, gate: make(chan struct{}, 1)}
}

func (*Bearer) Apply(facade.Page) (facade.Record, error) {
	return nil, errors.New("federated credentials require HTTP dispatch")
}

func (s *Bearer) Authenticate(ctx context.Context, req *http.Request, _ []byte) error {
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.token == "" || !time.Now().Before(s.refreshAt) {
		if err := s.renew(ctx); err != nil {
			return err
		}
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	return nil
}

func (s *Bearer) renew(ctx context.Context) error {
	assertion, err := s.assertion(ctx)
	if err != nil {
		return err
	}
	fields := make(url.Values, len(s.fields)+1)
	for k, v := range s.fields {
		fields[k] = v
	}
	fields.Set(s.assertionField, assertion)
	var reply struct {
		Token     string `json:"access_token"`
		ExpiresIn int64  `json:"expires_in"`
	}
	start := time.Now()
	if err := JSON(ctx, http.MethodPost, s.endpoint, "", fields, &reply); err != nil {
		return err
	}
	if reply.ExpiresIn <= 0 || reply.ExpiresIn > int64(math.MaxInt64)/int64(time.Second) {
		return errors.New("federation response has invalid token lifetime")
	}
	expiry := start.Add(time.Duration(reply.ExpiresIn) * time.Second)
	token, err := nonempty(reply.Token, nil)
	if err != nil {
		return err
	}
	if s.impersonationEndpoint != "" {
		token, expiry, err = impersonate(ctx, s.impersonationEndpoint, token, s.impersonationScopes)
		if err != nil {
			return err
		}
	}
	remaining := time.Until(expiry)
	if remaining <= 0 {
		return errors.New("federation returned an expired token")
	}
	s.token = token
	s.refreshAt = expiry.Add(-min(30*time.Second, remaining/10))
	return nil
}

func impersonate(ctx context.Context, endpoint, bearer string, scopes []string) (string, time.Time, error) {
	body, err := json.Marshal(struct {
		Scope []string `json:"scope"`
	}{Scope: scopes})
	if err != nil {
		return "", time.Time{}, err
	}
	var reply struct {
		Token  string    `json:"accessToken"`
		Expiry time.Time `json:"expireTime"`
	}
	err = sendJSON(ctx, http.MethodPost, endpoint, bearer, "application/json", bytes.NewReader(body), &reply)
	token, err := nonempty(reply.Token, err)
	return token, reply.Expiry, err
}
