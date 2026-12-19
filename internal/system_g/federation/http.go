// Package federation obtains workload assertions and exchanges them for short-lived credentials.
package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
	"github.com/stackql-labs/omnisdk/internal/system_g/httpx"
	"github.com/stackql-labs/omnisdk/internal/system_g/requestpolicy"
)

// Endpoint accepts HTTPS and HTTP on loopback for local identity providers.
func Endpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("invalid federation endpoint")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, errors.New("federation endpoint requires HTTPS or loopback HTTP")
	}
	return u, nil
}

// JSON sends a credential request without leaking response bodies or following redirects.
func JSON(ctx context.Context, method, endpoint, bearer string, form url.Values, result any) error {
	body := strings.NewReader(form.Encode())
	contentType := ""
	if form != nil {
		contentType = "application/x-www-form-urlencoded"
	}
	return sendJSON(ctx, method, endpoint, bearer, contentType, body, result)
}

func sendJSON(ctx context.Context, method, endpoint, bearer, contentType string, requestBody io.Reader, result any) error {
	u, err := Endpoint(endpoint)
	if err != nil {
		return err
	}
	if err := requestpolicy.CheckDestination(ctx, u.String()); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), requestBody)
	if err != nil {
		return errors.New("invalid federation request")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if err := facade.CheckTransport(ctx, "transport/http/"+u.Host, method); err != nil {
		return err
	}
	client := *httpx.ClientFrom(ctx, http.DefaultClient)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("federation HTTP request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("federation endpoint returned HTTP %d", resp.StatusCode)
	}
	const maxResponse = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse || json.Unmarshal(body, result) != nil {
		return errors.New("invalid federation response")
	}
	return nil
}
