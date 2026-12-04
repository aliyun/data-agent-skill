# 网页报告模板包（standalone）编写契约

本分册是网页报告模板产出的**唯一权威源**，覆盖两种产出形态：技能包内置模板（`report/web_report/<theme_id>/`，推荐与技能合并产出）与独立模板包（单独交付、控制台上传）。模板包是自包含的报告模板：`schema.json`（LLM 填充契约）+ `template.html`（自包含渲染器）+ `manifest.toml`（种类声明），运行期只做一次 LLM JSON 填充 + 字符串注入，零构建；内置模板禁止 `metrics.jsonl`；无技能独立包仅保留不推荐的兼容兜底。按技能指标名读取时消费必执行 DATA 结果，不走报告期第二条 SQL 通道。

本分册**自包含**：模板包的全部契约都写在本文档中，结构校验逻辑由随附脚本 `scripts/validate_template.py` 承载（可执行契约）。模板包完稿后必须跑结构校验与语义一致性审查两道工序，两者都过才算完成。

## 一、两种产出形态与目录结构

| 形态 | 产出位置 | 数据源保障 | 交付方式 |
|---|---|---|---|
| **技能包内置（推荐）** | 技能包 `report/web_report/<theme_id>/` | objective 门禁锁定直读源文件的存在与格式（R4 联动，见第七节） | 随技能包整包交付 |
| 独立模板包 | `<theme_id>/` 单独成包 | 依赖会话产物；metrics.jsonl 仅作不推荐的兼容兜底 | 控制台上传（见第十一节） |

两种形态共用以下核心结构；`metrics.jsonl` 仅允许用于无技能独立包，内置模板禁止：

```
<theme_id>/                       # 目录名即主题 ID，取语义化英文名（如 sales_weekly）
  manifest.toml     # 必需：report_schema = "standalone"（权威判据）
  schema.json       # 必需：JSON Schema（draft 2020-12），LLM 填充契约
  template.html     # 必需：自包含 HTML，含唯一 __REPORT_DATA__ 注入点
  fill_guide.md     # 可选但强烈建议：逐字段填充指引，直接决定填充质量
  metrics.jsonl     # 仅无技能独立包：不推荐的兼容兜底（见 6.4）
  sample_data.json  # 可选（本规范约定）：预览/回归用样例数据，运行期不读取
```

必需文件缺失或违反平台加载约束（见第八节）时，平台显式报错，**不会静默回退**。新编写校验不等同于现平台加载校验：schema `properties` 不得声明 `metrics` 或 `__jarvis_metrics__`；不得把新规范 FAIL 误称为现平台拒载。

用户只要报告模板、没有分析方法沉淀诉求时，仍推荐以「极简技能壳」形态内置产出（数据供给目标 + 模板包），做法见 references/report-structure_zh.md「反向产出：极简技能壳」节。

## 二、AI 引导式澄清（开工前必做）

用户通常只有一份"看起来满意"的 HTML，并不清楚模板化的数据机制。拿到成品 HTML 后，**先逐块梳理页面内容，再向用户确认以下问题**，答案直接决定第三节的 数据归属：

1. **哪些数字 / 明细表希望每次出报告时直接从分析产物搬运？**（合并产出的默认推荐路径：$read 直读，由技能包门禁保证源文件存在且格式稳定，见第四、五节）
2. **哪些数字 / 表格需要每次重新取数？**
   - 带技能时通过 objective 产物或 `required_execution: true` 指标手册保障取数，不用 metrics.jsonl。
   - 点名的项追问权威 SQL / 取数逻辑与数据库，不编造 SQL。
   - 无技能独立包先推荐合并产出；metrics.jsonl 仅保留不推荐的兼容兜底（6.4）。
3. **哪些文字希望 AI 根据每次的分析结果重新撰写？**（结论、建议、异常归因等）
4. **哪些内容是固定不变的？**（页头页脚、栏目标题、图例说明——原样保留在模板里）
5. **报告标题、时间范围是固定的还是每次变化的？**（生成时间用 `{{current_time}}` 占位符，运行期自动替换，不要硬编码）
6. **图表的数据来源同问题 1 / 2**：图表结构（类型、配色）保留，数据剥离。
7. **"列出所有满足 X 的记录"类全量明细表**：必须追问判定条件能否形式化（关键词、正则、字段条件）。能形式化 → 判定条件写入产出该明细的门禁、全量落盘后直读（新鲜 SQL 取数放入 objective 或技能必执行指标）；让 LLM 从分析上下文"找出所有"必然遗漏，**全量明细禁止走 LLM 手填**。
8. **统计口径**：所有指标是否统一按同一时间截止点过滤？存量类指标（销量、保有量）是否有意不设时间过滤？答案直接决定取数与 SQL 的 WHERE 口径（见 9.1）。

问完形成一张"内容块 → 数据来源"清单，与用户确认后再开工。

表结构未知时的探查途径（按优先级）：请用户提供 DDL 或字段说明 → 从历史会话产物（如 notebook 中的 SQL 与 cell 输出）反查列名 → 都拿不到时该数据降级为 LLM 填充。

## 三、核心工作流：成品 HTML → 模板的「反渲染」

成品 HTML 里所有数据都是硬编码的。你的任务是把**视觉结构原样保留**，把**数据全部剥离**，改由运行期注入。逐块内容按下面的决策树判定数据归属（对用户解释时用大白话："这个数字每次出报告时从哪来？"）：

```
这块内容是什么？
├── 数字 / 明细行 / 大表，且技能包有 objective 产出该数据（合并产出的默认路径）
│     → $read 程序直读分析落盘产物（最可靠）
│       报告数字与分析产出物理同源，大表不经 LLM 复述；
│       源文件格式契约由 objective 门禁锁定（第四、五节）
├── 需要翻译 / 归类 / 判断 / 写文案 / 结合当次分析选重点（结论、建议、
│   归因线索…，含数据能直读但内容需灵活加工的）
│     → schema.json 声明字段，LLM 从分析上下文填充
│       fill_guide.md 必须写清楚该字段从哪来、怎么填、禁止什么
├── 可由上面两类数据确定性推导（求和、排序、占比、同比…）
│     → template.html 的 JS 里现算，不要让 LLM 填
└── 按指标名读取（新鲜固定口径取数或具名 DATA 结果）
      → 技能 metrics/METRIC-NNN.yaml 声明 required_execution: true；
        优先已标记且有 fill_guide 声明的 $read cell:DATA-<metric_name>；
        效率优先可用 JS M["原始指标名"] 消费同一 DATA 结果。
        内置模板禁止 metrics.jsonl；无技能独立包仅兼容兜底（6.4）。
```

判定原则：

- **合并产出时数字优先直读**：默认 $read objective 产物，使验证与报告数据同源；按指标名读取须声明 `required_execution: true`，优先 cell 直读，效率优先时允许 JS 消费同一份 DATA 结果；
- **内置模板无第二通道**：即使用户点名实时查询或全量明细也禁止 metrics.jsonl，改由 objective 或技能必执行指标保障结果。无技能独立包仅保留不推荐的兼容兜底；
- **灵活内容不做直读直出**：需要选重点、归纳、组织叙述、结合当次分析上下文的内容，即使数据能直读也走 LLM 填充——直读直出会把灵活加工冻结成固定形状，反而降低报告价值；
- **能 JS 现算的绝不进 schema**——schema 字段越少，填充越稳；
- **全量明细表禁止走 LLM 手填**："列出所有满足 X 的记录"这类需求，判定条件形式化为 SQL 条件 / 正则（如 DTC 码用 `REGEXP '[PBCU][0-9][0-9A-Z]{3,5}'`），由门禁保全量落盘走直读，或技能必执行指标的完整 DATA 结果；独立 metrics.jsonl 仅兼容（6.4）。这是完整性硬要求，即使用户没提也要引导形式化；
- LLM 字段必须是"分析上下文中真实存在的结果"，fill_guide 里写明禁止臆造；
- LLM 文案中与 KPI 卡/metric 同指标的核心计数，用占位符同源机制（见 6.5）；
- **统计口径先问清**（见第二节问题 8）。

### 具体改造步骤

1. **拆结构**：提取成品 HTML 的 `<style>` 与 `<body>` 骨架，原样保留视觉。第三方 JS 的引入方式按体积分档处理：
   - **体积有限的库（如 ECharts，约 1MB）强烈建议内联**——报告模板须在离线 / 内网等 CDN 不可达环境下自包含可用，外链失效时图表会整片降级为"数据暂不可用"；
   - **体积过大的库先确认是否必须使用**：确需使用时向用户同时提示两重风险（内联会显著膨胀模板体积 / 外链存在 CDN 不可达风险），由用户决策；用户选外链时采用稳定 CDN（如 `https://cdn.jsdelivr.net/npm/echarts@5.5.0/dist/echarts.min.js`）。
2. **剥数据**：删除所有硬编码数字/文案/静态 `setOption({...})` 脚本，记录每处数据的语义（这是 schema 字段名、直读源与 metric name 的来源）。
3. **接注入**：body 末尾放桥接脚本（占位符字面量全文只能出现这一次）：
   ```html
   <script>
   window.__RT_DATA__ = __REPORT_DATA__;
   </script>
   ```
4. **写消费 JS**：统一从别名读数，便于静态校验：
   ```javascript
   var D = window.__RT_DATA__ || {};
   var M = D.__jarvis_metrics__ || {};
   ```
   - `__jarvis_metrics__` 是工程注入的指标命名空间，用 `M["原始指标名"]` 消费；metric_name 须精确匹配技能必执行手册（7.1），保留中文、空格、×、全角括号，不新增键、不要求英文改名；
   - 图表在 `window load` 后初始化（规避容器宽度 0 的时序竞争），并注册 resize；
   - 每个数据源缺失时降级为占位卡片（"数据暂不可用"），**页面不空白、不抛错**；
   - 每个渲染函数用 try/catch 包裹，单点失败不影响其他模块。
5. **写 schema.json**：只声明 LLM 填充 / 直读字段；`properties` **不得声明 `metrics` 或 `__jarvis_metrics__`**。数字 / 大表 / 明细优先标记直读（见第四节）。
6. **写 fill_guide.md**：逐字段说明数据来源（分析上下文中的哪类结果）、格式示例、禁止事项，并标注来源 objective；直读字段追加直读记号与列对照（记号见第五节，联动见第七节）。
7. **做 sample_data.json**：把成品 HTML 里的硬编码值抄回来当样例（含手工 mock 的工程注入命名空间 `__jarvis_metrics__`；直读字段按 resolve 后的平铺形态给样例），用于 preview 回归对比。
8. **两道审查**（见第八、九节）：结构校验 + 语义 review 全部 pass、浏览器确认视觉一致后才算完成。

## 四、$read 程序直读（模板侧契约）

大表 / 明细矩阵类字段，填充时 LLM 可以不抄数据，改输出一条**读取指令**，由程序从源文件直接搬运进 reportData：无抄错、无遗漏（1000 行内不截断），报告数字与源文件物理同源。

### 4.1 指令形状

LLM 在被标记的字段位置输出：

```json
{"$read": {"source": "file:/home/notebook/<sid>/达成率明细.csv", "orient": "records"}}
```

| 键 | 必需 | 说明 |
|---|---|---|
| `source` | 是 | `file:<完整路径>` 或 `cell:DATA-<metric_name>`，登记在会话分析产物清单中；带技能 cell 名须精确匹配必执行指标 |
| `sheet` | 否 | Excel sheet 名，多 sheet 文件必填（指定 sheet 不存在时直接报错，不会兜底） |
| `orient` | 否 | 读取形态：`records` / `columns` / `matrix`，缺省用标记里的建议值 |

程序读取 → 按 orient 变换形状 → （可选）按 column_map 重命名列 → 注入该字段的 reportData 位置。未标记的字段输出 `$read` 会被直接拒绝。

### 4.2 schema 标记写法

在需要直读的 schema 节点（顶层字段、嵌套对象、数组 items 均可）声明 `x-direct-read-allowed`：

```json
{
  "type": "array",
  "items": {
    "type": "object",
    "properties": {
      "raw_text": {"type": "string"},
      "count": {"type": "number"}
    },
    "required": ["raw_text", "count"]
  },
  "x-direct-read-allowed": {
    "orient": "records",
    "column_map": {"原始故障描述": "raw_text", "索赔单数": "count"}
  }
}
```

- `orient`（可选）：该字段的建议读取形态，缺省 `records`；
- `column_map`（可选）：**源列名 → schema 字段名**的确定性重命名表，orient 变换后逐键应用；不配置时源列名必须与 schema 字段名逐字一致；
- 标记不排除手填，但源缺失 / 形状不符须先定位。仅小字段可从已核验结果重建，禁止编造；全量明细或大表不得退回手填（第三节），应修复源/形状契约。

读取技能具名指标时，在消费字段使用上述 schema 标记，再输出如：

```json
{"$read": {"source": "cell:DATA-实销达成率", "orient": "records"}}
```

`DATA-` 后逐字保留原始 metric_name。schema 仍描述 resolve 后行结构（需要时配 column_map）；fill_guide 必须在 objective/gate 来源同行声明精确 cell 源（第五节）。

### 4.3 orient 三形态（输出形状必须与 schema 结构对齐）

| orient | 注入形状 | 适用 |
|---|---|---|
| `records` | 行对象数组：`[{列名: 值, ...}, ...]` | 逐行记录（默认形态） |
| `columns` | 列数组：`{列名: [值, ...], ...}` | 按列消费的成组数据 |
| `matrix` | `[{"name": 首列值, "counts": [其余列数值]}, ...]` | 行名 + 数值向量（每行一个对象，键名固定） |

形状不符时终验打回（附实际注入的数据形状摘要），按摘要修正 orient / source；手填仅限已核验的小字段，不适用于全量明细或大表。

### 4.4 源约束

- `file:` 源仅支持 `.csv` / `.xls` / `.xlsx`，且必须是会话**分析产物清单**中登记的文件——指令指向清单外文件直接报错；
- `cell:` 源仅支持 `DATA-` 指标 cell；带技能时 `cell:DATA-<metric_name>` 须精确匹配 `required_execution: true` 手册（R1），不匹配 objective deliverables 文件名；
- 行数上限 **1000**：超出截断取前 1000 行（截断事实记入日志）。需要全量展示的数据，落盘时保证 ≤ 1000 行（预聚合、分页或汇总），不要指望直读搬全量大表。

### 4.5 形状契约零弹性（重要）

`$read` 只做三件事：**读取、列名重命名、截断**。它没有透视、聚合、派生、类型转换能力：

- 源文件的形状（宽表 / 长表、行粒度、列序）就是契约本身。源文件从宽表改成长表，column_map 立刻断链，直读被打回，须修复源/schema，不得手填全量明细或大表；
- 类型注意：csv / excel 读取的类型推断可能吞掉前导零、把 `N/A` 当缺失——依赖这些脆弱类型的列（编码、单号），落盘时按文本写（前导零加引号或存文本格式）；
- 这就是第五节「直读源文件契约」存在的原因：技能包必须把直读源文件的格式锁死，直读的稳定性 = 源文件格式的稳定性。

### 4.6 大表优先直读

百行级大表超出 LLM 工具读取上限，手抄必截断——这类字段标记 `x-direct-read-allowed`，并在 fill_guide 写明预期源文件与列对照，让程序搬全量。

## 五、直读源文件契约（技能包侧）

合并产出场景下，`$read` 引用的源文件来自技能包 objective 的落盘产物（deliverables）。直读是否稳定，完全取决于源文件格式是否稳定。**被直读消费的 deliverable 必须满足四锁**（objective 侧写法见 references/objective-contract_zh.md，联动校验 R4 见第七节）：

1. **文件名锁**：`deliverables.file` 声明固定文件名（如 `达成率明细.csv`），禁止含日期、批次、序号等可变成分；
2. **列名锁**：`deliverables.columns` 声明完整列名清单（顺序一致）——列名即直读契约，改列名等于改契约，必须同步模板 column_map 与 fill_guide；
3. **形状锁**：门禁 `check` 写明行粒度（一行 = 某月某经销商）、表形态（宽表 / 长表）与行数预期（如"行数 = 产品线数 × 2 期，禁止截断抽样"）；
4. **格式锁**：`csv`（UTF-8、首行表头）或 `xlsx`（多 sheet 时在 check 写明 sheet 名）；行数控制在 1000 行内。

### fill_guide 直读记号

fill_guide 中每个直读字段的分节，在来源记号同一行追加直读声明：

```markdown
### classification.mapping（故障归类映射）

来源：objective_3/G1（直读：故障归类映射.csv）

schema 已标记可直读：优先输出 $read 指令由程序从源文件搬运。
列名对照（column_map）：原始故障描述 → raw_text、索赔单数 → count。
```

文件记号用 `直读：{文件名}`（英文 `Direct read: {filename}`），按 R4 闭合到所标 objective 的 `deliverables`。

cell 记号用新格式，与来源同行：

```markdown
来源：objective_1/G1（直读：cell:DATA-实销达成率）
```

英文等价：`Source: objective_1/G1 (Direct read: cell:DATA-Sales Achievement Rate)`。精确后缀按 R1 闭合到必执行技能 `metric_name`，不查 deliverables 文件。与文件直读一样声明 schema 标记、orient、列对照；cell 列名/形状稳定性属于 DATA 结果契约，不要求文件名/格式锁。

### 迭代纪律：改源文件格式 = 破坏直读契约

技能包迭代时改动被直读文件的文件名 / 列名 / 形态 / 格式，**必须同步模板侧**：column_map（列名变化）→ schema.json（结构变化）→ fill_guide 记号与列对照 → sample_data.json → 重跑第八、九节全量审查。只改一侧会断链，直读字段可能被打回或数据缺失；存量手填兜底可能掩盖漂移，但全量明细或大表不接受该降级，交付前必须修复契约。

## 六、文件契约（自包含，以此为准）

### 6.1 manifest.toml

```toml
report_schema = "standalone"   # 种类声明（权威判据，必须且只能为 "standalone"）
schema_version = "1"           # schema.json 的私有版本，冻结语义
description = "模板描述"        # 建议填写；数据源待补齐等交付备注也写在这里
```

### 6.2 运行期注入的 data 结构

```json
{
  // —— 以下由 LLM 按 schema.json 填充（直读字段输出 $read 指令，程序 resolve 后注入）——
  "title": "...",
  "summary": "...",
  // —— 工程注入命名空间，schema.json 不得声明 ——
  "__jarvis_metrics__": {
    "metric_name_1": {
      "sql": "...",
      "columns": ["列1", "列2"],
      "data": [["值1", "值2"]],
      "data_preview": "...",
      "description": "..."
    }
  }
}
```

- 纯 BI 模板（无 LLM 填充）：schema `properties` 留空 `{}`，运行期跳过 LLM，template.html 消费 `data.__jarvis_metrics__`；
- 可选标记：`<jarvis-metric name="xxx" layout="table" title="标题">` 引用 metrics 数据由工程渲染；`{{current_time}}` 运行期替换为当前时间。

### 6.3 schema.json / fill_guide.md 编写要点

- schema.json 使用 JSON Schema draft 2020-12；
- 每个字段带 `description`，写清语义与格式（LLM 直接读 schema）；
- 数组元素用 `required` 锁全字段，避免半空对象；
- 判断类字段（如"是否对齐"）用 boolean + 一个说明文本字段，别让 LLM 输出"是/否"字符串；
- 大表 / 明细字段标记 `x-direct-read-allowed`（见第四节），标记节点的 items 结构即 resolve 后的形状契约；
- fill_guide 按字段分节，包含：数据来源（上下文哪类产物）、来源 objective 标注（直读字段另加直读记号，见第五节）、示例、禁止事项（禁止臆造、禁止遗漏、计数勾稽关系如 `before + after == count`）。

### 6.4 metrics.jsonl（仅独立包兼容兜底）

**技能内置模板禁止 metrics.jsonl**，包括极简技能壳与用户点名实时查询。取数放在 objective 产物，或声明 `required_execution: true` 的 `metrics/METRIC-NNN.yaml`；JS / jarvis-metric / cell 读取消费同一份技能 DATA 结果。

**无技能独立包不禁止 metrics.jsonl，但不推荐**：仅保留兼容兜底，优先推荐合并产出。该存量通道在报告期查库，可能与分析口径漂移，需核对筛选条件与截止点（9.1）；它不是新内置模板的数据源模型。

参数并非只有精确 `{参数名:值}` 替换。平台先尝试从提问/上下文通过 **LLM 批量补参**；补参失败才可能保留 `{参数名}` 字面量。查询可能为空、非空或报错，取决于 SQL/数据；未按指定输入格式**不保证必然 0 行**。manifest/fill_guide 写清必传参数、日期格式，并核验补参后的 SQL 与结果。

存量文件格式：每行一个 JSON 对象（保留参考示例）：

```json
{"name": "total_sales", "sql": "SELECT COUNT(*) AS 总销量 FROM ...", "description": "总销量", "db_id": "12345678"}
```

| 字段 | 必需 | 说明 |
|------|------|------|
| `name` | 是 | 唯一原始取数名，用 `M["原始名称"]` 或 `<jarvis-metric name>` 消费 |
| `sql` | 是 | 权威查询，支持执行期补全的 `{参数名}` 占位符 |
| `description` | 否 | 口径，含存量指标有意不设时间过滤的说明 |
| `db_id` / `db_name` | 否 | 数据源；为空取会话第一个库数据源 |

保留业务 SQL 与列别名，确需动态参数才用占位符，禁止编造 SQL。省略 db 字段时在 manifest description 说明所需会话数据源。独立存量名称闭合到本文件；带技能名称按 R1 闭合到必执行手册，绝非本第二通道。

### 6.5 LLM 文案核心计数的占位符同源机制（强烈建议）

fill_guide 里写"该数字必须以某 metric 为准"只是 prompt 软约束，LLM 仍可能抄错或另行统计，导致文案与 KPI 卡对不上。对与 metric 同指标的核心计数，升级为模板渲染期替换的**硬约束**：

- schema / fill_guide 约定：LLM 文案中核心计数写 `{metric_name}` 占位符，百分比写 `{pct:metric_name}`；确定性 derived 值（同比环比、组内占比）由 JS 从同源数据计算，不让 LLM 填数字；仅定性解读由 LLM 撰写；
- template.html 提供 fillVars()，通过 scalar(name) / `M[name]` 读取同一份必执行 DATA 结果（或同一 resolve 后 objective 字段）。逐字保留中文、空格、×、全角括号，正则不能仅用 `\w`；捕获键不 trim、不改名。这是物理同源，不是第二条 SQL 通道：

```javascript
function fillVars(text) {
  return (text || "").replace(/\{(pct:)?([^{}]+)\}/g, function(_, isPct, name) {
    var v = scalar(name);              // metric 首行首列
    if (v === null) return "—";        // metric 缺失时兜底
    return isPct ? pct(v) : num(v);
  });
}
// 所有渲染 LLM 文本的函数统一套用，勿遗漏：
// setList(id, (items || []).map(fillVars))
```

- 适用范围：单值型 metric（COUNT/SUM/比率）；多行 metric 的明细数字不适用（应改由表格/图表直出或直读）；
- fill_guide 中给出带占位符的完整示例句，LLM 会模仿示例格式。

## 七、与分析阶段门禁的联动（R1/R2/R4）

带技能模板的每个 metric、LLM 字段、文件/cell 直读源均须有分析阶段归属：objective/gate 来源记号，以及适用时的 R1 必执行指标闭合。无技能独立包不能声称有这些门禁保障。形式化定义与反推工作方法见 references/report-structure_zh.md，此处只列写法要点。

### 7.1 模板取数名联动（对齐 R1）

带技能模板收集 JS `M["原始指标名"]`、`<jarvis-metric name="原始指标名">` 与 `cell:DATA-<metric_name>` 声明/读取指令中的全部字面名称。每个名称须精确匹配 `metrics/METRIC-NNN.yaml` 中会话内唯一的 `metric_name`，且声明 `required_execution: true`；无匹配、重名歧义、required_execution 缺失或为 false 均 FAIL。必执行指标无报告消费者判 WARN，逐条确认。

`metric_id` 是手册引用 ID，不是替代取数键。保留原始业务 metric_name，允许中文、空格、×、全角括号，不新增键字段、不要求英文改名。`ext.report_metrics` 与旧 metrics.jsonl name 匹配不再满足 R1。仅 objective 文件直读无需迁移为必执行指标。无技能独立存量包仅遵循 6.4 兼容规则，不套技能手册联动。

### 7.2 fill_guide.md 的来源标注（对齐 R2）

fill_guide 每个字段的分节内，必须标注该字段内容来自哪个 objective 的门禁产出，统一记号 `来源：objective_N/G<id>`：

```markdown
### summary（一句话总结）

来源：objective_1/G2

从达标判定结论中提炼一句话总结，必须引用具体达成率数值。
禁止臆造结论中不存在的判断。
```

字段无来源标注判 WARN；标注指向不存在的 objective/gate 判 FAIL。直读字段在同一行追加直读记号（见 7.3）。

### 7.3 直读源文件联动（对齐 R4）

文件源分支：fill_guide 中每条「直读：{文件名}」记号：

- 必须与来源记号同一行，形如 `来源：objective_N/G<id>（直读：{文件名}）`；
- 文件名必须出现在所标 objective 的 `deliverables[].file` 中——否则 FAIL；
- 该 deliverable 应声明 `columns` 列名清单（直读源文件无列名契约时 WARN）。

cell 源分支：`来源：objective_N/G<id>（直读：cell:DATA-<metric_name>）` 按 R1 精确闭合到必执行指标，不查 `deliverables[].file`。objective/gate 须存在，schema 标记与 fill_guide orient/列对照须齐备。

schema 含 `x-direct-read-allowed` 而 fill_guide 无文件/cell 直读记号时 WARN；逐字段声明预期源与列对照。

## 八、结构校验与预览

校验分两档，**优先走强校验**；仅当用户环境确实跑不了脚本时才降级弱校验。

### 8.1 强校验（首选）：脚本机器校验

独立模板校验与预览仍 stdlib-only（jsonschema 可选）；模板带技能时校验需 PyYAML 读取指标手册，检查 required_execution / 精确 metric_name。模板目录可以是任意路径：

```bash
# 逐项校验模板包，输出 [pass]/[warn]/[fail] 清单；存在 fail 时退出码非 0
python scripts/validate_template.py <模板包目录>

# 将 sample_data.json 注入 template.html，生成 preview.html（复刻运行期注入语义）
python scripts/preview_template.py <模板包目录>
```

应覆盖的校验项：manifest 必填；schema 合法且 properties 不声明 `metrics` 或 `__jarvis_metrics__`；唯一注入点与 `__RT_DATA__` 桥接；JS/schema 字段一致性；直读标记合法性；JS / jarvis-metric / cell 名精确匹配技能必执行指标；必执行未消费 WARN；内置 metrics.jsonl FAIL（独立存量包仅查行合法性）；fill_guide 来源/字段覆盖；sample 符合 schema（jsonschema 可选）。Python < 3.11 时 manifest 解析降级正则并 WARN。

这是编写验收要求，并非全部属于现平台加载校验。须确认随附校验器已实现新检查；缺口明确人工补验并报告。不得把编写 FAIL 等同于现平台拒载。

技能包整体校验（validate_skill.py）会对 report/web_report/ 下每个主题自动调用 validate_template.py，并额外校验第七节的联动契约（R1/R2/R4）。

**完成定义（DoD）**：

1. 强校验：`validate_template.py` 无 `[fail]`（`[warn]` 需逐条人工确认可接受）；弱校验：清单逐项核对通过 **且已向用户输出风险提醒**；
2. 第九节语义一致性 review 清单逐项核对通过；
3. preview.html 在浏览器中与目标成品视觉一致、图表可渲染（主动打开或引导用户打开 preview.html 确认）；
4. sample_data.json 不含脏数据：数值来自成品或明确标注 mock；
5. preview.html 是本地预览产物，不放进模板包交付内容。

### 8.2 弱校验（兜底）：AI 逐项人工核对

用户环境无 python3 或无法执行脚本时，由 AI **通读模板包文件**，逐项核对以下清单并逐条向用户汇报结论：

- [ ] manifest.toml 含 `report_schema = "standalone"` 与 `schema_version`
- [ ] schema.json 是合法 JSON，`properties` 不声明 `metrics` 或 `__jarvis_metrics__`（新编写校验不等同于平台加载校验）
- [ ] template.html 中注入占位符字面量**恰好出现 1 次**（含注释），且形如 `window.__RT_DATA__ = <占位符>;` 处于 JS 表达式位置
- [ ] JS 读取的每个 `data.字段` 都在 schema properties 声明（或为工程注入命名空间 `__jarvis_metrics__`）
- [ ] `x-direct-read-allowed` 标记的 orient 取值合法（records/columns/matrix）、column_map 为字符串映射
- [ ] 带技能 JS / jarvis-metric / cell 名精确匹配必执行 metric_name；未消费必执行指标逐条确认 WARN；内置无 metrics.jsonl；独立存量 metrics.jsonl 名称/行合法且唯一
- [ ] fill_guide.md 覆盖全部 schema 字段
- [ ] sample_data.json 结构与 schema 一致（肉眼比对）

**走弱校验时，必须向用户明确输出如下风险提醒（不得省略、不得弱化措辞）：**

> ⚠️ 本次未执行脚本机器校验，仅由 AI 人工核对。人工核对可能遗漏问题（尤其是占位符计数、JS 字段一致性这类逐字符检查），模板上传后仍可能出现**加载被拒绝、页面空白或图表不渲染**的情况。强烈建议在任一装有 Python 3 的机器上补跑 `validate_template.py` 后再上传；若坚持直接上传，请在生成首份报告后立即人工核验效果。

预览同理：无法运行 `preview_template.py` 时，可由 AI 手工把 sample_data.json 序列化为 JSON 字符串替换占位符生成 preview.html，并提醒用户该预览未复刻运行期转义语义（`</` 转义等），结果仅供视觉参考。

### 硬约束（平台加载时机器校验，违反即模板不可用）

| # | 约束 |
|---|------|
| 1 | manifest.toml 可解析且 `report_schema = "standalone"` |
| 2 | schema.json 是合法 JSON，properties 不含 `__jarvis_metrics__` |
| 3 | template.html 中 `__REPORT_DATA__` 字面量**恰好 1 次**（按字符串计数，注释里出现也算），且处于 JS 表达式位置 |

### 新编写红线（不等同于现平台加载校验）

- schema properties 不声明 `metrics` 或 `__jarvis_metrics__`，任一声明均为新规范 FAIL。
- 内置模板不含 metrics.jsonl；具名消费者精确匹配 `required_execution: true` 技能 metric_name。编写 FAIL 不代表现平台拒载。

### 软约束（加载不查，靠校验器和自觉，违反则运行期空白/报错）

| # | 约束 | 违反后果 |
|---|------|----------|
| 1 | JS 读取的 `data.字段` 必须在 schema properties 声明（或为工程注入命名空间 `__jarvis_metrics__`） | 渲染时 undefined |
| 2 | 带技能 `<jarvis-metric name>` 匹配必执行 metric_name；独立存量引用匹配 metrics.jsonl | 结果缺失显示占位卡片 |
| 3 | 独立存量 metrics.jsonl 每行合法 JSON 且 name 唯一；内置禁止该文件 | 存量非法行跳过、重名保留首个 |
| 4 | fill_guide.md 覆盖全部 schema 字段 | 填充质量不可控 |
| 5 | `$read` 只出现在标记了 `x-direct-read-allowed` 的字段，source 指向产物清单内对象 | 字段被拒，修复源/形状（全量明细不退回手填） |

### 常见坑

- **注释里写了 `__REPORT_DATA__`**：加载按字符串计数直接拒绝。文档说明一律用别称（如「注入占位符」）。
- **图表初始化过早**：容器还没布局完成宽度为 0，图表画不出来。统一 `window load` 后初始化。
- **metric 列名当契约**：JS 里按中文列名取数（如 `o["索赔数"]`），改 SQL 别名会静默断数。改 SQL 时同步排查 JS。**直读同理**：改源文件列名必须同步 column_map 与 fill_guide 列对照（见第五节迭代纪律）。
- **直读源文件形状漂移**：技能包侧把直读源从宽表改长表（或列改名、行粒度变化），column_map 断链后直读字段被打回；存量手填兜底可能掩盖漂移，但全量明细或大表禁止该降级。改源文件格式必须走第五节迭代纪律。
- **LLM 字段吃掉整段 HTML**：schema 字段值只应是文本/结构化数据，允许 `<strong>` 级轻量强调，禁止让 LLM 输出整段 HTML 结构。
- **`{{current_time}}`**：运行期替换为当前时间，模板里不要硬编码生成时间。
- **注入转义**：系统自动做 `</` → `<\/`、U+2028/U+2029 转义，模板作者无需处理；数据里含 `</script>` 字样是安全的这一点依赖桥接写法处于 JS 表达式位置。

## 九、语义一致性与有效性审查（后处理必做）

结构校验器只能查「能不能加载」，查不出「数字对不上、口径打架」这类语义问题。模板包结构就绪后（含每次迭代改版后），必须通读全部文件做一轮交叉 review，逐项核对以下清单。以下每条都来自真实翻车案例。

### 9.1 SQL 口径统一

- 同一事实表的所有 metric，WHERE 过滤口径必须一致（尤其时间截止过滤）。典型翻车：分布类 metric 带 `date<='{截止日}'` 而总数 metric 不带，库里一旦有晚于截止日的数据，KPI 卡与分布图合计立刻对不上。**逐条列出各 metric 的 WHERE 子句对照检查**；
- 技能指标消费者须使用与 objective/gate 口径一致的必执行 DATA 结果，内置模板不得另写报告 SQL。仅独立存量 metrics.jsonl 属第二通道，其 WHERE 口径须与可用分析产物对照；
- 存量类指标（销量、保有量）不带时间过滤可能是有意为之，与用户确认后在 metric description 注明口径即可；
- CASE WHEN 逐分支检查死分支（前面的条件已拦截、后面分支永不命中）。

### 9.2 同一数字多处出现必须物理同源

- 同一指标出现在 KPI 卡、表格、LLM 文案多处时，禁止各处独立取数；
- LLM 文案中的核心计数优先用 6.5 的占位符机制，把 prompt 软约束升级为渲染期替换的物理保证；
- 图表与表格展示同一维度时必须**同源同序**（消费同一数组、同一排序），禁止图表读 metric、表格独立手填/重算数据的双轨；resolve 后 cell 字段与 JS 可共享同份必执行 DATA；
- `$read cell:DATA-<metric_name>` 与 `M["原始指标名"]` 可并存，前提是消费**同一份必执行 DATA 结果**且筛选/粒度一致，不因读取方式不同就视为双轨。独立 SQL、无关文件结果或 LLM 重算同一数字才是禁止的双轨；objective 文件直读的同一数值也应各处复用同源结果；

### 9.3 粒度与文案一致

- 图表横轴粒度 = 表格行粒度 = 表头/标题文案。改数据粒度（如"失效大类"改"失效模式"）后，**全文 grep 旧粒度名词**：小节标题、表头、空态文案、manifest description 一并改，一处残留就是一处误导。

### 9.4 schema 孤儿字段审计

- 逐字段确认在 template.html 有消费者。结构迭代后失去消费者的字段（模板不再渲染但 schema 仍 required），要么降级为可选并在 description 注明"模板不渲染，仅供 LLM 推理"，要么删除并同步 sample/fill_guide。

### 9.5 sample_data 勾稽

sample 是 LLM 的模仿对象，sample 里的错误会被逐次生成放大：

- **内部勾稽**：分项加总 = 总数；跨 metric 相互印证（分布明细各段合计 = 汇总 metric 的对应值）；
- **文案与数据一致**：sample 文案里引用的数字必须与 sample metrics 的数值一致，禁止文案写 18651 而 metric 是 9860；
- **覆盖 schema 全部契约**：schema description 要求"必须覆盖五类内容"，sample 就必须给全五类——sample 缺一类，LLM 就会缺一类；
- **直读字段按 resolve 后形态给样例**：直读字段在 sample_data 中给平铺后的行对象数组（与 orient 产出一致），并填 guide 中给出同一份样例，避免 LLM 以为要手抄全表。

### 9.6 渲染函数防御一致性

- 同类渲染函数的兜底逻辑必须一致：都有空数据 fallback、超长文本都截断（如统一 100 字符 + "..."）。一个表截断另一个不截，长文本场景就破版。

### 9.7 直读契约对照（有直读标记时）

- 文件字段：fill_guide 源文件 ↔ schema orient/column_map ↔ objective 门禁 deliverables，逐字核对列名、粒度、形状。cell 字段：同行 `直读：cell:DATA-<metric_name>` ↔ schema 标记/形状 ↔ 必执行手册及 DATA 列名；按 R1 精确核对原始名称，不查 deliverables 文件；
- 行数勾稽：门禁的行数预期 vs 模板展示需求（如报告要 12 个月，源文件必须正好 12 行），且 ≤ 1000 行；
- 类型脆弱点：前导零、`N/A`、千分位逗号数字——确认源文件落盘格式不会触发读取时的类型误判。

### 9.8 沉淀模板专属断言脚本（建议）

- 通用校验器管结构；模板专属的语义断言（口径过滤断言、勾稽等式、死分支断言、旧名词零残留断言、直读列名契约断言）写成模板目录外的 ad-hoc python 脚本，每次改版复用防回归。

## 十、迭代改版流程（模板已存在时）

对已交付模板提改版需求时按以下步骤，**禁止只改一处**——一个需求常横跨 template/schema/fill_guide/metrics/sample 五处：

1. **通读现状**：完整读全部文件，弄清改动波及面后再动手；
2. **实施改动**：新增数据先过第三节决策树判定归属；改粒度/删字段时按 9.3 / 9.4 排查连带改动；新增 metric 或 schema 字段时同步补第七节的联动声明与来源标注；改直读源文件格式时按第五节迭代纪律同步模板侧；
3. **版本同步三件套**（最容易落下，每次必查）：
   - manifest.toml：schema 有变则 `schema_version` 递增；文件头追加 `# vN（schema_version X）：变更摘要` 注释；description 与现状一致（删掉的模块别再出现在描述里）；
   - fill_guide.md：首行版本号与 manifest 同步；
   - sample_data.json：新增 metric 补样例，且与既有样例勾稽（9.5）；
4. **重跑完整审查**：结构校验 + 预览 + 第九节 review 全量重做，不能只验证本次改动点——上次的一致性可能被这次改动打破；
5. **数据侧问题透明化**：模板层无法修复的问题（如维表缺映射导致展示代码值），记入 manifest 备注并明确告知用户，不要静默吞掉。

## 十一、交付

**独立模板包**通过校验和预览确认后，引导用户自行上传：

1. 打开 **DataAgent 控制台**，点击任意历史会话
2. 点击右侧栏目的 **"应用"**
3. 点击 **"自定义网页"**，再点击 **"上传主题"** 图标
4. 按照页面引导操作，上传制作好的模板包

注意事项：

- 模板仅支持平台侧固化后使用，**不支持会话内直传模板**
- **仅做过弱校验（未跑脚本）的模板包，上传前必须再次向用户重申第 8.2 节的风险提醒**，由用户确认后再引导上传
- `preview.html` 是本地预览产物，**不推荐**包含在上传内容里；即使一并上传，平台加载时也会忽略它，不会导致加载失败

**技能包内置模板**随技能包整包交付（/load-skill 加载使用），模板与门禁的联动契约（R1/R2/R4）在技能包校验时一并核验；交付前审计对报告部分的要求见 references/quality-checklist_zh.md。
