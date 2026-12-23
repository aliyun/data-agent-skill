# MCP Server 飞书 TAG 接入 SPEC

状态：已实现；Go 1.26.10 全量测试、race、vet、构建及本地 HTTP/SSE 安装端到端验证已通过。现有单接入的真实云端分析全流程及重启历史恢复已通过；真实飞书 TAG 签发/续期及生产权限尚未验收。

日期：2026-12-15。

## 1. 背景与已确认决策

飞书豆包工作 AI 同事通过 TAG 身份 JWT 向 MCP 服务传递智能体、企业员工和调用上下文。改造前 Go MCP Server 已支持多接入方鉴权、身份隔离和 STS AssumeRole，但 JWT 验签仅支持 Aily 风格 HS256。本次新增 TAG 的 RS256/JWKS 和身份字段适配，不改变旧接入与云凭证路径。

本次采用以下方案：

- **静态平台 token + TAG JWT 双重鉴权**。平台 token 选择接入方，TAG JWT 验证平台、目标服务、受信智能体和员工；任一失败均拒绝。
- **必须提供 `lark_user_id`**。不支持没有可归属员工的机器身份；有委托员工 ID 的定时任务仍支持。
- **管理员配置共享 token，成员无需逐人配置**。每次调用的员工身份由飞书签发的 TAG JWT 提供。
- 仅扩展 `identity.agents` 多接入模式；旧单接入与旧多接入行为保持不变。
- 所有接入方继续共用 `identity.default_role`。身份隔离和审计不等于逐员工云端数据授权。

本文最初作为设计稿交付，随后已获授权完成代码实现与本地端到端验证。真实平台配置、消息/定时任务触发、云端联调和部署仍需管理员参数与对应授权。

## 2. 官方来源与飞书能力核实

### 2.1 资料来源

- [为 AI 同事接入企业身份认证（校验 JWT）](https://www.feishu.cn/hc/zh-CN/articles/958610632769-%E4%B8%BA-ai-%E5%90%8C%E4%BA%8B%E6%8E%A5%E5%85%A5%E4%BC%81%E4%B8%9A%E8%BA%AB%E4%BB%BD%E8%AE%A4%E8%AF%81-%E6%A0%A1%E9%AA%8C-jwt)
- [管理 AI 同事的插件和技能](https://www.feishu.cn/hc/zh-CN/articles/446245180262)
- [为 AI 同事接入企业身份认证（换取访问凭证）](https://www.feishu.cn/hc/zh-CN/articles/295652945171)
- [MCP Server 接入与开发规范](https://open.doubao.com/document/plugin-docs-center/02-mcp/01-mcp-server/integration-and-development-spec)

2026-12-15 已读取帮助中心正文、FAQ 和开放平台渲染文档。以下是文档能力确认，不是实际平台全方法或续期联调记录。

### 2.2 支持静态 token，且无需每位成员配置

开放平台 MCP 规范第 3 节明确：

- 企业自建 Plugin 支持 API Key、固定 Bearer Token 等静态鉴权。
- ISV Plugin 需要鉴权时仅支持 MCP OAuth（DCR）；本文采用企业自建插件，不采用 ISV 发布路径。
- `mcp.json` 声明服务连接；真实凭据通过授权或输入流程提供，由平台管理。

静态鉴权通过 `com.doubao/auth/<服务键>.json` 声明 `credentials` 输入项和 `injections` 注入规则，例如 `Authorization: Bearer ${apiKey}`。模板也可以声明自定义凭据 Header；本文推荐使用 Authorization Bearer。

**真实 token 不能写入插件包或 `mcp.json.headers`。** 后者只允许固定、非敏感 Header；凭据输入项应设置 `secret: true`。

飞书插件管理文档明确：API Key 类插件由 AI 同事管理员在连接时输入 API Key 或 Token，完成授权后成员共用管理员凭证，成员无需单独配置。管理员可添加多个凭证并按群分配，未指定群及私聊使用默认凭证。

个人 OAuth 是另一种方式：管理员预授权可共享账号；未统一授权的直接安装方式才要求成员首次使用时登录本人账号。本文不引入个人 OAuth。

### 2.3 静态 token 与 TAG JWT 同时传递

飞书身份文档明确：启用“JWT 身份传递”后，同一个 MCP 请求可以在访问凭证之外，通过 `X-Tag-Identity-Token` 携带平台身份 JWT。

FAQ 明确：**插件认证类型选择“自托管”时，不下发 `X-Tag-Identity-Token`，其他类型支持。** 必须选择支持 TAG JWT 的认证类型并开启身份传递。

这里的“自托管”指飞书认证类型选项，不代表禁止企业自己部署 MCP Server。是否在所选 transport 的所有请求中同时携带双凭证，仍需真实联调确认。

## 3. 目标与非目标

### 3.1 目标

1. 新增显式 `feishu_tag` JWT provider，与现有 HS256/Header 接入方共存。
2. 对每个远程协议请求校验平台 token 和 TAG JWT，不按方法豁免。
3. 使用管理员指定 JWKS、RS256、固定 issuer/typ、精确 audience 和完整 sub 白名单；未配置白名单时可按完整 sub 的租户段授权。
4. 将 TAG 员工与智能体身份映射到现有 Principal、Tenant 和审计链路。
5. 复用协议会话所有权、短期 token 续期、历史隔离和 SDK 默认凭证链 + STS。
6. 保持错误、网络、缓存和并发有界，提供本地与真实平台分层验收。

### 3.2 非目标

- JWT 换企业访问令牌、OAuth 服务、阿里云 OIDC/AssumeRoleWithOIDC。
- 无员工机器账号、邮箱或数字员工降级身份、任意 claim 重命名。
- 新增员工白名单、多角色映射、逐员工云 ACL 或工具白名单。
- 通用 OIDC 框架、配置热更新、自动迁移旧历史。
- 修改 Python CLI、dacli、AGENTS、CI/CD 或 Go 工具链要求。
- 修改真实 token、`.env`、部署配置、RAM 策略、信任关系、平台设置或历史数据。

## 4. 实现位置与复用边界

| 位置 | 原有能力与实现处理 |
| --- | --- |
| [internal/config/multi_agent.go](internal/config/multi_agent.go) | IdentityAgent/AgentJWT、token 环境引用、默认值、启动校验和深复制；扩展 TAG 配置 |
| [internal/config/multi_agent_yaml.go](internal/config/multi_agent_yaml.go) | 多接入 YAML 字段与类型白名单；同步新增字段 |
| [internal/config/tag.go](internal/config/tag.go) | TAG 配置、HTTPS URL 和完整 sub 校验 |
| [internal/tenant/jwt.go](internal/tenant/jwt.go) | VerifyJWT 固定 HS256；保留，复用 strictJWTJSON，不混合密钥类型 |
| [internal/tenant/tag_jwt.go](internal/tenant/tag_jwt.go) | 独立 RS256/claims 校验与员工身份映射 |
| [internal/tenant/jwks.go](internal/tenant/jwks.go) | 接入域独立的 TLS JWKS、公钥缓存与有界刷新 |
| [internal/tenant/agents.go](internal/tenant/agents.go) | 静态 token 唯一选接入方、竞争凭证检查、身份认证；新增 TAG 分派 |
| [internal/tenant/principal.go](internal/tenant/principal.go) | v2/v3 主体编码与私有 verified context；新增仅限多接入的 TAG 认证模式 |
| [internal/tenant/registry.go](internal/tenant/registry.go) | 配置冻结、Authenticate/Resolve、Tenant 缓存与 AssumeRole；接入 verifier 生命周期 |
| [internal/mcp/http_transport.go](internal/mcp/http_transport.go) | 所有远程方法在读 body/dispatch 前鉴权；原则上复用 |
| [internal/mcp/http_sessions.go](internal/mcp/http_sessions.go) | 主体所有权、token 到期、续期与 stream lease；原则上复用 |
| [internal/tenant/storage.go](internal/tenant/storage.go) | identity-v2/v3 历史与所有权；保持，不自动迁移 |

[原多接入 SPEC](SPEC_MULTI_AGENT_AUTH.md) 的“不包含新算法/JWKS”描述原阶段范围，不是本文阶段的禁止项。后续实现时仅补充新 SPEC 链接和阶段边界，不改写原验证记录。

## 5. 服务端配置契约

### 5.1 示例

```yaml
region: cn-hangzhou
workspace_id: "<workspace-id>"
custom_agent_id: ""
mode: ""
identity:
  enabled: true
  require_identity: true
  namespace: production
  default_role:
    role_arn: "acs:ram::<account-id>:role/<default-role>"
  agents:
    feishu_tag:
      auth_token_env: FEISHU_MCP_TOKEN
      token_format: bearer
      headers:
        token: Authorization
      jwt:
        enabled: true
        provider: feishu_tag
        header: X-Tag-Identity-Token
        token_format: raw
        tag:
          jwks_url: "<jwks-url-from-feishu-admin>"
          audience: "<registered-public-mcp-url-with-path>"
          allowed_subjects:
            - "wimse://ai.feishu.cn/tenant/<tenant-id>/agent/<agent-id>"
      session_name_claim: user_id
      session_name_prefix: feishu
```

`FEISHU_MCP_TOKEN` 是示例环境变量名，不是固定内置变量；其值是裸平台 token，不含 Bearer 前缀。所有占位值由管理员提供，不提交真实值。

### 5.2 新增字段

在多接入 `AgentJWT` 上增加：

| 字段 | 规则 |
| --- | --- |
| `provider` | 省略默认 `hs256`；显式支持 `hs256/feishu_tag` |
| `tag.jwks_url` | 管理员提供的完整 HTTPS JWKS 地址 |
| `tag.audience` | 插件登记的完整 HTTPS MCP Server URL，含路径，保留原文 |
| `tag.allowed_subjects` | 非空、无重复的完整智能体 sub 白名单；配置后只按完整 sub 授权 |
| `tag.allowed_tenant_id` | 仅在省略 `allowed_subjects` 时使用，与已验签 `sub` 中的租户段精确比对；只填租户 ID，不填 URI |

TAG 的算法 RS256、issuer `https://ai.feishu.cn` 和 typ `tag-identity+jwt` 固定，不配置任意算法或签发方。

### 5.3 启动校验

1. 平台 token 继续必需且全局唯一；raw/Bearer、环境引用互斥、重复/冲突 Header 与新旧配置混用沿用现有校验。
2. TAG 必须启用 JWT，JWT 格式仅 raw。Header 省略默认 `X-Tag-Identity-Token`，显式值只允许标准名称的大小写变化。TAG profile 不配置普通 user/email Header。
3. `jwks_url/audience` 必须是 HTTPS 绝对 URL，禁止 userinfo/fragment。audience 不根据 Host 或代理 Header 推导，不规范化路径、大小写或末尾斜杠后匹配。
4. 至少配置 `allowed_subjects` 或 `allowed_tenant_id`。`allowed_subjects` 必须是非空的完整 sub 列表，拒绝重复、通配符和部分作用域；两者都配置时仅按完整 sub 匹配，不回退到租户。租户授权必须省略整个 `allowed_subjects` 字段，显式 `[]` 或 `null` 不算省略。`allowed_tenant_id` 必须是合法、非空的单段租户 ID。
5. TAG 禁止混入 `secret/secret_env/secrets/required_claims`。HS256 禁止 tag 子配置；未知 provider、未知字段、错误类型及显式空/null 新结构均拒绝。
6. TAG 的 session_name_claim 只支持映射后的 `user_id/email/tenant_id/agent_id`；其他旧 claim 拒绝。选择 email 时，签名邮箱缺失仍拒绝，不回退 user_id。
7. 旧单接入 `identity.jwt` 出现 provider/tag 必须明确拒绝，不能静默忽略；不借此改造为全局 KnownFields。
8. 新子配置与白名单深复制；保持 ApplyDefaults 幂等、Registry 配置冻结。Load/Registry 创建不请求 JWKS。

## 6. 飞书管理员配置流程

1. 创建企业自建 MCP 插件，声明实际 HTTPS MCP URL 与所选 transport。
2. 在静态鉴权扩展中声明必填、敏感的 token 输入项，以及 `Authorization: Bearer ${apiKey}` 注入规则；文件中不保存真实 token。
3. AI 同事管理员连接插件，在授权/凭证管理中填写与服务端 profile 相同的 token，设置为默认凭证。**员工无需单独填写 token**。
4. 选择支持 JWT 的认证类型，不选择“自托管”认证；开启“JWT 身份传递”。
5. 从企业集成中复制 JWT 校验信息，向服务端管理员提供可信 JWKS 地址、完整智能体 sub 和登记的 MCP URL。
6. 若不同群使用不同 token，服务端对应配置独立接入方；本期不扩展单 profile 多 token。接入方名称影响历史隔离，不能随意重命名。
7. 经授权进行真实双凭证、不同员工身份、全方法与续期验证。

本文只规定流程，不创建、上传或配置真实插件。

## 7. 每请求认证与错误语义

### 7.1 固定流程

覆盖 Streamable HTTP `/mcp` 的 GET/POST/DELETE、SSE GET `/sse` 与 POST `/message`，包括 initialize、notifications、tools/list/call。

1. 检查身份 Header 的重复、冲突、非法结构与现有容量限制。
2. constant-time 校验平台 token，唯一选择接入方。不用未验签的 iss/sub/tenant/agent 路由，不尝试其他 profile 的 key。
3. TAG Header 必须存在且非空。检查大小、三段结构、严格 JSON、固定 RS256/typ 和非空 kid；复用 strictJWTJSON 拒绝重复键和非法编码。
4. 仅使用该接入方可信 JWKS 中 kid 对应的 RSA 公钥验签；旧 HS256 verifier 保持独立。
5. 验证签发方、接收方、时间与字段类型。
6. 解析已验签 sub 的完整 URI 结构。若 claw_token 存在，须与 sub 最后段一致。
7. `lark_user_id` 必须为合法非空字符串，保留精度。可选 `lark_user_email` 只作签名辅助信息；普通 Header、旧 user_id、数字员工 ID 和邮箱不能替代员工 ID。
8. 按完整 `sub` 白名单授权；仅在未配置白名单时，按已解析的租户段精确匹配 `allowed_tenant_id`。通过后创建 TAG Principal、共享角色映射与审计值，生成 Registry 私有 verified context。

认证与授权通过前不读 POST body、不创建 Tenant/STS provider、不打开或恢复历史。TAG 无论缺失、为空、无效或过期都不能降级到 Header、其他 profile 或全局凭证。

### 7.2 JWT 校验细节

- `iss` 精确为 `https://ai.feishu.cn`，Header `typ` 精确为 `tag-identity+jwt`，算法仅 RS256。
- `aud` 必须是与配置原文相等的字符串，不接受数组成员匹配或 URL 规范化。
- iat/nbf/exp 是有界整数 Unix 秒，jti 是非空字符串；满足 `nbf <= now < exp`、`iat < exp <= iat + 300`。
- 文档的 `nbf=iat-60` 是平台说明，不再额外增加 60 秒宽限。无法从未携带的信息校验任务上下文到期时间，只检查令牌寿命上界。
- 复用 JWT v5 的固定算法、WithIssuer、WithExpirationRequired、WithNotBeforeRequired、WithJSONNumber；补充 aud 类型/精确等值、整数日期和寿命上界检查。
- `lark_user_attended=false` 不表示缺员工。允许带委托员工 ID 的定时任务；`lark_chat_type=none` 时不要求 chat ID。
- 数字员工、聊天与 attended 字段不参与授权，不进入稳定 Principal，不要求新增任意字段透传。

### 7.3 错误结果

| 类别 | HTTP 结果 |
| --- | --- |
| 重复、竞争或结构非法的身份 Header | 400 |
| 平台 token 错误，JWT 缺失/无效/过期，错误 alg/typ/iss/aud，缺员工，JWKS 无可用 key | 401 |
| 签名和协议校验通过，但完整 sub 或其租户段不在该接入方配置的授权范围内 | 403 |
| 其他主体、未知或已过期协议会话 | 404 |
| 现有容量与协议冲突 | 保持现有 429/409 等结果 |

白名单拒绝采用独立授权错误，不包装为认证失败。客户端沿用固定错误文本；日志仅输出有界失败类别并遵守 `log.requests=off`。不记录 JWT/token、原始 Header、邮箱、JWKS 正文或原始网络/SDK 错误，不把未验签 claim 当可信调用者。

## 8. JWKS 生命周期与安全限制

按接入方维护独立 verifier/cache，使用现有 JWT v5 与 Go 标准库，不增加通用认证依赖。

| 项目 | 规定 |
| --- | --- |
| 请求地址 | 仅管理员冻结配置；不读取 JWT jku/x5u/内嵌公钥作为信任来源 |
| TLS/重定向 | 正常证书校验，禁止重定向；生产不使用 InsecureSkipVerify |
| 出站身份 | 不携带任何入站凭证 Header/token；kid 不拼入 URL 或文件路径 |
| 获取方式 | 静态 token 通过且 TAG 结构合法后按需加载；启动不联网 |
| 网络上限 | 总超时 5 秒，含等待刷新并发槽；解压后正文最多 1 MiB |
| 密钥上限 | 集合最多 32 项，kid 最多 256 字节，RSA modulus 2048–8192 位 |
| 集合校验 | 严格 JSON；RSA n/e 合法；若有 alg/use/key_ops，须兼容 RS256 验签；重复可用 kid 拒绝 |
| 缓存期限 | 硬 TTL 5 分钟；失败不得延长 TTL |
| 刷新节流 | 每 profile 尝试间隔至少 30 秒，成功和失败均计入 |
| 刷新并发 | 每 profile 一个刷新、最多 32 个等待者；Registry 同时最多 4 个刷新 |

缓存新鲜且 kid 命中不联网。未知 kid 或缓存过期可触发一次合并刷新，每请求最多一次，不循环重试；刷新后仍找不到则拒绝。已知 kid 的坏签名不触发刷新。

网络操作在锁外。共享刷新使用 Registry 生命周期 context 和独立 5 秒期限；等待者可随请求取消退出，首个等待者断开不取消其他请求的刷新。超额等待者拒绝，不建立随 kid 增长的负缓存。

成功获取后原子替换集合，移除的 key 立即淘汰。刷新失败时，未到 TTL 的可信旧 key 可验证已知 kid；未知 kid 或过期缓存均拒绝，不无期限使用 stale key。

缓存只存公钥与时间，不存 JWT/员工数据，不持久化，不常驻轮询。Registry 关闭取消并回收刷新，要求无竞态和 goroutine 泄漏。

本期不声称完全防重放。同一有效 JWT 可能用于多个 MCP 协议请求，不能把 jti 当一次性票据；可结合 `(iss, aud, jti)` 与业务请求标识关联审计，但不增加通用幂等系统或自动重放未知执行结果。

## 9. 身份、会话与权限

### 9.1 固定身份映射

| TAG 字段 | 内部身份 |
| --- | --- |
| lark_user_id | UserID，必需 |
| lark_user_email | Email，可选 |
| sub 的租户段 | TenantID |
| sub 的智能体段 | AgentID |

`sub` 标识智能体，不是员工。`lark_agent_id` 是绑定数字员工的通讯录账号，不替代 lark_user_id；claw_token 不替代完整 sub；后端 custom_agent_id 不授予入站权限。

### 9.2 Principal 隔离

新增认证模式 `tag_jwt`，使用现有多接入 v3 编码：

```text
["principal-v3", namespace, access_party_id, "tag_jwt",
 tenant_id, agent_id, "user_id", lark_user_id]
```

仅在接入方 ID 与 UserID 均非空时允许此模式。单接入 makePrincipal 继续拒绝 tag_jwt，TAG 不回退 Email 主体。

旧 jwt/headers 的 v2/v3 编码完全不变。TAG 仍使用 identity-v3，但与相同作用域的 HS256/Header 主体隔离；不增加 v4，不复用或迁移旧历史。

email、key/kid、平台 token、iat/nbf/exp/jti、claw_token、chat 和 attended 不进入稳定 ID。相同接入方/tenant/agent/员工的 token、签名 key、邮箱或聊天来源变化不改变主体；不同接入方、作用域、员工或认证方式不能共享协议会话、Tenant cache 或历史。

### 9.3 短期 JWT 与会话

沿用现有 http_sessions：

- 同主体的新 JWT 可以在会话仍存活时更新 expiry。
- 每条 lease/stream 截止于 `min(最大 stream 时长, 本请求 exp)`；后续请求不延长已打开 stream。
- 已过期会话不能复活，须重新 initialize；SSE 断开后按现有规则重建。
- 每次请求重新验签，不能只在 initialize 校验。

### 9.4 STS 与云权限

TAG JWT 不是阿里云凭证，不透传给 Data Agent。保留 SDK 默认凭证链，再 AssumeRole 到共享 default_role。

RoleSessionName 仅作审计，不决定角色或云端行列权限。TAG 的缓存 Tenant/STS provider 保留首次初始化时的审计名；选择 email 时，后续签名邮箱变化不改变主体、角色或缓存归属，也不因审计名变化拒绝调用，但不会自动重建 provider 更新该审计名。每次请求仍要求选中的签名审计字段存在，角色与业务默认值的一致性检查不放宽；旧模式的审计一致性行为保持不变。推荐使用稳定 user_id 作为审计字段。

多接入本期没有员工白名单或差异角色绑定；管理员必须接受共享角色的权限范围，否则另行设计权限体系。逐员工资源权限验收不能由本地会话隔离代替。

## 10. 验收矩阵与交付门槛

### 10.1 本地自动化

| 层级 | 必须覆盖 |
| --- | --- |
| 配置 | 旧配置不变、TAG/HS256 共存；provider/字段/类型/空值/互斥/环境/URL/sub；旧单接入拒绝新字段；默认值幂等、深复制、秘密文件保护 |
| JWT | 合成 RS256 正例；RS384/PS256/HS256/none；坏签名/kid/typ/iss/aud/nbf/exp/iat/jti；aud 路径/斜杠/数组；重复 JSON/超限；员工必需/精度；完整 sub 和 claw_token |
| JWKS | 本地 TLS；n/e/用途/算法/重复 kid；空集/坏 JSON/超限/超时/重定向；缓存/刷新/轮换/TTL/失败节流；并发合并/等待上限/接入域隔离/取消与关闭 |
| 认证与 Resolve | 双凭证任一失败拒绝；不降级/跨 profile key；仅验签后授权；拒绝先于 body/STS/历史；审计、provider 参数和 Tenant 缓存复用 |
| 主体隔离 | 不同 provider/接入方/tenant/agent/员工隔离；token/key/exp/聊天变化保持主体；旧编码不变 |
| MCP | HTTP/SSE initialize → notification → list → call；跨主体 POST/GET/DELETE/message；拒绝不影响原 owner；续期/轮换/stream 截止/过期不可复活 |
| 独立进程 | 安装文档增加 TAG 第三份 YAML；真实 main 子进程、本地 TLS JWKS、合成凭证；原两份示例继续通过、真实云出站仍阻断 |
| 全量回归 | 旧单接入 groups/default、旧多接入、stdio、现有工具、日志脱敏与历史所有权 |

复用现有真实 ValidateTransport、fake provider、HTTP/SSE 请求与生命周期 fixture；不能只使用跳过配置校验的 helper 验收。

### 10.2 真实平台与云端门槛

另行授权后分别验证：

1. 企业自建静态鉴权插件、支持 JWT 的认证类型、JWT 身份传递开关，以及管理员共享默认 token。
2. 所选 transport 全部真实请求同时携带双凭证，包括 notifications、GET/DELETE 或 SSE message。
3. 不同员工无需填写 token，但 lark_user_id 随实际员工正确变化；缺员工和无权限完整 sub 被拒绝。
4. 至少一次短期 JWT 更新、续期/重连；不以合成 JWT 或 dacli 代替真实平台证据。
5. 有界、已授权的 STS 与只读 Data Agent 调用；云端拒绝不能换角色/凭证重试。

任一方法无法携带必要凭证，阻断该 transport 的交付；不取消 token 或豁免协议方法。真实消息、定时任务触发与云端请求都需要授权，不能修改权限或部署来制造测试结果。

分别记录“本地通过”“飞书双凭证通过”“STS/只读调用通过”和“云权限验收”状态；不得把共享角色/本地隔离写成差异员工云权限证明。

## 11. 分阶段实施计划

### P0：初始 SPEC 交付（已完成）

仅新增本文，审查官方依据、配置、错误与验收契约，标明尚未实现/联调。检查 diff 无真实凭据或身份值。不修改源码或既有配置，不运行构建测试，不提交或推送。

### P1：配置契约（已实现并通过本地验证）

- 修改 `internal/config/multi_agent.go`、`multi_agent_yaml.go`，必要时修改 `config.go/security.go` 的默认值和旧单接入误用拒绝入口。
- 复用 agentYAMLFields、validateSources、applyAgentDefaults、ValidateTransport 和 secret-file 保护。
- 增加配置/环境/冻结测试，确保新结构深复制和旧配置回归。

完成标准：真实 Load/ValidateTransport 接受合法 TAG 配置，非法组合启动拒绝，旧行为不变。

### P2：TAG/JWKS verifier（已实现并通过本地验证）

- 新增 `internal/tenant/tag_jwt.go`、`jwks.go` 及测试；复用 strictJWTJSON、JWT v5 RS256、NormalizeIdentity。
- 在 registry.go 接入按 profile 隔离的 verifier 生命周期，不改变旧 VerifyJWT 或 STS 语义。
- 本地测试网络、key、缓存、轮换、并发、取消与关闭，不请求真实 JWKS/STS。

完成标准：JWT/JWKS 正反例通过，算法/接入域分离，缓存/网络/并发有界，无过期缓存降级或凭证泄漏。

### P3：认证、Principal 与协议回归（已实现并通过本地验证）

- 修改 tenant/agents.go 的 verifier 分派、TAG 强制身份与白名单授权；修改 principal.go 的仅多接入 tag_jwt 模式。
- 扩展 tenant 的 agents/security/audit/cache 测试，以及 MCP agents/http_transport/http_lifecycle 测试，必要时新增 tag_auth_test.go。
- 原则上复用 server.go、http_transport.go、http_sessions.go 和 storage.go，仅在测试证明必需时聚焦调整。

完成标准：双凭证必需、无降级、全方法隔离与续期成立，拒绝路径不读 body、不调用 STS/历史恢复。

### P4：文档与独立进程 E2E（已实现并通过本地验证）

- 更新 server/config.yaml.example、server/README.md 和原多接入 SPEC 的阶段链接。
- 更新 MCP skill 的 README.md、SKILL.md、references/INSTALLATION.md、references/ram-policies.md；不重复复制 SPEC 或放宽 token/权限边界。
- 更新 installation_e2e_test.go 的三份文档示例断言、TLS JWKS fixture、子进程环境和出站白名单；保留原示例与真实云出站阻断。

完成标准：安装文档 TAG 配置由真实 main 子进程验证，旧示例继续通过，不删除断言或放宽网络限制绕过测试。

### P5：验证与联调（本地已通过，真实平台未验收）

在 server/ 执行：

```bash
go test -count=1 ./internal/config ./internal/tenant ./internal/mcp
go test -count=1 ./...
go test -race -count=1 ./...
go vet ./...
go mod verify
go test -count=1 -v -run '^TestInstallation' .
make build
```

使用仓库要求的 Go 1.26.10 或更新受支持工具链，不修改要求绕过工具链错误。执行适用的既有 fuzz/source/binary 检查，只记录实际结果。

本地通过后再申请真实平台及有界只读云端联调授权。缺少参数或平台证据时明确标注未验收，不声称生产可用；不擅自提交、推送、发布或修改真实配置、权限与历史。

## 12. 当前验证记录

### 12.1 已完成（2026-12-15，Go 1.26.10）

- 官方文档核实、实现与两轮独立代码审查；TAG 验签/JWKS 的静态审查未见需修复的问题。
- 配置契约、RS256/JWKS、TAG 强制双凭证/员工身份、完整 sub 授权、独立 v3 主体与缓存、安装文档和子进程 E2E。
- 修复审查发现的 TAG 邮箱审计变化导致缓存拒绝问题；首次 STS 审计名保持不变，签名审计字段仍必需，角色/业务映射及旧模式检查不放宽。
- HTTP/SSE 协议、跨身份拒绝、JWT 续期、流截止和过期不可复活；无事件 HTTP GET 的 200/202 成功状态按底层协议库验证，续期请求在流仍活跃时发送。

| 实际执行 | 结果 |
| --- | --- |
| `go test -count=1 ./internal/config` | 通过 |
| TAG Registry、HTTP/SSE 定向集成测试 | 通过 |
| `go test -count=1 ./...` | 通过 |
| `go test -race -count=1 ./...` | 通过 |
| `go vet ./...` | 通过 |
| `go mod verify` | 通过 |
| `go test -count=1 -v -run '^TestInstallation' .` | 通过；包含 TestInstallationTAGE2E 的 HTTP 与 SSE |
| `make build` | 通过；构建工具链为 Go 1.26.10 |
| FuzzPrincipalNamespace / FuzzHTTPMessageBoundary，各 3 秒、2 worker | 通过 |
| `git diff --check` | 通过 |
| 功能回归复跑：10 个 Go 包、571 个顶层测试 | 全部通过，无失败或跳过；包含 56 秒真实 HTTP 长等待 |
| 安装子进程端到端重复 3 轮 | 全部通过，旧单接入/多接入/stdio/TAG 均覆盖 |
| 关键鉴权、隔离、续期与关闭重复 5 轮 | 全部通过 |

子进程 E2E 使用安装文档第三份配置、真实 main 进程、合成 RS256 JWT、可信本地 TLS JWKS 和 SDK/STS/Data Agent mock；验证全方法双凭证、拒绝先于云调用、同主体 key/expiry 更新、共享角色审计、结果与历史，以及接入方/tenant/agent/员工隔离。出站白名单继续阻断真实云端，模拟结果不能作为真实平台或云权限证明。

### 12.2 真实云端分析验收（2026-12-15，现有单接入配置）

用户明确授权使用现有配置和已授权数据库执行真实分析，另行批准仅将 `server/config.yaml` 从 0644 收紧为 0600。配置内容、平台 token、SDK 默认凭证链、RAM/信任策略保持不变，未启用文件安全检查绕过开关。

使用当前构建的真实 MCP Server 和现有单接入身份，通过本地 Streamable HTTP 调用 MCP 工具；没有 mock、Python SDK 替代、测试 TLS fixture 或直接 Data Agent API 调用。云端入口为现有杭州区配置，通过现有 STS 角色访问已导入的 chinook 数据库。

| 步骤 | 实测结果 |
| --- | --- |
| MCP 握手与 tools/list | 成功，19 个工具 |
| 数据库与表发现 | 真实 data_agent_list_workspace_databases / data_agent_list_imported_tables 返回 chinook、album、artist；创建前重新读取数据库元数据 |
| 创建云端分析会话 | `<verified-session-id>`，lite，只读 COUNT 聚合，不读取个人/业务明细、不修改数据库；真实会话标识仅保留在本地验证记录 |
| 等待 | data_agent_wait_result 返回 status=completed、reason=completed；会话创建至完成约 24.4 秒 |
| 结果 | data_agent_result 返回 album=347、artist=275；返回的表格与持久化 pending_tool_output 一致，error_message 为空 |
| 状态 | 独立 MCP 协议连接读取同一 session，status=completed、checkpoint=444 |
| 历史 | include_history=true 返回同一 session，source=local；identity-v2 中 status.json 与 owner.json 匹配 |
| 重启恢复 | 仅重启临时验证进程；同一身份重新读取历史、状态和结果，session ID、完成状态及 347/275 均一致，poll_seq 重置为 0 |
| 清理 | 临时验证进程已结束，未停止既有其他 MCP 服务；保留分析会话及其历史 |

MCP 返回的 SQL：

```sql
SELECT 'album' AS table_name, COUNT(*) AS row_count FROM album
UNION ALL
SELECT 'artist' AS table_name, COUNT(*) AS row_count FROM artist;
```

此次证明现有单接入身份 → MCP → STS → 真实 Data Agent 分析 → 等待/结果 → 历史持久化与重启恢复，不是飞书 TAG 身份 JWT 的真实签发验收，也不证明差异员工云端权限。

### 12.3 未验收与外部门槛

- 未提供真实飞书 JWKS、完整 sub、登记的公开 MCP URL 和插件管理授权；TAG 平台签发、全方法双凭证与续期/重连未验收。
- 现有单接入的真实 STS/只读 Data Agent 流程已通过；TAG 实际平台到云端、差异员工云权限及生产部署仍未验收。
- 除获批的配置文件权限收紧和正常分析历史生成外，未修改真实配置内容、凭据、RAM/信任策略或既有历史，未提交、推送或发布。
- 当前未安装独立漏洞/秘密扫描工具 govulncheck、gitleaks、semgrep，未运行这些扫描；本次离线敏感检查见下节，vet、fuzz 和敏感信息检查不替代漏洞扫描。

### 12.4 仓库文档与敏感信息检查（2026-12-15）

- 同步根 README、MCP Skill/Server README、运行时说明、安装与权限文档，明确“现有单接入真实云端已通过”与“真实飞书 TAG 仍未验收”的边界；保留三份安装 YAML 和原有安全约束。
- 将真实云端会话 ID 改为 `<verified-session-id>`，文档只保留聚合结果和验收结论。真实标识与运行产物保留在本地、不进入仓库。
- 扫描范围：Git 跟踪文件和非忽略新增文件，共 220 个文本文件；未扫描全部 Git 历史、忽略的工作树/缓存/日志/二进制，也未向第三方上传内容。
- 使用本地规则检查云 AK、GitHub/Slack token、完整 JWT/PEM 私钥、签名/带 token 的 URL、凭据 URI 和敏感赋值，并在内存中比对本地三项真实凭据的原文、URL 编码和 JSON 转义副本。未发现真实凭据匹配；69 处候选经人工上下文复核属于合成测试数据、占位符或公开地址，不仅凭测试文件名排除。
- 补查真实云资源/账号/工作空间/会话标识、手机号和邮箱模式，文档未见残留；额外联系地址候选为测试中的非法 userinfo 场景。
- 本地 config.yaml/.env 均为 0600，并确认由 Git 忽略；未将它们或运行产物加入暂存区。
- 现有 AK 扫描器 `config-check` 返回 ok=true，说明 hook 安装配置有效；本次没有提交/推送，未执行提交 hook，也不把该安装检查当作内容扫描结果。
- 文档更新后的 `TestInstallation` 通过，`git diff --check` 通过。本检查不能排除规则外未知秘密，不代表全历史或生产发布已验收。
