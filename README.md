# Alibaba Cloud Data Agent Skills

让 AI 助手通过阿里云瑶池 Data Agent 查询数据库、分析文件，并获取结论、图表和报告。

## 选择入口

| 需求 | 项目 | 环境 |
| --- | --- | --- |
| 终端或支持执行命令的 AI 助手 | [Python CLI Skill](alibabacloud-data-agent-skill/SKILL.md) | Python 3.10+、虚拟环境 |
| MCP 工具调用、多个上游应用接入 | [MCP Skill](alibabacloud-data-agent-mcp-skill/README.md) + [Go Server](server/README.md) | 已部署二进制；构建需 Go 1.26.10+ |
| 编写可复用分析流程和报告模板 | [Arcvis 元技能](data-agent-arcvis-skill/SKILL_zh.md) | Python 用于本地校验 |

CLI 与 MCP 的配置和本地会话独立，同一分析沿用原接入方式。Arcvis 只编写分析规范和模板，不执行云端分析。

## 快速开始：CLI

从仓库根目录执行，已有虚拟环境可直接复用：

```bash
cd alibabacloud-data-agent-skill
python3 -m venv venv
source venv/bin/activate
python3 -m pip install -r scripts/requirements.txt
python3 scripts/data_agent_cli.py --help
```

按 [认证指南](alibabacloud-data-agent-skill/references/CREDENTIALS.md)配置身份，再发现数据；尖括号内容替换为本次返回的值：

```bash
python3 scripts/data_agent_cli.py workspace
python3 scripts/data_agent_cli.py ls --workspace-id "<workspace-id>"
python3 scripts/data_agent_cli.py db \
  --workspace-id "<workspace-id>" \
  --dms-instance-id "<instance-id>" --dms-db-id "<database-id>" \
  --db-name "<schema-name>" --tables "<table-name>" \
  --session-mode lite -q "统计记录数，只读查询"
python3 scripts/data_agent_cli.py attach --session-id "<session-id>"
```

数据库需已导入 Data Agent 数据中心，DMS 登记本身不等于可分析。`lite` 适合简单问数，`pro/ultra` 适合深度分析；计划和网页报告按提示确认。更多命令见 [COMMANDS.md](alibabacloud-data-agent-skill/references/COMMANDS.md)。

## 快速开始：MCP

从仓库根目录构建：

```bash
make -C server build dacli
```

产物位于 `server/bin/`，不提交到仓库。**安装 MCP Skill 不会自动启动或注册服务**：

- 本机客户端使用 [stdio 接入](alibabacloud-data-agent-mcp-skill/README.md#local-stdio)。
- 常驻服务推荐 Streamable HTTP（`/mcp`）；配置与注册见 [安装指南](alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md)。
- 多上游使用[独立 token/Header/JWT 配置](alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md#multi-agent-access)。各接入方共用 RAM 角色，本地会话隔离不等于云端权限隔离。
- 飞书 AI 同事使用 [TAG 接入配置](alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md#feishu-tag)：管理员配置共享平台 token，每次请求同时验证 RS256 TAG JWT 和员工身份；成员无需单独配置 token。不要选择飞书的“自托管”认证类型，须开启 JWT 身份传递。

默认提供 19 个分析工具，可选元数据网关启用后为 28 或 30 个。完整参数与流程见 [MCP SKILL.md](alibabacloud-data-agent-mcp-skill/SKILL.md)。

### 验证状态

- Go 全量回归、race、vet 和构建通过；子进程端到端重复 3 轮、关键鉴权/隔离/续期测试重复 5 轮通过。
- 现有单接入配置已通过真实云端验证：只读分析会话的创建、等待、结果、历史查询及重启恢复全部跑通；`chinook` 的 `album/artist` 统计结果为 `347/275`。
- TAG 的本地 RS256/JWKS、双凭证及 HTTP/SSE 验证通过，但真实飞书签发、全方法凭证传递、续期和差异员工云权限仍需验收；不能用单接入云端验证替代。

详细证据和边界见 [TAG SPEC](server/SPEC_FEISHU_TAG_AUTH.md)。

## 编写分析包与模板

阅读 [Arcvis 中文指南](data-agent-arcvis-skill/SKILL_zh.md)或[英文指南](data-agent-arcvis-skill/SKILL.md)，参考[示例包](data-agent-arcvis-skill/examples/)。在虚拟环境安装 `pyyaml`（增强校验可加 `jsonschema`），从仓库根目录校验示例：

```bash
python3 data-agent-arcvis-skill/scripts/validate_skill.py data-agent-arcvis-skill/examples/example-zh
```

校验通过不能代替指标语义复核和浏览器预览。

## 文档导航

- **CLI**：[认证](alibabacloud-data-agent-skill/references/CREDENTIALS.md) · [命令](alibabacloud-data-agent-skill/references/COMMANDS.md) · [深度分析](alibabacloud-data-agent-skill/references/ANALYSIS_MODE.md)
- **MCP**：[安装配置](alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md) · [工具协议](alibabacloud-data-agent-mcp-skill/SKILL.md) · [权限](alibabacloud-data-agent-mcp-skill/references/ram-policies.md)
- **开发运维**：[Go Server](server/README.md) · [多接入设计](server/SPEC_MULTI_AGENT_AUTH.md) · [TAG 设计与验收](server/SPEC_FEISHU_TAG_AUTH.md)

云端身份优先使用 SDK 默认凭证链；RAM API 权限与数据权限需分别配置。含凭据的配置和 `.env` 应由运行用户持有，POSIX 权限为 `0600/0400`。不要提交真实凭证、签名链接、内部资源 ID、云端会话 ID 或运行产物；文档示例使用占位符。

## License

[Apache License 2.0](alibabacloud-data-agent-skill/assets/LICENSE)。
