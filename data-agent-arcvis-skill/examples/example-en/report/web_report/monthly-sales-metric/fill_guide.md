# fill_guide (schema_version 1)

This theme demonstrates cell direct-read of a `required_execution: true` metric; `monthly-sales-overview` still demonstrates file direct-read. Reuse the original business name "Monthly Sales Volume" and SQL from `metrics/METRIC-001.yaml`, without a separate retrieval key or metrics.jsonl.

### report_month (reporting month)

Source: objective_1/G1

Fill a yyyyMM string such as `202512`, matching the metric's `month` parameter. Retrieve all channels and tracks for that month, without channel or track filters.

### sales_rows (monthly sales)

The schema carries `x-direct-read-allowed`. Output this read instruction instead of copying or recalculating numbers.

Source: objective_1/G5; read instruction: `{"$read":{"source":"cell:DATA-Monthly Sales Volume","orient":"records","column_map":{"monthly_sales":"monthly_sales"}}}`

The source DATA has exactly 1 row and 1 column named `monthly_sales`, mapped to the same field name. The resolved shape is `[{"monthly_sales":100000}]` (mock only). The cell name exactly matches the required manual's `metric_name`; it is not a deliverables file.

### Engineering injection and local preview

The template also uses `M = D.__jarvis_metrics__ || {}` and `M["Monthly Sales Volume"]` to show the same DATA result through JS. `__jarvis_metrics__` is the engineering-injected namespace, not an LLM-filled field; the schema declares neither `metrics` nor `__jarvis_metrics__`.

`sample_data.json` includes both resolved `sales_rows` and mock DATA under the new namespace, each with the value 100000. The LLM is not asked to fill two numbers. The preview script injects mock data only; it executes neither SQL nor cell resolution. Runtime acceptance still checks that the required result equals the sales total in the channel file. Zero displays as 0; missing or nonnumeric results display "Data unavailable", without switching sources.
