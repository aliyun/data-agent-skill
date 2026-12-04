# CLI Authentication Guide

This document applies to the **Python CLI skill**, not the Go MCP Server. MCP ingress tokens and JWT profiles are configured separately in the [MCP installation guide](../../alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md).

## Authentication selection

After resolving configuration and the selected credentials-file entry, the client selects one channel:

| Priority | Channel | Selected when |
| --- | --- | --- |
| 1 | `custom_headers` | A nonempty custom Header mapping is configured |
| 2 | `api_key` | An API Key is configured and no custom Headers are selected |
| 3 | `credential_file` | The selected file profile supplies AK/SK |
| 4 | `default_credential_chain` | None of the above applies; delegate credential resolution to the Alibaba Cloud SDK |

Nonempty explicit/environment values take precedence over the **same field** from the file. Channel priority is separate: a file profile's custom Headers still take precedence over an environment API Key. Do not leave unrelated authentication settings active when switching accounts or channels.

The credentials file is resolved before channel selection. An explicitly configured missing file, malformed file or invalid profile selector is an error even when an API Key or custom Headers are also supplied. The implicit default file is skipped only when it is absent.

## SDK default credential chain

Prefer the SDK default chain for normal AK/STS use, especially refreshable instance or workload identities. The implementation delegates to `alibabacloud_credentials.client.Client`; provider behavior follows the installed SDK, not a handwritten credential-file parser.

For SDK environment credentials, use `ALIBABA_CLOUD_ACCESS_KEY_ID` and `ALIBABA_CLOUD_ACCESS_KEY_SECRET`; temporary credentials also require `ALIBABA_CLOUD_SECURITY_TOKEN`. Do not assume a CLI profile is imported automatically or that static STS values renew themselves. See the [SDK credential-chain documentation](https://help.aliyun.com/document_detail/378659.html).

## API Key

Set `DATA_AGENT_API_KEY` through a trusted secret mechanism, or supply `api_key` in the selected credentials-file profile. Obtain keys from the [Data Agent console](https://agent.dms.aliyun.com/cn-hangzhou/api-key).

API Key calls use `x-api-key`, without AK/SK request signing. The API Key route handles supported session, message, workspace, custom-agent and file actions; it is not limited to file analysis, but it is **not feature-equivalent to the SDK/DMS channel**. Unsupported DMS operations must not be worked around by silently changing identities.

For API Key plus a custom agent, the send flow pre-creates the session before sending the first message. Endpoint routing and current limitations are described below.

## Custom Header channel

This channel calls operator-provided per-action gateways. It is not the MCP Server's multi-access configuration and does not make the Python CLI an MCP client.

| Variable / file field | Format |
| --- | --- |
| `DATA_AGENT_CUSTOM_HEADERS` / `custom_headers` | JSON object mapping Header names to values; all values must be treated as secrets |
| `DATA_AGENT_ACTION_ENDPOINTS` / `action_endpoints` | JSON object mapping exact API Action names, such as `SendChatMessage`, to full endpoint URLs |

Configure a mapping for **each action that will be called**. Custom Headers require an action-endpoint mapping; an unmapped action fails with `UnsupportedAuthMode`. There is no fallback to the generic `DATA_AGENT_ENDPOINT` or another identity. Supply complete HTTPS URLs for trusted gateways; do not place credentials in URLs.

These fields are configured by environment or credentials file; there are no dedicated CLI authentication flags. Sending is not assumed idempotent: an ambiguous transport failure is not permission to resend the message.

**Current boundary:** the separate SSE client still branches on API Key versus SDK credentials, not custom Headers. Custom-header request support therefore does not establish full `db/file/attach` streaming support. Verify the specific operation and gateway rather than advertising the channel as a drop-in replacement for SDK analysis.

## Credentials file

Use a protected JSON file when a local workflow needs explicit account/environment selection. It is independent of SDK-managed credential files.

### Location and format

- Explicit path: `DATA_AGENT_CREDENTIALS_FILE`.
- Implicit default: `~/.data-agent-credentials.json`; skipped if absent.
- Top level: environment; second level: profile name.
- A profile must provide `custom_headers`, `api_key`, or both `access_key_id` and `access_key_secret`. It need not include AK/SK when using one of the other channels.

```json
{
  "default": {
    "sdk-account": {
      "access_key_id": "<access-key-id>",
      "access_key_secret": "<access-key-secret>"
    },
    "api-key-account": {
      "api_key": "<api-key>"
    }
  }
}
```

These are placeholders, not usable credentials. Keep the file private (for example, POSIX `0600`) and outside version control; prefer SDK-managed identities for long-running services.

### Selection

| Variable | Default | Meaning |
| --- | --- | --- |
| `DATA_AGENT_CREDENTIALS_FILE` | Implicit path above | File location |
| `DATA_AGENT_CREDENTIALS_ENV` | `default` | Environment key |
| `DATA_AGENT_CREDENTIALS_PROFILE` | `default` | Profile key |

```bash
export DATA_AGENT_CREDENTIALS_FILE="$HOME/.data-agent-credentials.json"
export DATA_AGENT_CREDENTIALS_ENV=default
export DATA_AGENT_CREDENTIALS_PROFILE=sdk-account
```

When the requested environment key is `default` but absent, a single available environment is selected automatically; the same rule applies to a missing `default` profile within the selected environment. This depends on the selector **value**, even if `default` was explicitly set. Other missing keys and ambiguous choices fail instead of silently selecting a different identity.

## Endpoint routing

| Channel | Route |
| --- | --- |
| SDK / file AK/SK | Data Agent host defaults to `dms.<region>.aliyuncs.com`; `DATA_AGENT_ENDPOINT` or `--endpoint` overrides it |
| API Key control plane | Defaults to `dataagent-<region>.aliyuncs.com/apikey`; use `DATA_AGENT_ENDPOINT` / `--endpoint` |
| API Key messages and stream | Defaults to `dataagent-stream-<region>.aliyuncs.com/apikey`; use `DATA_AGENT_STREAM_ENDPOINT` / `--stream-endpoint` |
| Custom Headers | Only the URL mapped for the action in `action_endpoints` |
| DMS Enterprise discovery | Separate `DATA_AGENT_DMS_ENTERPRISE_ENDPOINT`; not covered by the generic Data Agent endpoint override |

For API Key requests dispatched by the main API client, an explicit action-endpoint entry overrides the normal control/data-plane route. The separate SSE client's `GetChatContent` path uses the stream endpoint; configure that as well rather than assuming the action map covers streaming. SDK requests ignore the API Key stream override.

Current table-discovery limitation: `ls --db-id` uses a method that only accepts `default_credential_chain`; the guard also rejects credentials-file AK/SK, not just API Key. Do not infer authentication feature parity from successful workspace or session calls.

## Check the active channel

From the Python skill directory with its virtual environment active:

```bash
PYTHONPATH=scripts python3 -c 'from data_agent.config import DataAgentConfig; print(DataAgentConfig.from_env().to_dict()["auth_type"])'
```

This loads configuration without querying cloud data and prints only the channel name. Do not print Header values, credential-file contents or full configuration dictionaries in troubleshooting output. An existing malformed credential configuration can still make this command fail.

## Permissions

RAM API authorization and DMS/Data Agent data access are separate. A successful API call or metadata list is not proof of table permissions; review [RAM-POLICIES.md](RAM-POLICIES.md) and [PERMISSIONS.md](PERMISSIONS.md). Do not automatically grant broad policies, change accounts or reroute requests to bypass a permission error.
