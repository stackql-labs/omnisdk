package omnisdk

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/stackql-labs/omnisdk/internal/system_g/auth"
	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

// Credential exposes the SDK authentication module to host authentication commands.
type Credential interface {
	Check(ClientContext) error
	Principal(ClientContext) (string, error)
	Revoke(ClientContext) error
}

func (c *credential) authorize(call ClientContext, action string) error {
	if err := validateCall(call); err != nil {
		return err
	}
	return facade.CheckAccess(call, "credential/"+c.provider, action)
}

type credential struct {
	provider string
	config   Auth
}

// NewCredential validates only the explicitly configured provider's credential source.
func NewCredential(provider string, config Auth) Credential {
	return &credential{provider: provider, config: config}
}

func (c *credential) args() Args {
	return (Args{AuthByProvider: map[string]*Auth{c.provider: &c.config}}).withCredential(c.provider)
}

func (c *credential) Check(call ClientContext) error {
	if err := c.authorize(call, "use"); err != nil {
		return err
	}
	return c.check()
}
func (c *credential) check() error {
	switch strings.ToLower(c.config.Type) {
	case "service_account":
		_, err := gcpCreds(c.args())
		return err
	case "aws_signing_v4", "aws_assume_role", "aws_identity_center":
		_, err := awsCreds(c.args())
		return err
	default:
		_, err := auth.New(c.config.internal())
		return err
	}
}

func (c *credential) Principal(call ClientContext) (string, error) {
	if err := c.authorize(call, "use"); err != nil {
		return "", err
	}
	if strings.EqualFold(c.config.Type, "service_account") {
		creds, err := gcpCreds(c.args())
		if err != nil {
			return "", err
		}
		return creds.ClientEmail, nil
	}
	if err := c.check(); err != nil {
		return "", err
	}
	if c.config.Username != "" {
		return c.config.Username, nil
	}
	return "", fmt.Errorf("auth: %s does not expose a principal", c.config.Type)
}

// Revoke revokes an interactive credential using its provider's authentication tool.
func (c *credential) Revoke(ctx ClientContext) error {
	if err := c.authorize(ctx, "revoke"); err != nil {
		return err
	}
	switch strings.ToLower(c.config.Type) {
	case "interactive":
		return exec.CommandContext(ctx, "gcloud", "auth", "revoke").Run()
	case "service_account":
		return fmt.Errorf("service account credentials cannot be revoked through AUTH REVOKE")
	default:
		return fmt.Errorf("auth revoke does not support method %q", c.config.Type)
	}
}
