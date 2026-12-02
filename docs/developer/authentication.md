# Authentication

An exchange is a step in a plan with inputs and outputs. It can perform local work or make a
network request. A token acquisition exchange can supply an access token to an authenticated API exchange.

## OAuth support

### Client credentials grant (two-legged OAuth)

The plan can acquire the token through a token endpoint exchange. The exchange takes the resolved
client credentials and emits the access token for downstream API requests. Omni builds the form POST
with its HTTP exchange machinery.

For example, a provider can declare Databricks machine-to-machine authentication as follows.

```yaml
config:
  auth:
    type: oauth2
    client_id_env_var: DATABRICKS_CLIENT_ID
    client_secret_env_var: DATABRICKS_CLIENT_SECRET
    grant_type: client_credentials
    token_url: >-
      https://{account_host}/oidc/accounts/{{ .__env__DATABRICKS_ACCOUNT_ID
      }}/v1/token
    scopes:
      - all-apis
    variables:
      account_host:
        description: >-
          The Databricks account console host that issues OAuth M2M tokens.
          Selected by DATABRICKS_CLOUD (aws, azure or gcp; default aws), or set
          explicitly with DATABRICKS_ACCOUNT_HOST (bare host, no scheme).
        default: accounts.cloud.databricks.com
        x-stackQL-envVar: DATABRICKS_ACCOUNT_HOST
        x-stackQL-envVarSelector:
          envVar: DATABRICKS_CLOUD
          default: aws
          values:
            aws: accounts.cloud.databricks.com
            azure: accounts.azuredatabricks.net
            gcp: accounts.gcp.databricks.com
```

### Authorization code grant (three-legged OAuth)

The host starts the login, opens the browser, and receives the callback. User sign-in and consent
happen outside the plan. The host calls `Auth.BeginOAuthLogin` and `Complete` to manage the login state,
PKCE, and the code-to-token exchange through `golang.org/x/oauth2`. The code-to-token POST happens
during login, before the plan uses the resulting session. The host owns the session lifetime, and
the session keeps refresh tokens in memory.

Configure `authorization_url` and `redirect_uri` on the same `Auth` object as `token_url`,
`client_id`, `client_secret`, and `scopes`. Their environment selectors are siblings in the
same object.

#### Token refresh before a query

The host calls `OAuthSession.Auth(ctx)` to obtain a bearer credential before starting a query.
On that call, `golang.org/x/oauth2` treats the cached access token as expired about **10 seconds
before its reported expiry** and uses the session's refresh token when available. This is
the library default. Omni exposes no setting to change it. A token with no reported expiry
has no time-based refresh trigger. The session caches refreshed credentials in memory and
serializes token acquisition across callers.

**In-query re-authentication is unsupported.** The query uses the bearer token it received at
startup. If the token expires during execution, later requests can receive HTTP 401. The host
can ask the session for a fresh credential before starting another query. If the session can
no longer refresh, the host must start a new sign-in.

To start a new sign-in, close the current `OAuthSession` and call `Auth.BeginOAuthLogin` again.
The authorization server may reuse the existing browser session. Omni exposes no API
to force a refresh-token exchange while the cached access token is valid.

See the [Keycloak Robot suite](../../test/robot/robot.md#keycloak-oauth-authorization-code)
for the SDK login and refresh check.

#### Run omnicli after signing in with OAuth

This example lists Azure storage containers using your signed-in identity. You need Azure CLI
and an Azure subscription where your user can read storage accounts and containers. Azure CLI
handles browser sign-in and token refresh. `omnicli` accepts the resulting access token for the run.

1. Build `omnicli` from the Omni repository root.

   ```sh
   go build -o build/omnicli ./cmd/omnicli
   ```

2. Run `az login` and complete sign-in in your browser. Run
   `az account show --query '{name:name,id:id}' -o table` to confirm the active subscription.
   Use `az account set --subscription <subscription-id>` if you need a different one.

3. Fetch a token for Azure Resource Manager and run the audit. This passes the token to
   `omnicli` through the environment.

   ```sh
   token="$(az account get-access-token --resource https://management.azure.com/ --query accessToken -o tsv)" &&
     AZURE_OIDC_TOKEN="$token" ./build/omnicli blob-audit-shallow-azure-auth \
       --auth '{"type":"bearer","credentialsenvvar":"AZURE_OIDC_TOKEN"}'
   unset token
   ```

   The command writes rows for the storage containers visible to the signed-in account.
   Repeat step 3 to get a token for another run. Start a new sign-in through your OAuth host
   if you need to replace its login session.

[Azure CLI access tokens](https://learn.microsoft.com/en-us/cli/azure/account#az-account-get-access-token)

### Workload federation

Set `federation` on the provider's `Auth` (or shared `AuthConfig`). For example, pass the
following args to `omnicli doc-run` for an AWS resource in Bitbucket Pipelines.

```json
{
  "auth_by_provider": {
    "aws": {
      "federation": {
        "source": "bitbucket",
        "target": "aws",
        "role_arn_env_var": "OMNI_AWS_ROLE_ARN",
        "region": "us-east-1"
      }
    }
  }
}
```

The source and target select a built-in credential chain. Omni obtains and renews credentials
at dispatch for the dependent HTTP request. A failed credential exchange prevents the API request.

| Workload source | Required input |
| --- | --- |
| `github` | `audience` and a GitHub Actions job with `id-token: write` |
| `gitlab` or `env` | `token_env_var`, the name of the variable containing the assertion |
| `kubernetes` or `file` | `token_file` or `token_file_env_var`, pointing to the projected token |
| `bitbucket` | A pipeline step with `oidc: true`. Defaults to `BITBUCKET_STEP_OIDC_TOKEN` |
| `keycloak` or `client_credentials` | `issuer_token_url`, `issuer_client_id_env_var`, and `issuer_client_secret_env_var`. Configure the issuer to include the audience the target expects |

Choose `target: aws` with `role_arn` (or `role_arn_env_var`) and `region`. For `target: gcp`,
set `google_audience` to the workload identity pool provider resource and optionally set
`google_service_account` for impersonation. For `target: entra`, set `tenant`, `client_id`,
and any API `scopes` on the enclosing auth object. In each case configure the cloud to trust
the issuer and the intended workload claims.

The Keycloak Robot suite signs in a user and tests a separate workload client against a real
local issuer. Cloud exchanges are mocked.

## Interactive cloud sign-in

Pass the settings through StackQL's existing provider auth map. Use
`AUTH LOGIN <provider> INTERACTIVE` and run subsequent queries in the same
StackQL session. AWS also reuses its saved login across StackQL processes with the
same app root and Identity Center configuration. `AUTH REVOKE <provider>` discards
the local login session and removes the saved AWS login.

| Provider | Auth settings | Sign-in |
| --- | --- | --- |
| AWS | `type: aws_identity_center` and optional `aws_profile` | Open the displayed URL and enter the displayed code. |
| Azure | `type: azure_device_code`, `client_id` or `client_id_env_var`, optional `tenant` and `scopes` | Use an Entra app registration with public client flows enabled. Open the displayed URL and enter the displayed code. |
| Google | `type: google_sso`, `client_id` and `client_secret` or their existing environment selectors, optional `redirect_uri` and `scopes` | Use a Google Desktop OAuth client and open the displayed browser URL. StackQL handles the loopback callback. |

For AWS, `aws_profile` defaults to `AWS_PROFILE`, then `default`. In Omni's
`Auth` DTO the field is `Profile`. The selected profile in `AWS_CONFIG_FILE`
(default `~/.aws/config`) supplies the account, role, and session name. The
session section supplies the Identity Center region and start URL.

```ini
[profile engineering]
sso_session = company
sso_account_id = 123456789012
sso_role_name = ReadOnly
[sso-session company]
sso_start_url = https://example.awsapps.com/start
sso_region = us-east-1
sso_registration_scopes = sso:account:access
```

The AWS service region remains a query input. Explicit and environment keys,
shared static keys, and `credential_process` keep their existing precedence.
In StackQL, `SET "$.auth.aws.aws_profile" = 'another-profile'` can select a
different account and role from the same Identity Center login. Profiles
that reference a different SSO session require a new sign-in. AWS role credentials are
cached per login session, account, and role and renewed at request dispatch.
StackQL stores the client registration and Identity Center token in
`<approot>/aws-sso/`. On Unix, the directory is private and token files use mode
`0600`. Role credentials stay in memory. An expired Identity Center access token is refreshed when a new role
exchange needs it. Endpoint overrides for local tests go in
`aws_identity_center.oidc_endpoint` and `aws_identity_center.portal_endpoint`.

Azure defaults to the Azure Resource Manager scope with `offline_access`.
Configure `scopes` for another Azure audience, such as Microsoft Graph. Entra
issues each access token for a single resource. For a local test, set
`azure_device_code.device_authorization_url` and `token_url`.

Google defaults to the `cloud-platform` scope and requests offline access.
Use narrower `scopes` for the APIs your query calls. For a local test, set
`authorization_url` and `token_url`. Azure and Google sessions refresh
before queries and supply a bearer credential to registry-backed operations.

SDK hosts can call `Auth.BeginAWSDeviceLogin(ctx)` or
`Auth.BeginAzureDeviceLogin(ctx)`, display the returned prompt, and call
`Complete(ctx)`. Pass the AWS session back in `Auth.AWSSSOSession`. Hosts can set
`Auth.AWSSSOCacheDir` to enable persistence in a private directory under an existing
application root. Call `Auth.RevokeAWSSSO(ctx)` to remove the saved login. For Azure
and Google, call `OAuthSession.Auth(ctx)` to obtain the query credential.
