package omnisdk

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIdentityCenterProfileAndCredentialPrecedence(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_PROFILE", "corp")
	for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
		t.Setenv(key, "")
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(config, `[profile corp]
sso_session = corp-login
sso_account_id = 123456789012
sso_role_name = Viewer
[sso-session corp-login]
sso_region = us-east-1
sso_start_url = https://example.test/start
[profile legacy]
sso_start_url = https://example.test/start
[profile missing]
sso_session = nonexistent
[profile invalid]
sso_session = corp-login
sso_account_id = invalid
sso_role_name = Viewer
`)
	argsFor := func(a Auth) Args {
		return (Args{AuthByProvider: map[string]*Auth{"aws": &a}}).withCredential("aws")
	}
	if _, err := awsCreds(argsFor(Auth{})); !errors.Is(err, ErrAWSSignInRequired) {
		t.Fatalf("query without login: %v", err)
	}
	for profile, message := range map[string]string{"legacy": "legacy inline SSO", "missing": "sso-session nonexistent", "invalid": "sso_account_id"} {
		if _, err := awsCreds(argsFor(Auth{Profile: profile})); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("profile %q: %v", profile, err)
		}
	}
	write(filepath.Join(dir, "credentials"), "[corp]\naws_access_key_id = shared\naws_secret_access_key = secret\n")
	t.Setenv("AWS_ACCESS_KEY_ID", "environment")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	for _, test := range []struct{ explicit, want string }{{"inline", "inline"}, {"", "environment"}} {
		a := Auth{AccessKeyID: test.explicit, SecretAccessKey: "secret"}
		creds, err := awsCreds(argsFor(a))
		if err != nil || creds.AccessKeyID != test.want {
			t.Errorf("credential selection for %q: %v", test.want, err)
		}
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	if c, err := awsCreds(argsFor(Auth{})); err != nil || c.AccessKeyID != "shared" {
		t.Fatalf("shared static credential selection: %v", err)
	}
}
