# Data Agent MCP Server 安装与配置

安装 Skill 只提供工具使用说明，**不会安装、启动或自动注册 MCP Server**。需要部署服务，再在客户端注册 MCP；远程接入推荐 Streamable HTTP，本地单用户使用可选 stdio。

以下路径、ID、角色和密钥占位值均需替换。本文示例适用于包含多接入功能的新构建，不保证旧发行二进制已包含该功能。

<a id="mcp-server-setup-required-for-all-runtimes"></a>
## 1. 准备服务与云凭证

Skill 不附带源码或二进制。可取得对应平台的服务二进制，或在源码仓库构建（Go **1.26.10+**）：

```bash
cd /absolute/path/to/repository/server
make build
# 需要手动验证客户端时再执行
make dacli
```

产物分别为 `bin/data-agent-mcp-server`、`bin/dacli`。独立安装 Skill 时没有仓库的 `server/` 目录，应由部署方提供二进制，不能直接使用上述构建路径。

若通过本 Skill 的 `scripts/select-binary.sh` 启动，其查找顺序为 `DATA_AGENT_SERVER_BIN` → Skill 的 `assets/bin/` → 源码仓库的 `server/bin/`；每个目录优先平台后缀文件，再查普通文件名。推荐直接设置二进制绝对路径，避免误用旧构建。

<a id="credentials"></a>
<a id="permission-requirements"></a>
服务通过阿里云 SDK 默认凭证链获取云凭证，推荐实例角色或工作负载身份。使用环境凭证时，设置 `ALIBABA_CLOUD_ACCESS_KEY_ID`、`ALIBABA_CLOUD_ACCESS_KEY_SECRET`；临时 STS 凭证还需 `ALIBABA_CLOUD_SECURITY_TOKEN`。不要用占位 AK/SK 覆盖原本可用的角色凭证；静态 STS 环境变量不会自行续期，也不要假设阿里云 CLI 配置会自动加载。

远程模式的基础身份需要对目标角色具有 `sts:AssumeRole` 权限，目标角色需信任该身份，并具备所需 API 与数据访问权限。详见 [RAM 权限说明](ram-policies.md#identity-roles-and-source-credentials)。**云凭证、入站 auth token、JWT 签名密钥是三类不同配置。**

<a id="configuration"></a>
<a id="multi-tenant-identity-mode-required-remotely"></a>
<a id="multi-agent-access"></a>
## 2. 多接入配置

将以下内容保存为服务端 `config.yaml`。`workspace_id / custom_agent_id / mode` 位于根级，所有接入方共用；`agents` 只配置接入鉴权和审计。所有鉴权通过的用户共用 `default_role`，本期不支持 `role_bindings`、用户白名单或逐用户角色映射。

```yaml
region: cn-hangzhou
workspace_id: "<workspace-id>"
custom_agent_id: ""              # 空值使用后端内置智能体
mode: ""                       # 可选 auto/lite/pro/ultra

identity:
  enabled: true
  require_identity: true
  namespace: production
  max_tenants: 128
  default_role:
    role_arn: "acs:ram::<account-id>:role/<default-role>"
  agents:
    aily_sales:
      auth_token_env: SALES_MCP_TOKEN
      token_format: raw
      headers:
        token: x-aily-token
        user: x-aily-user
        email: x-aily-email
      jwt:
        enabled: true
        secret_env: SALES_JWT_SECRET
        header: x-aily-jwt
        token_format: raw
      session_name_claim: user_id
      session_name_prefix: sales
    portal_finance:
      auth_token_env: FINANCE_MCP_TOKEN
      token_format: bearer
      headers:
        token: Authorization
        user: X-Portal-User
        email: X-Portal-Email
      jwt:
        enabled: false
      session_name_claim: user_id
      session_name_prefix: finance
```

<a id="environment-variables"></a>
通过进程环境或服务端 `.env` 注入 `SALES_MCP_TOKEN`、`FINANCE_MCP_TOKEN`、`SALES_JWT_SECRET`。它们是本例引用的变量名，不是固定内置变量；token 变量名须为大写且以 `_TOKEN` 结尾，签名密钥变量以 `_SECRET` 结尾。实际值不得提交到仓库。

- 每个接入方一个 token，值必须全局唯一；同一 Header 名可以对应多个不同 token。也可用明文 `auth_token` 代替 `auth_token_env`，但二者互斥；`jwt.secret` 与 `secret_env` 同样互斥。引用变量缺失或为空会阻止启动，服务端 YAML 不展开 `${VAR}`。
- `raw` 接收 token 本体；`bearer` 接收 `Bearer <token>`，方案名大小写不敏感，中间一个空格。配置中不存前缀。JWT 的格式独立配置，`jwt.secrets` 可提供本接入方内的额外验签密钥。
- JWT 必须满足 HS256、有效期和用户身份要求。有效 JWT 优先于普通用户 Header；JWT Header 完全缺失时可使用可信用户 Header，存在但为空、无效或过期则拒绝。若必须校验签名来源，设置 `jwt.required_claims: {tenant_id: "<tenant-id>", agent_id: "<agent-id>"}`；两项需同时精确配置，此时 JWT 不得缺失。
- JWT 关闭时必须配置用户或邮箱 Header；已配置的 JWT Header 若仍被传入会被拒绝。只有 token、没有用户身份也不能调用服务。上游必须认证最终用户、覆盖可伪造的身份 Header，且不能向最终用户下发平台 token。
- `namespace` 是稳定的部署隔离标识，省略默认 `default`；接入方名称用于隔离会话，不是 JWT 的 `agent_id` 或后端 `custom_agent_id`。名称均为 1–64 位小写字母、数字、下划线、连字符，首位为字母或数字。审计前缀省略时使用接入方名称，显式空字符串表示无前缀。
- 显式工具参数可覆盖业务默认值，但不能改变角色或提升权限。根级 `mode` 为空时，文件分析默认 `pro`、其他会话默认 `auto`；没有 mode 环境变量。`DATA_AGENT_WORKSPACE_ID / DATA_AGENT_CUSTOM_AGENT_ID` 可覆盖对应根级 YAML。

<a id="identity-scopes-and-trust"></a>
## 3. 兼容原有单接入配置

**不配置 `identity.agents` 时，原单接入配置保持原行为。** 例如下方身份段使用可信用户 Header；根级业务参数与前例相同。通过 `IDENTITY_AUTH_TOKEN` 注入平台 token。

```yaml
identity:
  enabled: true
  require_identity: true
  auth_token: ""
  headers:
    token: x-aily-token
    user: x-aily-user
    email: x-aily-email
  default:
    role_arn: "acs:ram::<account-id>:role/<default-role>"
```

原 `groups/default`、JWT、`aily` / `shared_secret` 别名及原环境变量继续兼容。组内业务默认值仍优先于根级默认值；这些默认值不是权限限制。

| 单接入字段 | 规则 |
| --- | --- |
| `auth_token` | 每次请求校验；环境变量覆盖顺序为 `IDENTITY_AUTH_TOKEN` > `IDENTITY_SHARED_SECRET` > `AILY_SHARED_SECRET` > 文件配置 |
| `headers.token/user/email` | 省略分别使用 `x-aily-token/user/email` |
| `jwt.enabled/secret/secrets/header` | HS256；默认 Header `x-aily-jwt`，接收无 Bearer 前缀的 token；`IDENTITY_JWT_SECRET` 覆盖单密钥，`IDENTITY_JWT_SECRETS` 追加轮换密钥 |
| `groups.<name>` | `users` 按已验证的用户 ID／邮箱匹配；携带 `role_arn` 及可选 `workspace_id/custom_agent_id/mode`；多个组匹配会拒绝 |
| `default` | 可选，供未命名匹配的已验证用户使用；没有匹配或默认角色时拒绝 |
| 映射的 `tenant_id/agent_id` | 所有 groups/default 必须全部无作用域，或全部提供精确非空二元组；后者要求匹配的 JWT，不能使用 Header 身份；拒绝混用、部分配置和通配符 |
| `session_name_claim` | 默认 `user_id`；还可选 `email/enterprise_email/employee_no/tenant_id/agent_id`，只影响 STS 审计，不决定角色 |
| `session_name_prefix` | 省略使用 `aily`，显式空值无前缀；`IDENTITY_SESSION_NAME_PREFIX` 可覆盖，空值有意义 |

启用 JWT 后，完全缺失 JWT Header 时，无作用域映射仍允许可信 Header；存在但为空、无效或过期的 JWT 不降级，有效 JWT 优先于普通身份 Header。JWT 关闭时拒绝 JWT Header。Header 路径缺少审计 claim 时可回退用户 ID／邮箱；JWT 路径显式选择的非默认 claim 必须存在，只有默认 user_id 可回退 email。额外签名密钥在同一个接入域内具有同等权限，不提供独立签名方隔离。

启用多接入时，应**整体替换旧 identity 段**，不能混入旧的 auth_token、headers、jwt、groups/default 或 identity 级审计字段；移除旧 `IDENTITY_AUTH_TOKEN / IDENTITY_SHARED_SECRET / AILY_SHARED_SECRET / IDENTITY_JWT_SECRET / IDENTITY_JWT_SECRETS` 非空环境变量，以及任何已设置的 `IDENTITY_SESSION_NAME_PREFIX`。不要把旧用户白名单或多角色配置自动折叠成共享角色，这会改变授权范围。

<a id="api-key-compatibility--local-stdio-only"></a>
旧 API Key 仅兼容本地 stdio：`DATA_AGENT_API_KEY` 非空时不得启用 identity 或 gateway，HTTP/SSE 不支持。该路径的真实云端认证尚未验收，不作为推荐接入方式。

<a id="option-1-streamable-http-recommended"></a>
## 4. 启动服务并注册客户端

对支持环境覆盖的字段，配置加载顺序为非空进程环境 > 指定环境文件 > 当前目录 `.env` > YAML/JSON > 默认值。指定环境文件缺失时仍尝试当前目录 `.env`；环境文件可补齐空变量，但显式空 `IDENTITY_SESSION_NAME_PREFIX` 保留，所有文件仍须通过密钥文件检查。未显式指定配置时，依次查找 `./config.yaml`、`~/.data-agent/config.yaml`、`~/.data-agent/config.json`。建议明确路径，并避免工作目录遗留无关 `.env`：

```bash
export DATA_AGENT_CONFIG=/opt/data-agent/config.yaml
export DATA_AGENT_ENV_FILE=/opt/data-agent/server.env
export MCP_TRANSPORT=streamable-http
export MCP_PORT=61026
/opt/data-agent/data-agent-mcp-server
```

这里假定已将二进制、配置及凭证文件放到对应位置，并确认示例端口空闲。服务路径为 `/mcp`；SSE 客户端可改为 `MCP_TRANSPORT=sse`，使用 `/sse`。服务对外可达时应通过可信入口和 TLS 保护，不能只凭 localhost 示例就假定服务仅监听回环地址。

<a id="claude-code-setup"></a>
<a id="openclaw--hosted-runtime-setup"></a>
### 客户端注册与身份传递

Claude Code 项目级配置放在项目根目录 `.mcp.json`，用户级注册使用 `claude mcp add` / `add-json --scope user`（存于 `~/.claude.json`），**不是 `.claude/settings.json`**。项目配置需按客户端要求批准；安装或软链接 Skill 不会自动注册 MCP。参见 [Claude Code 官方说明](https://code.claude.com/docs/en/mcp#mcp-installation-scopes)。

以下是前例门户接入方的项目级配置，适用于可信上游或授权运维验证；客户端进程需获得对应 token 和真实用户 ID，不需要 JWT 签名密钥：

```json
{
  "mcpServers": {
    "data-agent": {
      "type": "http",
      "url": "http://127.0.0.1:61026/mcp",
      "headers": {
        "Authorization": "Bearer ${FINANCE_MCP_TOKEN}",
        "X-Portal-User": "${MCP_USER_ID}"
      }
    }
  }
}
```

这里的 `${VAR}` 由 Claude Code 展开，与服务端 YAML 的环境引用机制不同。共享门户必须按实际调用用户传递身份，不能给所有人固定同一个 ID；凭证须随 initialize、通知以及所有 GET/POST/DELETE 请求发送，只有 URL 不足以接入。其他客户端按自身格式配置同等 URL 和 Header；托管客户端的地址必须从其运行环境可达，不能指向用户电脑的 localhost。

<a id="option-2-stdio-client-launches-the-binary"></a>
### 可选：本地 stdio

stdio 由客户端直接启动二进制，只代表本地进程的 SDK 身份，不提供远程用户角色授权。另备不含 identity 段的本地配置，仅设置 region 和所需根级业务参数；例如：

```bash
claude mcp add --scope user \
  --env MCP_TRANSPORT=stdio DATA_AGENT_CONFIG=/opt/data-agent/local.yaml DATA_AGENT_ENV_FILE=/opt/data-agent/server.env \
  --transport stdio data-agent -- /opt/data-agent/data-agent-mcp-server
```

## 5. 验证连接

重启或重载客户端，通过 MCP 管理界面确认连接，再执行 `tools/list`。默认应有 19 个工具；工具可见只证明接入正常，不证明云端角色或数据权限正确。随后用已授权的只读调用验证云端权限，不能为得到成功结果临时扩大权限。

`dacli` 只支持 Streamable HTTP，固定使用 `x-aily-token/user/email/jwt`，不支持多接入 `--config` 选择或自定义 Header。兼容这些 raw Header 的接入方，可在可信环境注入 `AILY_TOKEN` 和 `AILY_USER/AILY_EMAIL` 或 `AILY_JWT` 后验证；`AILY_JWT` 是已签发 JWT，不是签名密钥：

```bash
/absolute/path/to/dacli --url http://127.0.0.1:61026/mcp tools
```

`dacli --config` 仅读取旧单接入 YAML/JSON 的 `identity.auth_token`，不合并 `aily/shared_secret` 别名、不加载服务端 `.env` 或签发 JWT；多接入不通过它选择 token，门户 Bearer 示例应使用上面的兼容 MCP 客户端。

| 现象 | 优先检查 |
| --- | --- |
| 找不到二进制或没有工具 | 二进制路径、执行权限、是否完成 MCP 注册，而不只是安装 Skill |
| 启动配置失败 | 新旧身份字段混用、缺少密钥变量、重复 token、default_role 缺失、Header 冲突 |
| HTTP 401 | token、用户身份、JWT 格式/有效期/来源约束；不要删除错误 JWT 自动重试 |
| HTTP 400 | 重复 Header、额外凭证通道或协议格式错误 |
| HTTP 403 / 工具权限错误 | 单接入角色映射，或云端 RAM/数据权限；二者不是同一种失败 |
| HTTP 404 / 429 | 协议会话归属/过期，或资源限额；重新初始化不代表可以切换身份 |

<a id="optional-agentic-metadata-gateway"></a>
## 6. 可选能力与必要运维约束

网关默认关闭。设置 `agent_gateway.enabled: true` 时还需显式设置匹配 region 的官方公网域名 `agent_gateway.endpoint`，如 `dms.cn-hangzhou.aliyuncs.com`；没有额外网关 token。基础网关增加 9 个工具（总计 28）；再开启 `data_sources_enabled: true` 增加 2 个摘要工具（总计 30），后者不能单独开启。摘要可见性取决于当前 RAM/STS 角色，不是聊天用户的数据库 ACL；启用前须接受该范围。

工具参数、响应及使用流程见 [运行时工具说明](../SKILL.md#gateway-metadata-tools-9-base--2-p2b-optional)，权限要求见 [网关 RAM 说明](ram-policies.md#agentic-metadata-gateway-p0-authorization-validation-pending)。同角色用户共享云端权限，本地会话隔离不等于云端行级隔离。

<a id="secret-files"></a>
### 密钥文件与日志

优先通过受管环境注入密钥。含真实密钥的 YAML/JSON/`.env` 在 POSIX 下默认须为进程用户拥有的普通文件，权限 0600/0400，父目录可信；符号链接不支持，Windows 未验证等价 ACL 时拒绝文件密钥。`DOTENV_UNSAFE_FILES_ALLOW=1` 仅能由进程环境临时启用，不能在 `.env` 中自行放宽，且不会关闭父目录和不可写检查；不建议长期使用。

<a id="observability"></a>
日志默认写 stderr；启用 `DATA_AGENT_LOG=1` 后写文件，可用 `DATA_AGENT_LOG_FILE` 指定路径。`DATA_AGENT_LOG_REQUESTS` 支持 basic/full/off（远程默认 basic，stdio 默认 off）；full 可能包含业务问题，仅用于授权诊断。stdout 保留给 stdio 协议。User-Agent 由服务自动生成，无需传入启动参数。

<a id="local-history-and-explicit-migration"></a>
### 历史与重启

旧单接入使用 `identity-v2`，多接入使用 `identity-v3`，后者包含接入方身份；不同用户、接入方及 Header/JWT 路径的历史不自动合并。修改配置或密钥需重启，客户端重新 initialize；接入方改名会改变历史归属，不得将旧名称分配给无关调用方。没有自动历史迁移：管理员应先备份、核实归属后再处理，不能手建 owner 标记或共享目录认领数据。

<a id="remote-http-limits-and-protocol-lifecycle"></a>
### 远程请求限额

下列字段位于 `http`，省略采用默认值，零或负数无效；单主体/会话限额不得超过总限额。

| 字段 | 默认值 | 含义 |
| --- | --- | --- |
| max_request_bytes / max_header_bytes | 1048576 / 65536 | 请求体 / Header 字节上限 |
| read_header_timeout_seconds / read_body_timeout_seconds | 5 / 10 | Header / 请求体读取超时，不是工具执行时限 |
| idle_timeout_seconds / session_idle_timeout_seconds | 60 / 1800 | 空闲连接 / 无活动协议会话回收时间 |
| max_sessions / max_sessions_per_principal | 4096 / 64 | 全局 / 单主体协议会话数 |
| max_inflight_requests / max_inflight_per_session | 256 / 8 | 全局 / 单会话并发请求数 |
| max_stream_lifetime_seconds | 3600 | 流连接及单次调度的生命周期，JWT 到期可提前终止 |

`identity.max_tenants` 默认 128，包含所有接入方的缓存 Tenant 与初始化预约，不因关闭协议会话释放，也不按接入方倍增。客户端/代理超时应大于服务等待上限（默认 55 秒，可用 `DATA_AGENT_WAIT_CAP` 调整）；连接中断或 DELETE 不保证远端分析已取消，未知发送结果不得自动重放。

<a id="post-remediation-release-gate--not-yet-verified"></a>
<a id="release-checklist"></a>
### 上线前确认

2026-12 的多接入回归已覆盖本地全量测试／race／vet、HTTP/SSE/stdio 主程序链路、旧配置与历史兼容，以及真实双接入 `pro` 报告和 `lite` 查询；这些结果只适用于当次构建与授权测试范围。**业务结果还需独立核对，链路通过不等于内容全部正确或生产验收。**

部署前仍须验证实际客户端的全方法鉴权与 JWT 续期、SDK/STS 凭证生命周期、适用的允许／拒绝资源边界及原分析流程。本地 API Key 真实云端认证、不同角色的差异权限、实际平台渲染等不能由同角色双接入测试代替；未完成适用验收前不要宣称生产权限隔离成立，必要时保持可选网关关闭。

源码维护者应针对实际发布制品执行 `go test ./...`、`go test -race ./...`、`go vet ./...`、`go mod verify`、`govulncheck ./...`，核实 `go version -m`，并对 Server、dacli 及各平台二进制执行 `govulncheck -mode=binary` 和适用的有界 fuzz 检查；保留结果，不能用历史云端成功或旧二进制代替本次验收。
