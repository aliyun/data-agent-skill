# Alibaba Cloud Data Agent MCP Skill

通过 MCP 工具发现数据、执行分析并获取报告。本目录只含 Skill 说明和启动器，**安装 Skill 不会自动部署或注册 MCP Server**；源码在 [`server/`](../server/)。

## 安装与接入

1. **准备二进制**：在完整仓库根目录执行 `make -C server build dacli`（Go 1.26.10+），或由部署方提供二进制。
2. **配置身份与权限**：按 [INSTALLATION.md](references/INSTALLATION.md)准备云凭证、配置和所需 RAM／数据权限。
3. **注册客户端**：根据下表选择传输，再按[注册示例](references/INSTALLATION.md#claude-code-setup)连接。

| 传输 | 用途 | 入口 |
| --- | --- | --- |
| `stdio` | 客户端在本机启动子进程 | 标准输入／输出 |
| `streamable-http` | 常驻服务，推荐远程接入 | `/mcp` |
| `sse` | 兼容 SSE 客户端 | `/sse` |

启动器查找顺序：`DATA_AGENT_SERVER_BIN` → Skill 的 `assets/bin/` → 仓库的 `server/bin/`；目录内优先平台后缀文件。它只执行已有二进制，不自动编译，建议显式指定绝对路径。

<a id="local-stdio"></a>
### 本地 stdio

使用独立本地配置，不启用远程 identity。客户端启动的进程需能访问 SDK 凭证，并显式指定配置路径，避免依赖工作目录。完整命令见 [本地注册示例](references/INSTALLATION.md#option-2-stdio-client-launches-the-binary)。

stdio 只代表一个本地进程身份，不区分聊天用户。旧 API Key 仅兼容此模式，不能同时启用 identity 或网关；其真实云端验收仍待完成。

<a id="multi-agent-access"></a>
### 远程单接入与多接入

| 模式 | 鉴权 | RAM 角色 | 本地历史 |
| --- | --- | --- | --- |
| 原有单接入 | `identity.auth_token`、一组 Header/JWT | `groups/default` 用户映射 | `identity-v2` |
| 多接入 | `identity.agents.<id>` 独立 token、Header/JWT | 共享 `identity.default_role` | `identity-v3` |

两种配置不能混用，历史不会自动迁移。多接入支持 raw/Bearer，根级 `workspace_id/custom_agent_id/mode` 是共享业务默认值，不放进 agent。

所有 HTTP/SSE 请求都需平台 token 和有效用户身份，不能只填 URL。token 由可信上游保管，上游负责认证用户并覆盖自报 Header；无效 JWT 不降级重试。共享角色和本地隔离不提供逐用户云端权限；完整示例与网络、密钥文件要求见 [多接入配置](references/INSTALLATION.md#multi-agent-access)。

<a id="verify"></a>
## 验证

按以下顺序检查，不能只看握手或 `completed` 状态：

```text
tools/list → 发现工作空间和数据源 → 用最新元数据创建 lite 会话
→ wait_result → result 核对实际数据 → 按需 list_files 获取报告
```

- 默认 19 个工具；基础元数据网关开启后 28 个，再开启数据源摘要为 30 个。网关默认关闭，不提供 SQL 执行或额外数据权限。
- 默认等待上限 55 秒；`timeout` 不等于分析失败，沿用同一会话等待，不重复创建。
- `auto_confirm` 只覆盖计划／SQL，网页报告需用户明确批准。
- 多接入还需验证协议 ID、结果和本地历史不能串用。

`dacli` 可用于[手动验证](../server/README.md#verify)，但仅支持 Streamable HTTP 和固定 Aily Header；不支持自定义 Header/Bearer 或多接入配置选择。

## 参考文档

- [INSTALLATION.md](references/INSTALLATION.md)：配置、注册、兼容性及[上线前检查](references/INSTALLATION.md#release-checklist)。
- [SKILL.md](SKILL.md)：工具参数、返回值和分析流程。
- [ram-policies.md](references/ram-policies.md)：RAM 与数据权限边界。
- [server/README.md](../server/README.md)：构建、日志和测试。

[Apache License 2.0](../alibabacloud-data-agent-skill/assets/LICENSE)。
