package auth

import (
	"context"
	"crypto/sha1" //nolint:gosec // OVHcloud's signature scheme is SHA-1.
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/secret"
)

func ovhMethod(cfg AuthStruct) (Method, error) {
	keys := []struct{ name, literal, env string }{
		{"application_key", cfg.ApplicationKey, cfg.ApplicationKeyEnvVar},
		{"application_secret", cfg.ApplicationSecret, cfg.ApplicationSecretEnvVar},
		{"consumer_key", cfg.ConsumerKey, cfg.ConsumerKeyEnvVar},
	}
	values := make([]string, len(keys))
	var missing []string
	for i, k := range keys {
		if values[i] = secret.Optional(secret.Literal(k.literal), secret.Env(k.env)); values[i] == "" {
			missing = append(missing, def(k.env, k.name))
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("cannot compose OVH signing credentials: %s not set", strings.Join(missing, ", "))
	}
	return FromTransform(KindOVH, ovhSigner{applicationKey: values[0], applicationSecret: values[1], consumerKey: values[2], timeURL: cfg.TimeURL}), nil
}

// ovhSigner signs at dispatch: the timestamp needs the API clock, read over HTTP.
type ovhSigner struct{ applicationKey, applicationSecret, consumerKey, timeURL string }

func (ovhSigner) Apply(facade.Page) (facade.Record, error) {
	return nil, errors.New("OVH request signing requires HTTP dispatch")
}

func (s ovhSigner) Authenticate(ctx context.Context, req *http.Request, body []byte) error {
	timeURL := s.timeURL
	if timeURL == "" {
		timeURL = req.URL.Scheme + "://" + req.URL.Host + "/1.0/auth/time"
	}
	delta, err := ovhClock.delta(ctx, timeURL)
	if err != nil {
		return err
	}
	timestamp := strconv.FormatInt(time.Now().Add(delta).Unix(), 10)
	req.Header.Set("X-Ovh-Application", s.applicationKey)
	req.Header.Set("X-Ovh-Consumer", s.consumerKey)
	req.Header.Set("X-Ovh-Timestamp", timestamp)
	req.Header.Set("X-Ovh-Signature", ovhSignature(s.applicationSecret, s.consumerKey, req.Method, req.URL.String(), body, timestamp))
	return nil
}

func ovhSignature(applicationSecret, consumerKey, method, rawURL string, body []byte, timestamp string) string {
	sum := sha1.Sum([]byte(applicationSecret + "+" + consumerKey + "+" + method + "+" + rawURL + "+" + string(body) + "+" + timestamp))
	return "$1$" + hex.EncodeToString(sum[:])
}

// ovhClock holds each time URL's offset from local time for the process.
var ovhClock = ovhOffsets{gate: make(chan struct{}, 1), deltas: map[string]time.Duration{}}

type ovhOffsets struct {
	gate   chan struct{}
	deltas map[string]time.Duration
}

func (c *ovhOffsets) delta(ctx context.Context, timeURL string) (time.Duration, error) {
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	if d, ok := c.deltas[timeURL]; ok {
		return d, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, timeURL, nil)
	if err != nil {
		return 0, fmt.Errorf("OVH time lookup: %w", err)
	}
	resp, err := httpx.ClientFrom(ctx, http.DefaultClient).Do(req)
	if err != nil {
		return 0, fmt.Errorf("OVH time lookup: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return 0, fmt.Errorf("OVH time lookup: %w", err)
	}
	server, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("OVH time lookup: %s answered %d without a Unix time", timeURL, resp.StatusCode)
	}
	d := time.Until(time.Unix(server, 0))
	c.deltas[timeURL] = d
	return d, nil
}
