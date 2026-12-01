package federation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// Assertion returns a fresh workload assertion when a credential exchange needs one.
type Assertion func(context.Context) (string, error)

func GitHub(audience string) Assertion {
	return func(ctx context.Context) (string, error) {
		u, err := Endpoint(os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"))
		if err != nil {
			return "", fmt.Errorf("GitHub OIDC request URL: %w", err)
		}
		credential := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
		if credential == "" {
			return "", errors.New("GitHub OIDC request credential is missing")
		}
		query := u.Query()
		query.Set("audience", audience)
		u.RawQuery = query.Encode()
		var reply struct{ Value string }
		err = JSON(ctx, http.MethodGet, u.String(), credential, nil, &reply)
		return nonempty(reply.Value, err)
	}
}

func Environment(name string) Assertion {
	return func(context.Context) (string, error) {
		return nonempty(os.Getenv(name), nil)
	}
}

func File(path string) Assertion {
	return func(context.Context) (string, error) {
		file, err := os.Open(path)
		if err != nil {
			return "", errors.New("cannot open workload assertion file")
		}
		defer file.Close()
		const maxToken = 64 << 10
		token, err := io.ReadAll(io.LimitReader(file, maxToken+1))
		if err != nil || len(token) > maxToken {
			return "", errors.New("cannot read workload assertion file")
		}
		return nonempty(string(token), nil)
	}
}

// ClientCredentials obtains a signed workload token from a configured issuer, such as Keycloak.
func ClientCredentials(endpoint, id, secret, scope string) Assertion {
	return func(ctx context.Context) (string, error) {
		var reply struct {
			Token string `json:"access_token"`
		}
		fields := url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "client_secret": {secret}}
		if scope != "" {
			fields.Set("scope", scope)
		}
		if err := JSON(ctx, http.MethodPost, endpoint, "", fields, &reply); err != nil {
			return "", fmt.Errorf("issuer token request: %w", err)
		}
		return nonempty(reply.Token, nil)
	}
}

func nonempty(token string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return "", errors.New("workload token is missing or invalid")
	}
	return token, nil
}
