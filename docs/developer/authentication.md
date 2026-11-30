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
happen outside the plan. The host calls `BeginOAuthLogin` and `Complete` to manage the login state,
PKCE, and the code-to-token exchange through `golang.org/x/oauth2`. The code-to-token POST happens
during login, before the plan uses the resulting session. The host owns the session lifetime, and
the session keeps refresh tokens in memory.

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
   Repeat step 3 to obtain a fresh token for another run.

[Azure CLI access tokens](https://learn.microsoft.com/en-us/cli/azure/account#az-account-get-access-token)

#### Planned GetToken exchange

Each authenticated request depends on a local `GetToken` exchange at dispatch time. If the cached
access token is valid and outside the refresh window, `GetToken` delivers it immediately. Otherwise,
it refreshes the token, caches the new access token and any rotated refresh token in the session,
and delivers the new access token. Concurrent requests in the same session share one refresh.

The access token feeds directly into the request's authorization header. Tokens stay out of query
results and traces.

The refresh window defaults to 30 seconds before expiry. On HTTP 429 or 503, allow one retry
and honor `Retry-After` within the plan deadline. If the provider returns `invalid_grant`, fail
immediately and report that sign-in is required. If refresh fails, the plan reports the error
before dispatching the dependent API request.

See the [Keycloak Robot suite](../../test/robot/robot.md#keycloak-oauth-authorization-code) for the SDK login and refresh check.
