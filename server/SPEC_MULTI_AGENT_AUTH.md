# MCP Server 多智能体接入鉴权 Spec

状态：已实现；已完成本地回归、竞态检查、兼容性验证及有界的真实双接入 pro/lite 分析。尚不代表生产部署、真实 JWT 平台续期或差异角色权限验收，详见第 13 节及[上线前检查](../alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md#release-checklist)。

后续 TAG 阶段见 [飞书 TAG SPEC](SPEC_FEISHU_TAG_AUTH.md)与[安装示例](../alibabacloud-data-agent-mcp-skill/references/INSTALLATION.md#feishu-tag)：新增独立 `feishu_tag` provider、RS256/JWKS 与强制双凭证。本文“不包含新算法/JWKS”等条款只描述原阶段范围，第 13 节保留原阶段验证记录，不作为 TAG 实现或真实平台验收证据。

## 1. 目标与术语

一个 MCP Server、同一组 MCP 路径同时接入多个上游智能体：

- 每个智能体拥有独立的 auth token。
- 每个智能体独立配置 token、用户 ID、邮箱、JWT 的 Header 名称，以及凭证的 raw / Bearer 格式。
- token 校验成功后，才能采用对应智能体的身份解析和 JWT 密钥；智能体不配置角色或业务默认参数。
- 本期不引入 role_bindings。新多接入模式中，所有通过 token 和用户身份校验的调用者统一使用全局 default_role，不按用户或智能体分配不同 RAM 角色。
- workspace_id、custom_agent_id、mode 放在服务配置根级，所有接入方共用。
- 共用角色不等于共用会话：不同智能体或不同用户不能串用 MCP 协议会话、Tenant 缓存或本地分析历史。
- 现有单智能体配置继续可用，保持原有身份和历史目录语义。

本文的“接入智能体”是调用 MCP Server 的 Aily 应用、门户助手等上游调用方，以配置键 `upstream_agent_id` 标识。它与以下两个概念不同：

| 概念 | 来源 | 用途 |
| --- | --- | --- |
| 接入智能体 ID | `identity.agents` 的键，由管理员配置 | 选择接入规则和本地隔离边界，不选择角色 |
| JWT `agent_id` | 验签后的 JWT claim | 校验上游身份来源和隔离会话，不决定 RAM 角色 |
| Data Agent `custom_agent_id` | 服务根级配置或工具参数 | 指定后端使用的自定义智能体，不授予权限 |

本稿按“多个上游智能体接入”理解需求；本期只让接入鉴权规则按智能体区分，角色和业务默认参数全部共用，不新增强制锁定后端智能体的策略。

## 2. 改造前行为与实现位置

| 位置 | 改造前行为 | 本次变化 |
| --- | --- | --- |
| [internal/config/config.go:117](internal/config/config.go#L117) | 全局一套 `Identity`，包含单值 token、Headers、JWT、default/groups | 增加具名接入配置 |
| [internal/mcp/server.go:320](internal/mcp/server.go#L320) | 先按全局 Header 名提取用户与 token | 新模式交由鉴权层先选择接入方，再解析身份 |
| [internal/mcp/http_transport.go:447](internal/mcp/http_transport.go#L447) | 全局敏感 Header 校验、重复值和竞争凭证通道检查 | 覆盖多套 Header，并增加选中接入方后的校验 |
| [internal/tenant/registry.go:170](internal/tenant/registry.go#L170) | 单 token 校验后统一验 JWT 或读取可信 Header | 密钥限定于选中接入方；新模式鉴权通过后统一采用 default_role |
| [internal/tenant/principal.go:79](internal/tenant/principal.go#L79) | principal-v2 包含 namespace、认证方式、JWT scope 和用户主体 | 多接入模式使用含接入智能体 ID 的 principal-v3 |
| [internal/mcp/http_sessions.go:90](internal/mcp/http_sessions.go#L90) | MCP 协议会话绑定 Principal.ID | 沿用绑定机制，避免跨接入方复用 |
| [internal/tenant/storage.go:25](internal/tenant/storage.go#L25) | 本地历史使用 identity-v2 和 owner 标记 | 新模式独立存储，旧模式不变 |

现有 JWT 多密钥不是多接入配置：这些密钥目前拥有同一可信域内的等价签名权限，不能代替按 token 分开的配置与隔离。

## 3. 范围

### 本期包含

1. 同一服务同时接受多套具名接入配置。
2. 自定义身份 Header 名；平台 token、JWT 分别支持 raw / Bearer 格式。
3. 每套独立 JWT 和 RoleSessionName 配置；统一使用全局 default_role，业务默认参数配置在服务根级。
4. 每个远程请求重新鉴权，覆盖 Streamable HTTP 的 GET/POST/DELETE，以及 SSE 的 `/sse`、`/message`。
5. 接入方之间的身份、缓存、协议会话和本地历史隔离。
6. 启动校验、脱敏日志、测试、示例及迁移说明。

### 本期不包含

- token 管理接口、数据库存储、动态增删和热更新；修改配置需重启。
- 同一接入方同时接受多个平台 token 的轮换窗口；本期是一套配置对应一个有效平台 token。
- OAuth、JWT 新算法、公钥/JWKS、任意 JWT claim 重命名。
- 从 Query、Cookie、Body 获取凭证；Header 内 JSON、Base64 用户信息、表达式或脚本转换。
- 向后端 API 任意透传调用方 Header；这些 Header 仅用于 MCP 入站鉴权和身份解析。
- token 单独代表用户的机器账号模式；仍必须有用户 ID 或邮箱。
- 新多接入模式的 role_bindings、用户分组、用户白名单或逐用户角色映射；旧单接入模式原有 groups 行为保留，不扩展。
- 智能体级 workspace_id、custom_agent_id、mode 或 session_defaults 配置。
- 不同接入方使用不同阿里云基础 AK/SK、服务区域或 API endpoint；仍使用进程级 SDK 默认凭证链，再 AssumeRole 到全局默认角色。
- 强制锁定 `workspace_id` / `custom_agent_id`、新增工具白名单或云端数据权限体系。
- Python CLI Skill 的任何改动。

## 4. 配置设计

本期采用最小结构：服务根级业务默认参数 + 全局默认角色 + 多套接入规则。

```text
服务配置
├── workspace_id
├── custom_agent_id
├── mode
└── identity
    ├── default_role        所有已验证用户共用的 RAM 角色
    └── agents
        ├── aily_sales      token / Header / JWT / 审计配置
        └── portal_finance  token / Header / JWT / 审计配置
```

- 保留 **`default_role`**，只配置角色，不混入工作空间、后端智能体或分析模式。
- **本期不引入 `role_bindings`**，也不在新模式保留 groups 的替代结构。所有已验证用户共用 default_role，暂不支持按用户分配不同权限。
- workspace_id、custom_agent_id、mode 直接配置在根级，与 identity 平级；不新增 session_defaults 包装层，也不支持接入方覆盖。
- 根级 workspace_id、custom_agent_id 复用现有字段；根级 mode 为本次新增字段，省略时保留已有按场景选择模式的行为。

新增 `identity.agents` 的键仍是稳定的接入智能体 ID，不由客户端请求指定。智能体内不允许配置或覆盖角色和上述三个默认参数。

以下示例对应本次实现；尖括号内容是部署时需替换的占位值，密钥环境变量需由部署方提供。

```yaml
workspace_id: "<workspace-id>"
custom_agent_id: "<custom-agent-id>"
mode: pro

identity:
  enabled: true
  require_identity: true
  namespace: production
  max_tenants: 128

  default_role:
    role_arn: "acs:ram::<account-id>:role/<read-only-role>"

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

无论用户经 aily_sales 还是 portal_finance 接入，鉴权通过后都使用同一个默认角色和同一组业务默认参数；只有入站鉴权规则、审计前缀和会话所属接入方不同。

对应的请求头示意，不含真实凭证：

```http
x-aily-token: <sales-platform-token>
x-aily-jwt: <sales-signed-jwt>
```

```http
Authorization: Bearer <finance-platform-token>
X-Portal-User: <finance-user-id>
X-Portal-Email: <finance-user-email>
```

更多 Aily 应用可以使用相同的 `x-aily-token` Header 名，但配置不同的 token 值；服务端通过 token 唯一匹配应用，不要求它们更改 Header 名。

### 4.1 配置字段

| 字段 | 新模式规则 |
| --- | --- |
| 根级 `workspace_id` / `custom_agent_id` | 可选，复用现有服务级默认值字段；所有接入方共用 |
| 根级 `mode` | 可选，允许 auto/lite/pro/ultra；省略或空值时沿用现有工具内置默认行为 |
| `identity.enabled` / `require_identity` | 远程服务必须为 true，规则不变 |
| `identity.namespace` | 部署级隔离空间，省略时沿用现有 default；不能从请求推导 |
| `identity.max_tenants` | 所有接入方合计的 Tenant 和初始化配额，不按接入方倍增 |
| `identity.default_role` | 新模式必填，只含非空 `role_arn`；不存在匿名或进程基础凭证回退 |
| `identity.agents.<id>` | 至少一项；ID 符合现有 namespace 的 1–64 位小写字母、数字、下划线、连字符规则 |
| `auth_token` / `auth_token_env` | 必须且只能指定一个；前者是明文配置，后者是环境变量名称 |
| `token_format` | `raw` 或 `bearer`，默认 raw；只影响 token 的 HTTP 表达形式 |
| `headers.token` | 必填，不默认猜测 Aily Header |
| `headers.user` / `headers.email` | 可选，省略或空值表示不读取该字段；JWT 关闭时至少配置一个 |
| `jwt.enabled` | 默认 false；true 时必须配置 JWT Header 和至少一个密钥 |
| `jwt.header` / `jwt.token_format` | 启用 JWT 时 Header 必填；格式默认 raw，也可为 bearer |
| `jwt.secret` / `jwt.secret_env` | 两者互斥；环境变量是单个 HMAC 密钥的替代来源 |
| `jwt.secrets` | 保留额外 HMAC 密钥列表，和单个密钥合并去重；仅在本接入方内使用 |
| `jwt.required_claims` | 可选；设置时必须同时指定非空的 `tenant_id` 和 `agent_id`，精确校验签名来源且要求 JWT 必须存在，不用于分配角色 |
| `session_name_claim` | 默认 user_id，沿用现有可选值和字段缺失规则，仅影响审计归因 |
| `session_name_prefix` | 省略时使用接入智能体 ID；显式空字符串表示不加前缀，仅影响审计归因 |

智能体只持有自己的 token、Headers、JWT 和 RoleSessionName 配置，不继承其他接入方的设置。default_role 必须在 identity 下配置，workspace_id/custom_agent_id/mode 必须在服务根级配置；新模式出现 role_bindings 或 session_defaults 即启动失败，不把未支持的配置静默忽略。

### 4.2 密钥来源

- 多套密钥优先使用显式环境变量引用，而不是给一个全局环境变量赋多个值。
- `auth_token_env` 引用的名称必须是有效的大写环境变量名且以 `_TOKEN` 结尾；`jwt.secret_env` 以 `_SECRET` 结尾，使现有 dotenv 敏感项检测可以识别。
- 被引用变量不存在或为空，启动失败；不回退到明文值或全局值。
- 明文 token 和密钥也支持，但所在配置文件必须满足现有敏感文件权限检查；示例、日志和错误不能出现真实值。
- 不增加通用 `${VAR}` 文本展开；`auth_token_env` 的值就是变量名，不是 token 内容。
- 新模式平台 token 使用非空、不含空白、逗号或控制字符的可打印 ASCII 字符串；新生成 token 推荐至少 32 字节随机熵。旧模式不因本功能改变既有 token 取值语义。
- 不记录 token 摘要或用于关联请求的 token 指纹；使用非敏感的接入智能体 ID 归因。

## 5. 请求处理规范

### 5.1 处理顺序

```text
通用 HTTP / 重复 Header 校验
  → 根据各接入方的 token Header 和格式尝试匹配
  → 必须唯一匹配一个接入方
  → 校验该接入方允许的凭证通道
  → 仅按该接入方规则解析 Header 或验证 JWT / required_claims
  → 用户身份有效后采用全局 default_role（不做用户角色匹配）
  → 使用根级 workspace_id/custom_agent_id/mode 作为业务默认值
  → 生成含接入智能体 ID 的已验证 Principal
  → 校验 MCP 协议会话所有权
  → 工具执行时才初始化 Tenant / STS / 本地历史
```

不得在请求处理中临时修改 Server 的全局 Header 名称或 JWT 设置；并发请求必须使用不可变的接入配置快照。

### 5.2 token 选择

1. 按每套配置自己的 `headers.token` 和 `token_format` 提取候选 token。候选 Header 缺失、格式不符或值不匹配，只表示该候选未命中，不能提前拒绝可能属于其他接入方的请求；通用 HTTP 结构校验失败仍直接拒绝。
2. 使用固定长度摘要和常量时间比较进行匹配；不得记录候选值或用字符串前缀判断归属。
3. 0 个匹配：401；超过 1 个匹配：401。响应不说明有哪些接入方、哪些 token 匹配。
4. 不采用“第一个匹配胜出”；YAML 顺序和 Go map 遍历顺序不能影响结果。
5. 同一 token 在不同接入方重复配置，启动失败；即使 token Header 名不同也不允许。
6. token 不匹配时，不能尝试用 JWT、user_id、role_arn、`custom_agent_id` 或客户端传来的接入方名称绕过选择。
7. 更换同一个接入方的 token 不改变其身份隔离键；token 值绝不进入 Principal.ID。

同名 token Header 可以被多套配置复用。不同名 token Header 也可共存于配置中，但请求不能夹带选中接入方以外的凭证通道，具体规则见下一节。

### 5.3 Header 与凭证格式

- Header 名必须符合 HTTP field-name 的 token 语法，禁止空格、冒号和控制字符；名称比较大小写不敏感。字段值除既有身份规范化外保持原语义。
- `raw`：Header 值直接作为 token，不自动去掉 `Bearer ` 前缀。
- `bearer`：只接受 `Bearer <token>`，认证方案名称大小写不敏感；必须恰好一个 ASCII 空格，不接受空凭证、列表或额外字段。配置中只存 token 本体。
- JWT 使用自己配置的格式规则，验签算法、有效期与 claim 校验不变。
- 所有配置中声明的 token、JWT、user、email Header，加上 Authorization 和现有传输敏感 Header，共同组成重复值检测集合。多次同名 Header、逗号合并值、CR/LF/NUL 一律 400，不取首值或末值。
- 唯一选中接入方后，将 Header 名规范化为小写，以集合差判定额外凭证：请求中出现的全局已配置凭证 Header（含 Authorization），减去选中方的 token Header 和已启用 JWT Header，必须为空。差集非空即 400，即使对应值无效或为空；同名 Header 被其他接入方复用，本身不算额外通道。
- 不读取其他接入方独有的普通 user/email Header；它们不能补足选中方缺失的用户身份。重复值等结构校验仍按前述全局集合执行。
- 同一接入方的 token、JWT、user、email Header 名不得冲突；任何接入方的凭证 Header 也不得被另一接入方当作普通 user/email Header。
- 不同接入方可以把同一个 Header 用作平台 token 或 JWT，例如一方使用 Authorization 传平台 token，另一方使用 Authorization 传 JWT。先进行 token 唯一匹配，再按选中方解释其 JWT；若请求意外匹配多个平台 token，仍拒绝。
- 新模式禁止将以下保留 Header 配置为任何 token、JWT、user 或 email 字段：Host、Connection、Keep-Alive、Proxy-Authenticate、Proxy-Authorization、TE、Trailer、Transfer-Encoding、Upgrade、Content-Type、Content-Length、Content-Encoding、Accept、Accept-Encoding、Cookie、Set-Cookie、Origin、Access-Control-Request-Method、Access-Control-Request-Headers、Mcp-Session-Id、MCP-Protocol-Version、Last-Event-ID。它们仍按原 HTTP/MCP 协议用途处理，不作为身份来源。
- Authorization 是专门的凭证通道，只能映射为 token 或 JWT，不能映射为 user/email；未被选中接入方声明时，按额外凭证通道拒绝。

### 5.4 JWT 与可信 Header 的关系

旧单接入模式的 JWT 行为不变。新模式将“身份来源校验”和“角色分配”分开：无 required_claims 时沿用完全缺失 JWT 可读取可信 Header 的规则；配置 required_claims 时必须提供满足条件的 JWT。

| 选中接入方配置 / 请求 | 行为 |
| --- | --- |
| JWT 关闭，存在有效 user/email | 使用可信 Header 身份 |
| JWT 开启、未设 required_claims，JWT Header 完全不存在 | 允许尝试该接入方的可信 user/email Header |
| JWT 开启，JWT 有效且满足已配置的 required_claims | 只采用 JWT 身份，忽略普通 user/email 值 |
| 配置 required_claims，但 JWT 缺失或签名 claim 不匹配 | 401，不能依靠 Header 或默认角色绕过 |
| JWT Header 存在但为空、格式错误、验签失败或过期 | 401，禁止回退 Header |
| JWT 正确，但平台 token 缺失或错误 | 401 |
| token、身份及已配置的来源约束均有效 | 采用全局 default_role；不做用户分组或白名单匹配 |
| 新模式未配置 default_role | 启动失败，不进入请求处理 |

- 只使用选中接入方的 JWT 密钥，不遍历其他接入方的密钥。
- 同一接入方内的 `secret` 与 `secrets` 拥有等价签名权限；共享某个密钥意味着主动共享签名权，不构成独立签名方隔离。
- required_claims 只允许精确、非空的 tenant_id / agent_id 对，不支持通配符；JWT 关闭时配置该字段属于启动错误。
- tenant_id / agent_id 只用于校验签名来源及隔离本地状态，不决定角色；所有符合接入规则的用户都使用同一个 default_role。
- token 持有方是可信上游，必须认证最终用户并覆盖用户可伪造的身份 Header。平台 token 不应下发给最终用户；传输应受 TLS 和可信入口保护。
- 独立 token 或 JWT 密钥不提供不同的 RAM 权限，本期采用所有接入方共用角色的权限边界，具体约束见第 6 节。

## 6. 全局默认角色与服务级默认参数

### 6.1 所有已验证用户共用默认角色

处理顺序：token 与用户身份校验 → 全局 `default_role` → 以该角色的 STS 身份执行。

- 新模式必须配置 default_role.role_arn；缺失或空值时启动失败，不使用进程基础凭证代替用户执行请求。
- 所有满足接入鉴权条件的用户统一使用该角色。本期不配置用户成员列表，不进行分组、角色绑定或逐用户授权筛选。
- default_role 不兜底 token、JWT、required_claims 或用户身份校验失败。持有正确 token 但没有有效 user_id/email，仍然拒绝。
- 角色不因用户或接入智能体不同而变化，智能体和工具参数都不能指定或覆盖 role_arn。
- 默认角色应采用所有接入方均可接受的最小权限；如果业务需要不同用户具有不同 RAM 权限，本期新模式不满足这一要求，应继续使用原单接入模式或分开部署，不能声称已实现权限区分。
- 基础阿里云凭证继续来自 SDK 默认凭证链，按 default_role AssumeRole；保留按 Principal 管理的 STS provider 和审计归因，不引入手写 AK/SK 解析或凭证回退。

### 6.2 用户身份仍用于隔离和审计

不做角色绑定，并不意味着可以省略用户身份：

- 可信上游必须提供稳定、在其接入身份范围内唯一的 user_id 或已核验邮箱，禁止最终用户自行伪造；同一身份不能在接入方内被不同用户共用。
- 不要求本期先打通所有平台的企业用户目录。不同接入方的应用级用户 ID 可以不同或重名，Principal 中的 upstream_agent_id 会将它们隔离；不会因此合并历史或推断它们是同一人。
- 相同用户跨接入方、不同用户在同一接入方均共用 default_role，但各自的 MCP 协议会话、本地历史和内存任务仍按 Principal 隔离。
- 接入方所覆盖的用户群都将获得同一个默认角色，是否允许这些用户访问服务由可信上游控制；JWT 来源校验不是逐用户白名单。
- 共用角色不提供云端行级权限或远程会话 ACL 隔离；不能用本地隔离代替 RAM/后端授权。

### 6.3 三个业务默认参数均放在根级

- workspace_id、custom_agent_id、mode 与 identity 平级，所有接入方共用，不在 agents、default_role 或 session_defaults 内配置。
- 新模式优先级：工具显式参数 > 服务根级有效默认值 > 现有工具内置默认值；服务配置的修改仍需重启。
- workspace_id/custom_agent_id 保留现有环境变量覆盖 YAML 的规则（DATA_AGENT_WORKSPACE_ID / DATA_AGENT_CUSTOM_AGENT_ID）。本期不新增 mode 的环境变量或智能体级覆盖。
- mode 允许 auto/lite/pro/ultra；省略或空值时不强行填 auto，沿用现有行为：文件分析默认 pro，其他会话默认 auto。显式 auto 是一个有效选择，优先于文件分析的内置 pro 默认。
- 旧单接入模式原有 group/default 内的默认参数仍优先于服务根级默认值；未新增根级 mode 的旧配置行为不变。本地 stdio 在不配置根级 mode 时行为不变。
- 默认参数不是资源白名单，工具参数仍可覆盖；后端拒绝时不自动更换角色、提升权限或绕过限制。
- `session_name_claim` / `session_name_prefix` 保留为接入方的审计配置，只影响 STS 会话归因，不改变全局角色和业务默认参数。

## 7. 隔离、存储与生命周期

### 7.1 新模式身份键

新增独立字段 `UpstreamAgentID`，不复用 JWT 的 `AgentID`。

新模式 Principal.ID 按固定 JSON 数组编码后取 SHA-256：

```text
["principal-v3", namespace, upstream_agent_id, auth_mode,
 signed_tenant_id, signed_agent_id, subject_kind, subject_value]
```

- 此键用于运行时与本地会话隔离，不用于角色匹配；新模式中所有已验证用户统一采用 default_role，不取决于接入方或认证方式。
- 用户主体仍优先 user_id，否则 email；两者作为不同类型的主体，不自动合并。
- Header/JWT 身份继续分开；接入方、namespace、scope 不同也分别隔离。角色可以相同，不意味着这些会话应共享。
- STS provider、Tenant 缓存、等待任务、本地历史、MCP 会话归属均使用此已验证身份。
- 同一用户跨接入方使用对方 MCP Session ID，返回与未知会话一致的 404，不泄露会话是否存在。
- 同一接入方更换 token 或 JWT 签名密钥但保持身份字段不变，不创建另一份本地身份；切换 Header/JWT 方式仍会改变身份。

### 7.2 存储与配额

- 新模式使用 `sessions_dir/identity-v3/<principal_id>/`，owner 标记版本为 3；沿用现有安全目录和所有权校验。
- 旧模式保留 principal-v2、identity-v2 和原 owner 格式，不重算历史身份。
- 不自动读取、认领或迁移另一接入方或旧模式的目录；任何历史导入需要单独的管理员授权和归属核验。
- `max_tenants`、HTTP 全局会话及请求上限仍按服务合计；单 Principal 上限自然按新的身份键计算。本期不增加接入方级配额。
- 接入方 ID 是持久隔离标识，改名等同创建新身份域；不得把退役 ID 重新分配给无关的调用方，否则可能继承该 ID 的历史。
- 共享相同 RAM 角色不等于云端资源隔离：本方案保证 MCP 协议与本地状态隔离，不承诺同角色下的云端会话 ACL 或行级权限。

### 7.3 重启与撤销

配置只在启动时解析、校验并冻结。增删接入方、替换 token、调整角色或 Header 后需要重启：

1. 运行中的进程继续使用原配置，修改文件本身不等于撤销凭证。
2. 重启关闭旧连接和内存 MCP 协议会话；客户端重新 initialize。
3. 新请求仅接受新配置中的 token；身份未变时可继续访问归属于自己的本地分析历史。
4. 删除接入配置不自动删除历史目录，也不自动撤销已经签发的云端 STS 凭证；云端撤权由 RAM/STS 生命周期负责。

## 8. 兼容与迁移

### 单接入模式

未配置 `identity.agents` 时，原 `identity.auth_token`、headers、jwt、default/groups、环境变量和已有 alias 均保持原行为，包括完全缺失 JWT 时的可信 Header 路径。

不修改原单接入模式的 token 格式、默认 Header、RoleSessionName 前缀、Principal.ID 或历史目录。

### 多接入模式

配置 `identity.agents` 后：

- identity 下承载 enabled、require_identity、namespace、max_tenants、default_role 和 agents；workspace_id/custom_agent_id/mode 位于服务根级，与 identity 平级。
- 如果同时显式配置根级旧 auth_token/shared_secret、headers、jwt、default/groups、session_name_claim/prefix 或旧 `aily` 段，启动失败；即使填写默认值，也不静默继承。
- 旧单接入模式继续支持原 groups/default；新多接入模式只采用 default_role，不支持 groups 或 role_bindings，不新增别名或自动合并。只有一个接入方时也可以显式使用 agents 进入新模式。
- agents 内配置角色、workspace_id/custom_agent_id/mode，或新模式出现 session_defaults，均启动失败，避免看似配置成功但实际未生效。
- 全局 `IDENTITY_AUTH_TOKEN`、`IDENTITY_SHARED_SECRET`、`AILY_SHARED_SECRET`、`IDENTITY_JWT_SECRET`、`IDENTITY_JWT_SECRETS` 的非空值不再允许覆盖多接入配置，出现时启动失败。
- `IDENTITY_SESSION_NAME_PREFIX` 只要存在就启动失败，包括显式空值；应迁移为每个接入方的字段。
- `agents` 键存在但为空、null 或类型错误，启动失败，不回退单接入模式。
- 单接入配置迁入 agents 后进入 v3 隔离域，不自动带入 v2 历史；原文件和历史保留，回滚仍可用旧模式访问。

迁移必须由管理员显式选择共享权限模型，不能只把旧配置整体移进 agents：

1. 保存旧配置，确认所有接入方能够提供稳定、可信的用户身份，且允许其通过鉴权的用户共用同一个 RAM 角色。
2. 若原来只有一个适用的 default.role_arn，将其迁至 identity.default_role.role_arn；新模式必填，不存在省略角色后按用户列表放行的模式。
3. 如果旧 groups 承担用户白名单、不同角色或不同 scope 授权，不能自动折叠为共享 default_role。即使所有组角色相同，去掉成员名单也会扩大可访问用户范围；必须单独确认权限变化，并在可信上游保留必要的访问限制，或继续使用旧模式/分开部署。
4. workspace_id/custom_agent_id 保留或迁至根级，mode 迁至新增根级字段。旧组间默认值若不同，必须显式选择统一默认值或由工具参数传入，不能静默取第一组或丢弃差异。
5. 旧映射中的 tenant_id/agent_id 来源约束移至对应接入方的 jwt.required_claims。若原来允许多个签名来源，应明确拆分接入配置及 token，不静默放宽来源校验；它不能代替旧用户白名单。
6. 设置各接入方 token/Header/JWT，移除新模式不支持的旧字段和全局密钥环境变量；通过启动校验后重启，客户端重新 initialize。
7. 验证各接入方、各用户都采用预期的共享角色和根级业务默认值，同时协议会话、本地历史仍按接入方和用户隔离。

诊断工具 `dacli` 目前固定使用 Aily Header，且 `--config` 仅读取单值 token。本期不扩展完整客户端 profile 功能；面对多接入配置必须给出明确“不支持选择多接入配置”的错误，不能取第一套或尝试全局回退。自定义 Header 的验收由专用 HTTP 集成测试覆盖，文档明确此限制。

## 9. 启动校验与错误行为

| 条件 | 结果 |
| --- | --- |
| 接入方 ID 非法、重复 YAML 键、空 agents、未知的新 profile 字段 | 启动失败 |
| token 来源冲突、变量缺失/空、token 重复或新模式格式非法 | 启动失败，不输出值 |
| JWT 启用但缺密钥、格式非法、Header 冲突或占用传输 Header | 启动失败 |
| default_role 缺失或 role_arn 为空、新模式出现 role_bindings、角色或默认参数层级错误 | 启动失败 |
| 根级 mode 不在 auto/lite/pro/ultra 中且非空 | 启动失败 |
| required_claims 不完整、含通配符，或 JWT 关闭时设置 required_claims | 启动失败 |
| 新旧配置混用、旧全局密钥环境变量影响新模式 | 启动失败，提示配置路径或变量名称 |
| 缺 token、错误 token、多个接入方同时匹配 | 401，统一鉴权失败 |
| 选中方身份缺失、JWT 无效/过期 | 401 |
| 身份成立 | 采用已校验的 default_role；本期无“未命中用户绑定”的 403 分支 |
| 重复/合并敏感 Header、额外凭证通道 | 400 |
| 跨接入方的 MCP 协议 Session ID | 404，与未知会话相同 |
| 请求大小、并发和会话配额超限 | 沿用现有 413/431/429 等行为 |

错误信息不得回显 token、JWT、签名密钥、完整请求 Header 或原始 YAML 标量。新字段错误可包含配置路径和非敏感接入方 ID。

## 10. 实现边界建议

实现按以下边界划分，旧单接入路径保持独立兼容。

1. **Config**：保留旧单接入模式；新增接入 profile 和独立 DefaultRole 配置，只增加必需的根级 mode 字段，复用已有根级 workspace_id/custom_agent_id。暂不实现 RoleBinding 或 session_defaults 配置结构。新模式严格校验字段和层级，模式判断及互斥字段检查在旧 Aily 默认值填充之前完成。
2. **鉴权入口**：按“凭证选择 + 选中 profile 身份解析/来源校验 + 全局 default_role”处理，不做用户分组匹配。传输层负责 HTTP 结构校验；鉴权层生成携带已验证用户及共享角色的不可伪造 context，并使用不可变的服务级默认配置。
3. **Registry**：推荐继续一个 Registry 管理全部接入方，避免拆成多 Registry 后意外放大全局缓存/初始化配额。Resolve 仍只接受 Authenticate 创建的私有、Registry 绑定的身份。
4. **Principal / Storage**：旧模式完整保留 v2；新模式使用 v3 编码、目录和 owner 检查。不得仅靠 role_arn、custom_agent_id 或 user_id 充当隔离键。
5. **STS 与工具默认值**：credential provider 的 role_arn 来自 default_role，RoleSessionName 来自选中 profile 的审计配置；工具默认参数来自服务根级字段。缓存授权一致性检查继续覆盖角色、审计配置和有效默认值；不能只更新日志中的角色会话名而仍使用全局前缀调用 STS。
6. **传输 / Gateway 工具 / 日志**：全部入口消费同一个 verified context；成功鉴权后记录 `upstream_agent` 和实际用户，角色来源标识为 default_role，不输出并不存在的 role_binding。拒绝日志保留固定错误类别，不记录未验证的调用方身份或全量 Header。
7. **配置保护与文档**：覆盖嵌套 secret、环境引用和敏感文件检查；更新配置模板、部署文档和迁移示例。旧 setup 可以继续生成单接入配置，但不得静默覆盖现有多接入配置。

重点涉及现有 config、tenant、mcp 包和 main 初始化；不需要改 Data Agent API 协议或 Python Skill。

## 11. 验收标准

测试使用合成 token、JWT 和 mock STS/API，不使用生产凭证。

### 配置与路由

- 两个接入方相同 token Header、不同 token 值，均命中正确配置。
- 两个接入方不同 token/user/email Header，均可完成 initialize、tools/list 和实际工具调用。
- raw 与 Bearer 格式分别成功；错误方案、空 token、多余字段拒绝。
- JWT Header 可 raw / Bearer；Authorization 可在不同接入方分别作为平台 token 或 JWT，按唯一匹配规则处理。
- 同名 token Header 在不同接入方分别配置 raw / Bearer 时，未命中方的格式错误不误拒合法请求；额外凭证按规范化名称集合差判定。
- token 重复、环境变量缺失、互斥配置、空 agents、未知字段、Header 冲突均启动失败且错误脱敏。
- 非法 Header 名、保留 Header 映射，以及 Authorization 映射为 user/email，均在新模式启动时拒绝。
- 有效 token A 加无效的另一凭证通道拒绝；有效 token A 加有效 token B 拒绝；调整配置顺序不改变结果。
- 重复 Header、大小写变体、代理逗号合并、CR/LF/NUL 均拒绝。

### 身份、JWT 与角色

- token A 携带仅能由 B 密钥验证的 JWT，拒绝且不回退 Header；测试两边使用不同密钥。
- token A 配上 B 独有的 user/email Header，不能补足 A 的缺失身份。
- 不同接入方、不同用户及 Header/JWT 路径鉴权通过后，实际 AssumeRole 均使用同一个 default_role.role_arn，不要求用户属于任何列表。
- 各接入方在未传显式工具参数时采用同一组根级 workspace_id/custom_agent_id/mode 默认值；并发调用不混入其他接入方身份。
- default_role 缺失或 role_arn 为空时启动失败；身份校验失败时绝不采用默认角色继续处理。
- 新模式出现 role_bindings、session_defaults、智能体内角色或业务默认参数时启动失败，不得静默忽略或继承。
- 显式工具参数覆盖根级业务默认值，mock 验证实际参数与 STS 角色不变；后端拒绝时不提升权限或切换角色。
- 根级 mode 缺失/空值时，文件分析默认 pro、其他默认 auto；配置显式 auto 时文件分析也使用 auto；不合法 mode 启动失败。
- DATA_AGENT_WORKSPACE_ID / DATA_AGENT_CUSTOM_AGENT_ID 对根级 YAML 的覆盖同时作用于所有接入方。
- 实际 STS provider 使用各接入方对应的 RoleSessionName 前缀与 claim，而非仅日志不同。
- JWT 有效时不混入普通 Header 身份；JWT 完全缺失、空值、无效和过期分别符合第 5.4 节。
- required_claims 只校验来源：JWT 缺失、scope 缺失/错误时 401；校验通过后采用共享默认角色，而不是根据 scope 选择角色。
- 保留 JWT 算法限制、大整数 ID、expiry，以及旧单接入模式 shared/scoped 映射的既有安全测试。
- 身份未成立前不创建 STS provider、Tenant 或磁盘目录；正确平台 token 但缺少用户身份仍失败。

### 隔离与协议

- A/B 即使 user_id、JWT scope、RAM 角色均相同，也生成不同 Principal.ID、本地目录及 owner；不因跨平台同名 ID 自动合并用户。
- 同一接入方内不同用户即使共用角色和根级默认值，也有独立 Principal、协议会话及本地历史。
- 跨接入方复用 MCP Session ID，对 GET/POST/DELETE、SSE message 都按未知会话拒绝；notification、initialize 和 tools/list 同样不能绕过鉴权。
- 按 Principal 归属的内存等待/取消任务、MCP 重连和本地历史列表不能串用；不据此承诺云端会话列表或远程停止操作具有跨角色数据隔离。
- 直接查询或操作云端资源时，继续使用选中角色的 STS 身份，结果服从后端授权；共享 RAM 角色不被测试或文档误认为独立云端 ACL。
- 配额按服务合计，增加接入方不扩大配置的全局资源上限。
- 重启换 token 后，旧 token 失败、新 token 成功；同一接入方本地历史身份不变，协议会话需重建。
- 接入方 ID 改名后不自动认领原目录；v3 不读取 v2 历史；owner 不匹配时拒绝。

### 兼容与运维

- 原单接入配置、groups/default、已有 alias、环境变量、Header 默认值和 v2 历史测试全部通过；旧映射默认值仍优先于根级默认值。
- 旧用户白名单或多角色配置不会自动折叠为共享 default_role；迁移说明明确全体已验证用户共享角色的权限变化。
- SSE、Streamable HTTP 以及经 MCP 暴露的 Gateway 工具使用一致鉴权；本地 stdio 未配置新增根级 mode 时行为不变。
- token/JWT/密钥和未经验证的 Header 不出现在拒绝日志、工具日志、错误消息或配置解析报错中。
- 敏感文件规则覆盖嵌套 profile 明文密钥及新环境引用；不自动放宽文件权限。
- dacli 和旧 setup 对新配置不会静默选择或覆盖；文档准确说明支持范围。
- 执行 Go 全量测试及相关包 race 测试，新增并发混合 profile 请求用例。

## 12. 已确认的范围与取舍

1. **本期最小配置**：workspace_id/custom_agent_id/mode 直接放在服务根级；identity 下只保留一个 default_role 和多套 agents，不引入 role_bindings 或 session_defaults。
2. **权限取舍**：所有通过鉴权的用户共用默认 RAM 角色，本期不区分逐用户权限、不提供用户白名单；旧分组配置不能未经确认直接折叠。
3. **接入方职责**：agents 只配置 token、Header/JWT 和身份审计规则，不配置角色或业务默认值。
4. **身份与隔离**：仍要求稳定可信的 user_id/email；本期不要求跨平台账号统一，也不自动合并。协议会话与本地历史按接入方及用户隔离，迁入新模式使用 v3 历史。
5. **参数行为**：工具显式参数可覆盖根级默认值；根级 mode 是新增可选字段，未配置时保留文件分析 pro、其他 auto 的现有默认行为。
6. **运维与边界**：每个接入方一个有效平台 token，配置变更重启生效；暂不做动态管理、双 token 轮换、任意 Header 转换或云端 ACL 扩展。

## 13. 验证记录与边界（2026-12）

- 本地执行 `go build ./...`、无缓存 `go test ./...`、全模块 `go test -race ./...`、`go vet ./...` 通过。
- 配置／身份／传输回归覆盖多 token、不同 Header、raw/Bearer、JWT 密钥与声明边界、根级默认值、审计日志和全局限额；保留原单接入行为，补测数字组名、null mode、环境优先级和旧客户端边界。
- `installation_e2e_test.go` 直接读取安装指南中的两份 YAML，使用合成凭证、本地 TLS 上游及真实 main 子进程，验证 HTTP/SSE/stdio、SDK 签名与 AssumeRole、创建→等待→立即读取结果和 v2 历史重启读取；重复端到端和 race 检查通过。此测试本身不调用真实云端。
- 另行在已授权数据源上，通过临时配置和新构建的真实 MCP 服务执行两套 token/Header 的 pro 分析，两会话均完成、分别确认网页报告并下载产物；lite 查询也返回具体数据，显式 lite 覆盖根级 pro。双向协议会话串用被拒绝，各接入方仅列出自己的本地历史，跨接入方结果读取失败。
- 实测使用共享 RAM 角色，证明的是调用链路、参数和本地隔离；不证明云端逐用户／行级／差异角色权限。报告内容抽查存在统计表述问题，链路通过不能作为全部分析结论正确的证据。
- 原配置和云权限未修改，临时凭证副本与服务已清理；真实会话及受控证据另行保存，不将真实资源 ID、token 或签名下载链接写入仓库。每次发布仍需按目标制品和部署环境重新完成适用验收。
