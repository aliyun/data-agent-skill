# fill_guide（schema_version 1）

本主题演示 `required_execution: true` 指标的 cell 直读；原 `monthly-sales-overview` 主题仍演示文件直读。复用 `metrics/METRIC-001.yaml` 的原始业务名「当月销量」与既有 SQL，不另建英文取数键，不携带 metrics.jsonl。

### report_month（报告月份）

来源：objective_1/G1

填写 yyyyMM 字符串（如 `202512`），与指标的「月份」参数一致。指标须取该月全渠道、全部曲目，不增加渠道或曲目筛选。

### sales_rows（当月销量）

schema 已标记 `x-direct-read-allowed`。输出如下读取指令，禁止手抄或重算数字。

来源：objective_1/G5；读取指令：`{"$read":{"source":"cell:DATA-当月销量","orient":"records","column_map":{"当月销量":"monthly_sales"}}}`

源 DATA 为 1 行 × 1 列，列名「当月销量」映射为 `monthly_sales`；resolve 后是 `[{"monthly_sales":100000}]`（仅 mock 演示值）。cell 名精确匹配必执行手册的 `metric_name`，不声明 deliverables 文件。

### 工程注入与本地预览

模板另用 `M = D.__jarvis_metrics__ || {}`、`M["当月销量"]` 展示同份 DATA 结果，只有读取方式不同。`__jarvis_metrics__` 是工程注入的新命名空间，不属于 LLM 填充字段；schema 不声明 `metrics` 或 `__jarvis_metrics__`。

`sample_data.json` 同时给出 resolve 后的 `sales_rows` 和新命名空间中的 mock DATA；两处均为 100000，不能理解为需要 LLM 填两份数字。预览脚本只注入 mock 数据，不执行 SQL 或 cell resolve。真实验收仍须确认必执行结果与渠道文件的销量合计一致。0 正常显示为 0；缺失或非数值结果显示「数据暂不可用」，不回退到另一来源。
