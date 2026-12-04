import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml

import validate_skill as skill
import validate_template as template


class ValidatorTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.skill_dir = self.root / "test-skill"
        self.theme = self.skill_dir / "report" / "web_report" / "test-theme"
        self.theme.mkdir(parents=True)
        (self.skill_dir / "metrics").mkdir()
        (self.skill_dir / "SKILL.md").write_text(
            "---\nname: test-skill\ndescription: Test skill\narchetype: quest\nprovenance: official\n---\n",
            encoding="utf-8",
        )
        (self.theme / "manifest.toml").write_text(
            'report_schema = "standalone"\nschema_version = "1"\ndescription = "Test"\n',
            encoding="utf-8",
        )
        self.write_json("schema.json", {"type": "object", "properties": {}})
        self.write_json("sample_data.json", {})
        self.write_html("")
        template.results.clear()

    def write_json(self, name, data):
        (self.theme / name).write_text(json.dumps(data, ensure_ascii=False), encoding="utf-8")

    def write_html(self, js):
        (self.theme / "template.html").write_text(
            "<script>window.__RT_DATA__ = __REPORT_DATA__;\n"
            "var D = window.__RT_DATA__ || {};\n"
            "var M = D.__jarvis_metrics__ || {};\n"
            f"{js}</script>",
            encoding="utf-8",
        )

    def metric(self, name, required=True, number=1):
        data = {"metric_id": f"METRIC-{number:03d}", "metric_name": name, "sql_template": "SELECT 1"}
        if required is not None:
            data["required_execution"] = required
        (self.skill_dir / "metrics" / f"METRIC-{number:03d}.yaml").write_text(
            yaml.safe_dump(data, allow_unicode=True), encoding="utf-8"
        )

    def assert_catalog(self, expected):
        catalog = template.load_required_metrics(self.skill_dir)
        self.assertEqual((catalog.required, catalog.problems), expected)
        self.assertTrue(catalog.names_complete)
        self.assertFalse(catalog.invalid_names)

    def check_metrics(self):
        template.results.clear()
        template.check_metrics(self.theme, (self.theme / "template.html").read_text(encoding="utf-8"))
        return template.results

    def assert_no_fail(self, results):
        self.assertFalse(any(line.startswith("[fail]") for line in results), results)

    def assert_fail(self, results, message):
        self.assertTrue(any(line.startswith("[fail]") and message in line for line in results), results)

    def linkage(self, objectives=None):
        report = skill.Report()
        skill.check_report_linkage(self.skill_dir, objectives or {}, report)
        return report

    def run_cli(self, filename, path):
        return subprocess.run(
            [sys.executable, str(Path(__file__).parent / filename), str(path)],
            capture_output=True, text=True, check=False,
        )

    def test_chinese_names_spaces_and_symbols(self):
        names = ["工位汇总表（station_summary）", "TOP 问题 ECU 分布", "车型 × 工位", "问题/类别-分布", "ECU 失效（TOP 10）"]
        for number, name in enumerate(names, 1):
            self.metric(name, number=number)
        self.write_html(";".join(f"M[{json.dumps(name, ensure_ascii=False)}]" for name in names))
        self.assertEqual(template.collect_template_metric_names(self.theme), set(names))
        self.assert_no_fail(self.check_metrics())

    def test_single_quotes_and_escaped_quotes(self):
        names = {'问题 "A"', "工位 'B'", "问题\\类别"}
        html = r'''M["问题 \"A\""]; M['工位 \'B\'']; M["问题\\类别"]'''
        self.assertEqual(template.template_metric_names(html), names)

    def test_unicode_escape_read_key(self):
        self.metric("工位")
        self.write_html('M["\\u5de5\\u4f4d"]')
        self.assert_no_fail(self.check_metrics())

    def test_alias_and_direct_access(self):
        html = 'var D = window.__RT_DATA__ || {}; var values = D.__jarvis_metrics__ || {}; values["工位 × ECU"]; D.metrics["销量"]'
        self.assertEqual(template.template_metric_names(html), {"工位 × ECU", "销量"})

    def test_dot_access(self):
        self.assertEqual(template.template_metric_names("M.total; metrics.count"), {"total", "count"})

    def test_missing_required_execution(self):
        for required in (False, None, "true"):
            with self.subTest(required=required):
                self.metric("工位汇总", required)
                self.write_html('M["工位汇总"]')
                self.assert_fail(self.check_metrics(), "布尔值" if required == "true" else "未匹配")

    def test_mismatched_name(self):
        self.metric("工位汇总（station_summary）")
        self.write_html('M["station_summary"]')
        self.assert_fail(self.check_metrics(), "station_summary")

    def test_no_metric_library_does_not_bypass_check(self):
        self.write_html('M["缺失指标"]')
        self.assert_fail(self.check_metrics(), "缺失指标")

    def test_duplicate_metric_names(self):
        self.metric("同名", number=1)
        self.metric("同名", number=2)
        self.assert_fail(self.check_metrics(), "重名")

    def test_invalid_metric_yaml(self):
        (self.skill_dir / "metrics" / "METRIC-001.yaml").write_text("metric_name: [", encoding="utf-8")
        self.assert_fail(self.check_metrics(), "YAML 解析失败")

    def test_invalid_metric_shapes(self):
        for value in ([], {"required_execution": True}, {"metric_name": 1}):
            with self.subTest(value=value):
                (self.skill_dir / "metrics" / "METRIC-001.yaml").write_text(yaml.safe_dump(value), encoding="utf-8")
                self.assert_fail(self.check_metrics(), "metric_name")

    def test_jarvis_metric_uses_required_metric_name(self):
        self.metric("工位 × ECU（汇总）")
        self.write_html('<jarvis-metric name="工位 × ECU（汇总）"></jarvis-metric>')
        self.assert_no_fail(self.check_metrics())
        self.write_html("<jarvis-metric name='未定义'></jarvis-metric>")
        self.assert_fail(self.check_metrics(), "未定义")

    def test_cell_source_in_schema_and_guide(self):
        name = "工位 × ECU（汇总）"
        self.metric(name)
        self.write_json("schema.json", {
            "type": "object", "properties": {"rows": {
                "type": "array", "x-direct-read-allowed": {},
                "description": json.dumps({"$read": {"source": f"cell:DATA-{name}"}}, ensure_ascii=False),
            }},
        })
        (self.theme / "fill_guide.md").write_text(
            f"### rows\n来源：objective_1/G1（直读：cell:DATA-{name}）\n", encoding="utf-8"
        )
        self.assertEqual(template.collect_template_metric_names(self.theme), {name})
        self.assert_no_fail(self.check_metrics())
        objectives = {1: skill.ObjectiveData(gate_ids={"G1"})}
        report = self.linkage(objectives)
        self.assertEqual(report.failed, 0, report.results)
        self.assertFalse(report.warnings, report.warnings)

    def test_cell_source_in_schema_description_without_guide(self):
        name = "工位 × ECU（汇总）"
        self.metric(name, required=False)
        self.write_json("schema.json", {
            "type": "object", "properties": {"rows": {
                "type": "array", "x-direct-read-allowed": {},
                "description": json.dumps({"$read": {"source": f"cell:DATA-{name}"}}, ensure_ascii=False),
            }},
        })
        self.assertEqual(template.collect_template_metric_names(self.theme), {name})
        self.assert_fail(self.check_metrics(), name)

    def test_cell_source_in_json(self):
        self.metric("工位 × ECU")
        self.write_json("sample_data.json", {"rows": {"$read": {"source": "cell:DATA-工位 × ECU"}}})
        self.assert_no_fail(self.check_metrics())
        self.write_json("sample_data.json", {"rows": {"$read": {"source": "cell:DATA-缺失指标"}}})
        self.assert_fail(self.check_metrics(), "缺失指标")

    def test_cell_guide_english_mark_with_parentheses(self):
        text = "Source: objective_1/G1 (Direct read: cell:DATA-工位 × ECU（汇总）)"
        self.assertEqual(template.direct_read_cell_names(text), {"工位 × ECU（汇总）"})

    def test_cell_guide_requires_source_mark(self):
        self.metric("工位汇总")
        (self.theme / "fill_guide.md").write_text("Direct read: cell:DATA-工位汇总\n", encoding="utf-8")
        self.assertGreater(self.linkage().failed, 0)

    def test_schema_reserved_keys(self):
        for key in ("metrics", "__jarvis_metrics__"):
            with self.subTest(key=key):
                self.write_json("schema.json", {"type": "object", "properties": {key: {"type": "object"}}})
                template.results.clear()
                template.load_schema(self.theme)
                self.assert_fail(template.results, key)
                self.assertGreater(self.linkage().failed, 0)

    def test_sample_engine_keys_are_not_llm_fields(self):
        self.write_json("schema.json", {"type": "object", "properties": {}, "additionalProperties": False})
        self.write_json("sample_data.json", {"__jarvis_metrics__": {}, "metrics": {}})
        template.check_sample(self.theme, json.loads((self.theme / "schema.json").read_text()))
        self.assert_no_fail(template.results)

    def test_embedded_jsonl_fails_even_without_duplicates(self):
        (self.theme / "metrics.jsonl").write_text('{"name":"other","sql":"SELECT 1"}\n', encoding="utf-8")
        self.assert_fail(self.check_metrics(), "禁止")
        self.assertGreater(self.linkage().failed, 0)

    def test_standalone_jsonl_is_warning_not_failure(self):
        standalone = self.root / "standalone"
        standalone.mkdir()
        self.theme = standalone
        (standalone / "metrics.jsonl").write_text('{"name":"工位 × ECU","sql":"SELECT 1"}\n', encoding="utf-8")
        self.write_html('M["工位 × ECU"]')
        results = self.check_metrics()
        self.assert_no_fail(results)
        self.assertTrue(any(line.startswith("[warn]") and "兼容兜底" in line for line in results))

    def test_standalone_cli_compatibility(self):
        standalone = self.root / "standalone"
        standalone.mkdir()
        for path in self.theme.iterdir():
            (standalone / path.name).write_text(path.read_text(encoding="utf-8"), encoding="utf-8")
        self.theme = standalone
        self.write_html('M["工位 × ECU"]')
        (standalone / "metrics.jsonl").write_text('{"name":"工位 × ECU","sql":"SELECT 1"}\n', encoding="utf-8")
        proc = self.run_cli("validate_template.py", standalone)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("兼容兜底", proc.stdout)
        self.write_json("schema.json", {"type": "object", "properties": {"metrics": {"type": "object"}}})
        proc = self.run_cli("validate_template.py", standalone)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("不得声明保留键", proc.stdout)

    def test_embedded_context_does_not_depend_on_skill_md(self):
        (self.skill_dir / "SKILL.md").unlink()
        self.write_html('M["缺失指标"]')
        self.assert_fail(self.check_metrics(), "未匹配")

    def test_standalone_missing_cell_only_warns(self):
        self.theme = self.root / "standalone"
        self.theme.mkdir()
        self.write_html('M["会话指标"]')
        results = self.check_metrics()
        self.assert_no_fail(results)
        self.assertTrue(any(line.startswith("[warn]") and "DATA cell" in line for line in results))

    def test_standalone_malformed_jsonl_fails(self):
        self.theme = self.root / "standalone"
        self.theme.mkdir()
        (self.theme / "metrics.jsonl").write_text('[]\n{"name":[],"sql":"SELECT 1"}\n', encoding="utf-8")
        self.write_html("")
        self.assert_fail(self.check_metrics(), "非法")

    def test_unused_required_metric_warns_across_all_themes(self):
        self.metric("未使用")
        report = self.linkage()
        self.assertEqual(report.failed, 0, report.results)
        self.assertTrue(any("未被任何模板读取" in message for message in report.warnings))
        other = self.theme.parent / "other"
        other.mkdir()
        (other / "template.html").write_text('M["未使用"]', encoding="utf-8")
        report = self.linkage()
        self.assertFalse(any("未被任何模板读取" in message for message in report.warnings))

    def test_file_direct_read_linkage_is_preserved(self):
        (self.theme / "fill_guide.md").write_text(
            "Source: objective_1/G1 (Direct read: detail.csv)\n", encoding="utf-8"
        )
        objectives = {1: skill.ObjectiveData(gate_ids={"G1"}, deliverables={"detail.csv": True})}
        self.assertEqual(self.linkage(objectives).failed, 0)
        self.assertGreater(self.linkage({1: skill.ObjectiveData(gate_ids={"G1"})}).failed, 0)

    def test_mixed_file_and_cell_sources_both_validate(self):
        self.metric("A")
        (self.theme / "fill_guide.md").write_text(
            'Source: objective_1/G1 Direct read: x.csv {"$read":{"source":"cell:DATA-A"}}\n',
            encoding="utf-8",
        )
        self.assertGreater(self.linkage({1: skill.ObjectiveData(gate_ids={"G1"})}).failed, 0)
        self.assertEqual(self.linkage({1: skill.ObjectiveData(gate_ids={"G1"}, deliverables={"x.csv": True})}).failed, 0)

    def test_cell_name_with_extension_is_not_a_file_source(self):
        self.metric("汇总.csv")
        (self.theme / "fill_guide.md").write_text(
            "Source: objective_1/G1 (Direct read: cell:DATA-汇总.csv)\n", encoding="utf-8"
        )
        self.assertEqual(self.linkage({1: skill.ObjectiveData(gate_ids={"G1"})}).failed, 0)

    def test_multi_document_metric_merges_with_body_override(self):
        text = (
            "---\nname: 当月销量\nrequired_execution: false\nsql_template: SELECT 0\n---\n"
            "metric_id: METRIC-001\nmetric_name: 当月销量\nrequired_execution: true\n"
            "sql_template: |\n  SELECT SUM(sales_qty) FROM sales WHERE month = '{月份}'\n"
        )
        path = self.skill_dir / "metrics" / "METRIC-001.yaml"
        self.write_html('M["当月销量"]')
        for content in (text, f"```yaml\n{text}```\n"):
            with self.subTest(fenced=content.startswith("```")):
                path.write_text(content, encoding="utf-8")
                self.assert_catalog(({"当月销量"}, []))
                for filename, target in (("validate_template.py", self.theme), ("validate_skill.py", self.skill_dir)):
                    proc = self.run_cli(filename, target)
                    self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)

    def test_multi_document_metric_is_one_record_not_independent_metrics(self):
        path = self.skill_dir / "metrics" / "METRIC-001.yaml"
        path.write_text(
            "metric_name: 前段名\nrequired_execution: true\nsql_template: SELECT 1\n"
            "---\nmetric_name: 后段名\n---\n[]\n---\n", encoding="utf-8",
        )
        self.assert_catalog(({"后段名"}, []))
        path.write_text(
            "metric_name: 后段名\nrequired_execution: true\nsql_template: SELECT 1\n"
            "---\nrequired_execution: false\n", encoding="utf-8",
        )
        self.assert_catalog((set(), []))

    def test_name_fallback_matches_platform_first_nonempty_string(self):
        path = self.skill_dir / "metrics" / "METRIC-001.yaml"
        self.write_html('M["原始 业务名 ×（汇总）"]')
        for value in (None, "", "  ", 1, [], " 原始 业务名 ×（汇总） "):
            with self.subTest(metric_name=value):
                path.write_text(yaml.safe_dump({
                    "metric_name": value, "name": " 原始 业务名 ×（汇总） ",
                    "required_execution": True, "sql_template": "SELECT 1",
                }, allow_unicode=True), encoding="utf-8")
                self.assert_catalog(({"原始 业务名 ×（汇总）"}, []))
                self.assert_no_fail(self.check_metrics())

    def test_frontmatter_name_conflicts_with_body_metric_name(self):
        (self.skill_dir / "metrics" / "METRIC-001.yaml").write_text(
            "---\nname: 前段名\n---\nmetric_name: 后段名\n"
            "required_execution: true\nsql_template: SELECT 1\n", encoding="utf-8",
        )
        self.assert_fail(self.check_metrics(), "metric_name 与 name 不一致")
        self.assertGreater(self.linkage().failed, 0)

    def test_scans_all_yaml_yml_recursively_and_detects_duplicates(self):
        metrics = self.skill_dir / "metrics"
        (metrics / "nested").mkdir()
        for filename, name in (("custom.yaml", "A"), ("METRIC-002.yml", "B"), ("nested/custom.yml", "C")):
            (metrics / filename).write_text(yaml.safe_dump({
                "name": name, "required_execution": True, "sql_template": "SELECT 1",
            }), encoding="utf-8")
        (metrics / "ignored.txt").write_text("not yaml: [", encoding="utf-8")
        self.write_html('M["A"]; M["B"]; M["C"]')
        self.assert_catalog(({"A", "B", "C"}, []))
        self.assert_no_fail(self.check_metrics())
        self.assertEqual(self.linkage().failed, 0)
        self.metric("C")
        self.assert_fail(self.check_metrics(), "重名")
        self.assertGreater(self.linkage().failed, 0)

    def test_required_metric_needs_nonempty_sql_after_fence_removal(self):
        path = self.skill_dir / "metrics" / "METRIC-001.yaml"
        self.write_html('M["销量"]')
        for sql in (None, "", "  ", 1, [], "```sql\n```", "```"):
            with self.subTest(sql=sql):
                path.write_text(yaml.safe_dump({
                    "metric_name": "销量", "required_execution": True, "sql_template": sql,
                }, allow_unicode=True), encoding="utf-8")
                results = self.check_metrics()
                self.assert_fail(results, "sql_template")
                self.assertFalse(any("未匹配" in line for line in results), results)
                self.assertGreater(self.linkage().failed, 0)
        path.write_text(
            "metric_name: 销量\nrequired_execution: true\n", encoding="utf-8",
        )
        self.assert_fail(self.check_metrics(), "sql_template")
        path.write_text(
            "metric_name: 销量\nrequired_execution: false\n", encoding="utf-8",
        )
        self.assert_catalog((set(), []))
        path.write_text(
            "metric_name: 销量\nrequired_execution: true\nsql_template: |\n  ```sql\n  SELECT 1\n  ```\n",
            encoding="utf-8",
        )
        self.assert_no_fail(self.check_metrics())

    def test_dynamic_metric_indices_warn_instead_of_zero_match_pass(self):
        self.metric("销量")
        for js in ('var names = ["销量"]; names.forEach(name => M[name])',
                   'M[names[0]]', 'var values = D.__jarvis_metrics__ || {}; values[key]'):
            with self.subTest(js=js):
                self.write_html(js)
                self.assertEqual(template.collect_template_metric_names(self.theme), set())
                results = self.check_metrics()
                self.assert_no_fail(results)
                self.assertTrue(any("动态指标索引" in line and line.startswith("[warn]") for line in results), results)
                self.assertFalse(any(line.startswith("[pass]") for line in results), results)
                proc = self.run_cli("validate_skill.py", self.skill_dir)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertIn("静态校验无法确认", proc.stdout)
                self.assertIn("未被任何模板读取", proc.stdout)

    def test_missing_sql_does_not_hide_unrelated_name_mismatch(self):
        (self.skill_dir / "metrics" / "METRIC-001.yaml").write_text(
            "metric_name: 缺SQL\nrequired_execution: true\n", encoding="utf-8",
        )
        self.metric("正常指标", number=2)
        self.write_html('M["缺SQL"]; M["错名"]; M["正常指标"]')
        results = self.check_metrics()
        self.assertEqual(len(results), 2, results)
        self.assert_fail(results, "sql_template")
        mismatch = next(line for line in results if "未匹配" in line)
        self.assertIn("错名", mismatch)
        self.assertNotIn("缺SQL", mismatch)
        proc = self.run_cli("validate_skill.py", self.skill_dir)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertEqual(proc.stdout.count("必须有非空字符串 sql_template"), 1, proc.stdout)
        self.assertIn("错名", proc.stdout)
        self.assertNotIn("[WARN]", proc.stdout)

    def test_optional_chain_metric_indices_are_not_silent(self):
        for js in ("M?.[names[i]]", "D.__jarvis_metrics__?.[key]",
                   "var values = D.__jarvis_metrics__ || {}; values?.[key]"):
            with self.subTest(js=js):
                self.write_html(js)
                results = self.check_metrics()
                self.assert_no_fail(results)
                self.assertTrue(any("动态指标索引" in line for line in results), results)
                self.assertFalse(any(line.startswith("[pass]") for line in results), results)
                proc = self.run_cli("validate_skill.py", self.skill_dir)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertIn("动态指标索引", proc.stdout)
        self.metric("销量")
        self.write_html('M?.["销量"]')
        self.assertEqual(template.collect_template_metric_names(self.theme), {"销量"})
        self.assert_no_fail(self.check_metrics())
        self.assertFalse(template.has_dynamic_metric_access('M?.["名字含 ] 符号"]'))
        self.assertEqual(template.template_metric_names("M?.total"), {"total"})

    def test_partial_dynamic_reads_do_not_claim_all_names_verified(self):
        self.metric("销量")
        self.write_html('M["销量"]; M[other]')
        results = self.check_metrics()
        self.assert_no_fail(results)
        self.assertTrue(any("动态指标索引" in line for line in results), results)
        self.assertTrue(any("静态识别的 1 个" in line for line in results), results)
        self.assertFalse(template.has_dynamic_metric_access('M["名字含 ] 符号"]'))

    def test_file_only_template_without_metrics_has_no_metric_pass_or_failure(self):
        (self.theme / "fill_guide.md").write_text(
            "Source: objective_1/G1 (Direct read: detail.csv)\n", encoding="utf-8",
        )
        self.assertEqual(self.check_metrics(), [])
        objectives = {1: skill.ObjectiveData(gate_ids={"G1"}, deliverables={"detail.csv": True})}
        self.assertEqual(self.linkage(objectives).failed, 0)
        self.metric("未使用")
        results = self.check_metrics()
        self.assert_no_fail(results)
        self.assertTrue(any("未静态识别到" in line for line in results), results)
        self.assertFalse(any(line.startswith("[pass]") for line in results), results)

    def test_metric_parse_errors_are_single_line_and_reported_once_per_file(self):
        for filename in ("METRIC-001.yaml", "custom.yml"):
            (self.skill_dir / "metrics" / filename).write_text(
                "metric_name: 销量\nrequired_execution: true\nsql_template: SELECT 1\n---\nnotes: [",
                encoding="utf-8",
            )
        self.write_html('M["销量"]; M["另一个"]')
        other = self.theme.parent / "other"
        other.mkdir()
        for path in self.theme.iterdir():
            (other / path.name).write_text(path.read_text(encoding="utf-8"), encoding="utf-8")
        results = self.check_metrics()
        self.assertEqual(len(results), 2, results)
        self.assertTrue(all("\n" not in line and "YAML 解析失败" in line for line in results), results)
        proc = self.run_cli("validate_skill.py", self.skill_dir)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertEqual(proc.stdout.count("YAML 解析失败"), 2, proc.stdout)
        self.assertNotIn("未匹配", proc.stdout)
        self.assertNotIn("未被任何模板读取", proc.stdout)
        self.assertNotIn("联动引用全部闭合", proc.stdout)
        self.assertNotIn("全部通过 validate_template.py", proc.stdout)
        self.write_json("schema.json", {"type": "object", "properties": {"metrics": {"type": "object"}}})
        proc = self.run_cli("validate_skill.py", self.skill_dir)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertEqual(proc.stdout.count("YAML 解析失败"), 2, proc.stdout)
        self.assertIn("不得声明保留键", proc.stdout)
        self.assertIn("web_report 模板包机器校验", proc.stdout)

    def test_bilingual_metric_examples(self):
        examples = Path(__file__).resolve().parent.parent / "examples"
        for language, name, column in (
            ("zh", "当月销量", "当月销量"),
            ("en", "Monthly Sales Volume", "monthly_sales"),
        ):
            with self.subTest(language=language):
                package = examples / f"example-{language}"
                theme = package / "report" / "web_report" / "monthly-sales-metric"
                metric = yaml.safe_load((package / "metrics" / "METRIC-001.yaml").read_text(encoding="utf-8"))
                self.assertIs(metric["required_execution"], True)
                self.assertEqual(metric["metric_name"], name)
                self.assertEqual(template.collect_template_metric_names(theme), {name})
                schema = json.loads((theme / "schema.json").read_text(encoding="utf-8"))
                self.assertFalse(template.engineering_keys() & schema["properties"].keys())
                self.assertEqual(schema["properties"]["sales_rows"]["x-direct-read-allowed"]["column_map"], {column: "monthly_sales"})
                sample = json.loads((theme / "sample_data.json").read_text(encoding="utf-8"))
                self.assertNotIn("metrics", sample)
                self.assertEqual(sample["__jarvis_metrics__"][name]["columns"], [column])
                self.assertEqual(sample["sales_rows"][0]["monthly_sales"], sample["__jarvis_metrics__"][name]["data"][0][0])
                html = (theme / "template.html").read_text(encoding="utf-8")
                self.assertNotIn("D.metrics", html)
                self.assertTrue((package / "report" / "web_report" / "monthly-sales-overview" / "template.html").is_file())
                for filename, path in (("validate_template.py", theme), ("validate_skill.py", package)):
                    proc = self.run_cli(filename, path)
                    self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                    self.assertNotIn("[WARN]", proc.stdout)
                    self.assertNotIn("[warn]", proc.stdout)

    def test_cli_return_codes(self):
        self.metric("工位 × ECU（汇总）")
        self.write_html('M["工位 × ECU（汇总）"]')
        for filename, path in (("validate_template.py", self.theme), ("validate_skill.py", self.skill_dir)):
            with self.subTest(filename=filename):
                proc = self.run_cli(filename, path)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.write_html('M["英文旧键"]')
        for filename, path in (("validate_template.py", self.theme), ("validate_skill.py", self.skill_dir)):
            with self.subTest(filename=filename):
                proc = self.run_cli(filename, path)
                self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
                self.assertIn("英文旧键", proc.stdout)


if __name__ == "__main__":
    unittest.main()
