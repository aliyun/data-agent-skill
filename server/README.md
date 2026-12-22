# Data Agent MCP Server

Go 实现的 Data Agent MCP 服务。部署与客户端注册见 [安装指南](../alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md)，工具参数见 [MCP SKILL.md](../alibabacloud-data-agent-mcp-skill/SKILL.md)。

## 构建与启动

需要 **Go 1.26.10+**，以下命令在 `server/` 目录执行：

```bash
make build       # bin/data-agent-mcp-server
make dacli       # bin/dacli
make build-all   # 两个程序的 Linux amd64/arm64 制品
```

二进制不提交到 Git；Makefile 从 `git describe` 注入版本，发布前核对 `go version -m <binary>`。

先按安装指南准备配置、身份和凭证，再启动：

```bash
DATA_AGENT_CONFIG=/opt/data-agent/config.yaml \
DATA_AGENT_ENV_FILE=/opt/data-agent/server.env \
MCP_TRANSPORT=streamable-http MCP_PORT=61026 \
./bin/data-agent-mcp-server
```

默认传输为本地 `stdio`；远程使用 `streamable-http`（`/mcp`）或 `sse`（`/sse`），必须指定端口。每个进程只选择一种传输，不保证仅监听回环地址，也不内置 TLS 终止；部署方需设置可信入口和网络限制。

## 配置要点

完整字段见 [config.yaml.example](config.yaml.example)和 [.env.example](.env.example)，默认 identity／网关关闭。

- 支持覆盖的字段按 **非空进程环境 > 指定环境文件 > 当前目录 `.env` > YAML/JSON > 默认值** 加载。环境文件可补齐空变量，但显式空 `IDENTITY_SESSION_NAME_PREFIX` 保留；所有文件仍需通过密钥文件检查。建议显式指定路径，并避免工作目录遗留无关 `.env`。
- 云身份使用 SDK 默认凭证链，支持 CLI `AK/StsToken` profile；未设置 `current` 时兼容名为 `default` 的 profile，显式 `ALIBABA_CLOUD_PROFILE` 优先。远程基础身份需能 AssumeRole；静态 STS 值不会自行续期。
- SDK 首次获取会按链尝试其他来源，缓存 provider 后的刷新失败不重新选源。严格网关不回退快照，旧分析客户端保留原有快照回退；本次未改变该边界。
- 含密钥文件默认要求可信目录、进程用户拥有的普通文件及 POSIX 0600/0400 权限。过渡开关不应长期使用，详见[密钥文件要求](../alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md#secret-files)。
- 根级 `workspace_id/custom_agent_id/mode` 是业务默认值，不是权限白名单。`mode` 优先级为工具参数 > 原有组配置 > 根级 > 工具默认；空值时文件分析 `pro`、其余 `auto`，无 mode 环境变量。
- `work_mode=ANALYSIS/CHAT` 独立于分析深度，只在新会话首条消息生效，不改变确认规则。

<a id="api-key-compatibility-local-stdio-only"></a>
旧 API Key 仅兼容本地 stdio，不能与 identity 或网关共用，其真实云端认证验收仍待完成；空／null Key 不影响 SDK 路径。API Key、MCP 入站 token 和 JWT 密钥不是同一种凭证。

<a id="remote-identity-and-history-migration"></a>
<a id="multi-agent-access"></a>
### 身份与历史

| 模式 | 鉴权配置 | 角色 | 本地历史 |
| --- | --- | --- | --- |
| 原有单接入 | 一个 `identity.auth_token`、Header/JWT | `groups/default` | `identity-v2` |
| 多接入 | `identity.agents.<id>` 独立 token、Header/JWT | 共享 `identity.default_role` | `identity-v3` |

两种配置不能混用。所有远程协议请求均需鉴权；token 留在可信上游，用户 Header 由上游认证后覆盖，无效 JWT 不降级。多接入没有用户白名单或逐用户角色映射，**本地隔离不等于云端权限隔离**；v2/v3 和 Header/JWT 历史不自动合并。配置变更需重启，详见[完整配置](../alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md#multi-agent-access)及[设计说明](SPEC_MULTI_AGENT_AUTH.md)。

### 飞书 TAG

TAG 是多接入中的独立 `jwt.provider: feishu_tag`，不是旧 HS256 或单接入扩展。使用[第三份安装配置](../alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md#feishu-tag)，管理员提供可信 HTTPS JWKS、登记的完整 MCP URL 与完整 sub 精确白名单；保留平台 Bearer token，同时启用 TAG JWT 身份传递。管理员连接并共享 token，员工无需配置；飞书认证类型不能选“自托管”。

所有 HTTP/SSE 方法均校验双凭证，签名 `lark_user_id` 必需，无 Header/邮箱降级。未知 provider 启动拒绝，未授权完整 sub 返回 403；共享角色与 RoleSessionName 不能代替逐员工云 ACL。协议/历史按接入方、tenant、agent、员工和 `tag_jwt` 隔离，短期 JWT 续期不改变主体，过期协议会话不可复活。推荐 user_id 审计；缓存 STS 审计名固定于首次初始化，邮箱更新不改变 TAG 授权。契约见 [TAG SPEC](SPEC_FEISHU_TAG_AUTH.md)。

本地 TAG E2E 使用真实 main 子进程、合成 RSA JWT、本地 TLS JWKS 与 STS/Data Agent mock，保留真实云出站阻断；不等于真实飞书或 STS。现有单接入配置已另行跑通真实 STS、chinook 分析会话的创建/等待/结果，以及重启后的历史恢复，见 [验证记录](SPEC_FEISHU_TAG_AUTH.md)。TAG 实际平台 JWKS/sub/公开 URL、插件管理授权、全方法双凭证和续期仍未验收，也未证明差异员工资源权限；不据此发布或改变云权限。Python CLI 保持独立不变。

<a id="optional-metadata-gateway"></a>
### 可选网关

默认 19 个工具；`agent_gateway.enabled=true` 增加 9 个元数据工具，再开启 `data_sources_enabled=true` 增加 2 个摘要工具，后者不能单独开启。endpoint 必须是匹配 region 的官方公网 DMS 主机名。

摘要可见性来自 RAM/STS 身份，不是聊天用户数据库 ACL；网关不提供 SQL 执行、写入或行列权限保护，其 UUID 不能用作分析数据库 ID。参数与权限见[工具协议](../alibabacloud-data-agent-mcp-skill/SKILL.md#gateway-metadata-tools-9-base--2-p2b-optional)和 [RAM 说明](../alibabacloud-data-agent-mcp-skill/references/ram-policies.md)。

<a id="server-and-request-logs"></a>
<a id="performance-log"></a>
## 日志与等待

普通日志默认写 stderr，stdout 保留给 stdio；文件日志和性能采样独立启用：

| 设置 | 默认／用途 |
| --- | --- |
| `DATA_AGENT_LOG=1` | 启用文件日志，默认 `~/.data-agent/server.log` |
| `DATA_AGENT_LOG_FILE / DATA_AGENT_LOG_MAX_BYTES` | 覆盖路径／单文件大小，默认 64 MiB；路径不启用开关 |
| `DATA_AGENT_LOG_REQUESTS` | `basic/full/off`；远程默认 basic，stdio 默认 off |
| `DATA_AGENT_PERF_LOG=1` | 启用性能采样，默认 `~/.data-agent/perf.log` |
| `DATA_AGENT_PERF_LOG_FILE / DATA_AGENT_PERF_LOG_INTERVAL` | 覆盖路径／间隔，默认 30 秒 |
| `DATA_AGENT_DEBUG_SSE=1` | 有界诊断元数据，不输出原始 SSE 载荷 |
| `DATA_AGENT_WAIT_CAP` | 阻塞等待上限，默认 55 秒 |

- 日志保留当前文件和最多 7 个日期备份，单条超大记录可能超限。每文件一个进程，不叠加外部轮转，两类日志路径不能重叠；用 `tail -F` 跟随轮转。
- 普通日志新文件为 0600，拒绝符号链接和 POSIX 宽权限已有文件；性能日志不具备同等已有文件检查，路径、所有者和权限需另行检查。
- 普通文件日志启动失败会退出，运行中写失败回退 stderr；性能采样写失败丢弃该次样本，下周期重试。保留进程 stderr。
- `full` 仅额外记录允许的布尔控制项和枚举值，不记录业务问题、消息、自由文本或链接。性能 JSON 记录 runtime/process/host/MCP/租户指标，不记录业务参数或凭证。
- 租户初始化失败会记录请求 ID、接入方／主体、目标角色、region、STS endpoint、会话目录与运行 UID；凭证失败额外包含 `credential_stage`、错误类别及可安全提取的 STS Code/RequestId，不输出原始 SDK 错误或凭证。`base_credential` 表示基础凭证失败，`sts_provider_init` 表示角色 provider 构造失败，`sts_assume_role` 表示取角色凭证失败；`reason=storage_ownership` 表示目录校验失败。新增租户上下文日志遵守 `log.requests=off`，客户端错误文案保持不变。
- 代理读超时应大于等待上限，SSE 关闭缓冲。`timeout` 不等于分析失败；断连、DELETE 或停止本地监控不保证云端任务取消，未知发送结果不得自动重放。

<a id="verify"></a>
## 测试与验证

本地测试使用合成凭证和本地上游，不调用真实云端：

```bash
go test -count=1 ./...
go test -race -count=1 ./...
go vet ./...
go mod verify
go test -count=1 -v -run '^TestInstallation' .
```

手动验证前，在可信环境注入 `AILY_TOKEN` 和用户身份（`AILY_USER/AILY_EMAIL` 或已签发 `AILY_JWT`）：

```bash
./bin/dacli --url http://127.0.0.1:61026/mcp tools
./bin/dacli --url http://127.0.0.1:61026/mcp workspaces
./bin/dacli --url http://127.0.0.1:61026/mcp dbs
```

`dacli` 仅支持 Streamable HTTP 和固定 `x-aily-token/user/email/jwt`；`--config` 只读旧 `identity.auth_token`，不加载服务端 `.env`、别名或选择多接入 profile。不支持 TAG 双凭证；自定义 Header/Bearer 使用兼容客户端，不能通过删除无效 JWT 绕过拒绝，也不能用 dacli 代替真实飞书联调。

随后创建授权的只读查询，核对实际结果、状态与历史；部署方可重启后复核持久化恢复，需要报告时再确认渲染并检查下载文件。

2026-12-15 验证结果：全量 10 个 Go 包、571 个顶层测试通过，无失败或跳过；race、vet 和构建通过，安装子进程端到端重复 3 轮、关键鉴权/隔离/续期重复 5 轮通过。现有单接入还完成真实云端分析的创建、等待、结果、历史及重启恢复；新 TAG 的本地验证不等于真实飞书验收。详情见 [TAG 验证记录](SPEC_FEISHU_TAG_AUTH.md)。

自动化及有界云端测试不能替代生产验收，发布要求见[上线前检查](../alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md#release-checklist)，原多接入覆盖见[验证记录](SPEC_MULTI_AGENT_AUTH.md#13-验证记录与边界2026-12)。
