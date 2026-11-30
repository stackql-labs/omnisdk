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

#### Set up three-legged OAuth with Keycloak and StackQL

1. Start a local Keycloak server with Docker.

   ```sh
   docker run --rm -p 127.0.0.1:8080:8080 \
     -e KC_BOOTSTRAP_ADMIN_USERNAME=admin \
     -e KC_BOOTSTRAP_ADMIN_PASSWORD=admin \
     quay.io/keycloak/keycloak:26.8.2 start-dev
   ```

2. Sign in to the local admin console at `http://127.0.0.1:8080/admin`. Create a realm named
   `omni-test`, a test user with a password, and an OpenID Connect client named `stackql`.
   Enable **Standard flow**, disable **Client authentication**, require **S256** PKCE, and set
   the valid redirect URI to `http://127.0.0.1:8765/callback`.
3. In StackQL's `--auth` configuration, replace `<provider>` with the provider name and use
   the following settings. For a Keycloak smoke test, the Robot fixture supplies a provider
   that queries Keycloak UserInfo.

   ```json
   {
     "<provider>": {
       "type": "interactive",
       "authorization_url": "http://127.0.0.1:8080/realms/omni-test/protocol/openid-connect/auth",
       "token_url": "http://127.0.0.1:8080/realms/omni-test/protocol/openid-connect/token",
       "client_id": "stackql",
       "redirect_uri": "http://127.0.0.1:8765/callback",
       "scopes": ["openid"]
     }
   }
   ```

4. Run `AUTH LOGIN <provider> INTERACTIVE;`. Open the URL StackQL prints and sign in as the test
   user. Run the authenticated query in the same StackQL session. StackQL checks the session
   token before each query and refreshes it when needed.

[Keycloak Docker setup](https://www.keycloak.org/getting-started/getting-started-docker)

#### Use a three-legged OAuth token with omnicli

Browser login and refresh require an OAuth host. `omnicli` accepts the host's access token
as a bearer credential for one run. For the Keycloak setup above, use the SDK host to obtain
the token, then supply it to the CLI through the environment.

```sh
./build/omnicli doc-run /path/to/registry 'stackql_unstable_<provider>.<service>.<resource>' \
  '{"auth_by_provider":{"<provider>":{"type":"bearer","credentialsenvvar":"OMNI_OAUTH_ACCESS_TOKEN"}}}'
```

Set `OMNI_OAUTH_ACCESS_TOKEN` to the access token. Replace the registry path, resource address,
and provider key with your values. Add required resource inputs under `params`.

For a concrete example with an existing Azure account, Azure CLI can act as the OAuth host.
The signed-in user needs permission to read the storage resources.

```sh
az login
AZURE_OIDC_TOKEN="$(az account get-access-token --resource https://management.azure.com/ --query accessToken -o tsv)" \
  ./build/omnicli blob-audit-shallow-azure-auth \
  --auth '{"type":"bearer","credentialsenvvar":"AZURE_OIDC_TOKEN"}'
```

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
