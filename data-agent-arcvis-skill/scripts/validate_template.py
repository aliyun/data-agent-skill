#!/usr/bin/env python3
"""Standalone 模板包离线校验器（技能内置模板需 pyyaml，jsonschema 可选增强）。

用法：
    python scripts/validate_template.py <模板包目录>

输出 [pass]/[warn]/[fail] 清单；存在 [fail] 时退出码为 1。
校验逻辑对齐平台加载模板包时的硬约束，并补充平台不自动校验的一致性项。
"""

import ast
import json
import re
import sys
from dataclasses import dataclass, field
from pathlib import Path

try:
    import tomllib
except ImportError:  # Python < 3.11 兜底：降级为正则提取关键键
    tomllib = None

PLACEHOLDER = "__REPORT_DATA__"
RT_DATA = "__RT_DATA__"
ENGINE_METRICS_KEY = "__jarvis_metrics__"
LEGACY_METRICS_KEY = "metrics"

# <jarvis-metric name="..."> 引用（运行期由工程渲染，与平台模板实体解析器保持一致）
METRIC_REF_RE = re.compile(r"<jarvis-metric\b[^>]*\bname\s*=\s*([\"'])(.*?)\1", re.DOTALL)
JS_STRING = r'''"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*' '''.rstrip()
CELL_SOURCE_RE = re.compile(rf'''["']source["']\s*:\s*({JS_STRING})''')
DIRECT_READ_CELL_RE = re.compile(r"(?:直读|direct[ _-]read)[：:]\s*`?(cell:DATA-[^\r\n]+)", re.IGNORECASE)
# 桥接别名：var D = window.__RT_DATA__ ...
ALIAS_RE = re.compile(rf"(?:var|let|const)\s+(\w+)\s*=\s*\(?\s*(?:window|globalThis)\.{RT_DATA}")
# 直接访问：(window.__RT_DATA__ || {}).field / window.__RT_DATA__.field
DIRECT_ACCESS_RES = [
    re.compile(rf"(?:window|globalThis)\.{RT_DATA}\s*\|\|\s*\{{\}}\s*\)\s*\.(\w+)"),
    re.compile(rf"(?:window|globalThis)\.{RT_DATA}\.(\w+)"),
]

results: list[str] = []


def report(level: str, msg: str) -> None:
    results.append(f"[{level}] {msg}")


def engineering_keys() -> set[str]:
    return {ENGINE_METRICS_KEY, LEGACY_METRICS_KEY}


def find_skill_dir(tdir: Path) -> Path | None:
    tdir = tdir.resolve()
    if tdir.parent.name == "web_report" and tdir.parent.parent.name == "report":
        return tdir.parent.parent.parent
    return None


def strip_code_fence(text: str) -> str:
    stripped = text.strip()
    if not stripped.startswith("```"):
        return stripped
    body = stripped.split("\n", 1)[1] if "\n" in stripped else ""
    return body.removesuffix("```").strip()


@dataclass
class MetricCatalog:
    required: set[str] = field(default_factory=set)
    invalid_names: set[str] = field(default_factory=set)
    problems: list[str] = field(default_factory=list)
    names_complete: bool = True


def load_required_metrics(skill_dir: Path) -> MetricCatalog:
    try:
        import yaml
    except ImportError:
        return MetricCatalog(problems=["技能内置模板校验需要 pyyaml：pip install pyyaml"], names_complete=False)
    catalog = MetricCatalog()
    defined: set[str] = set()
    problems = catalog.problems
    metrics_dir = skill_dir / "metrics"
    for path in sorted(p for p in metrics_dir.rglob("*") if p.is_file() and p.suffix in (".yaml", ".yml")):
        label = path.relative_to(metrics_dir).as_posix()
        try:
            docs = list(yaml.safe_load_all(strip_code_fence(path.read_text(encoding="utf-8"))))
        except yaml.YAMLError as exc:
            reason = " ".join((getattr(exc, "problem", None) or str(exc)).split())
            mark = getattr(exc, "problem_mark", None)
            location = f"（第 {mark.line + 1} 行，第 {mark.column + 1} 列）" if mark is not None else ""
            problems.append(f"{label} YAML 解析失败{location}: {reason}")
            catalog.names_complete = False
            continue
        metric: dict = {}
        for doc in docs:
            if isinstance(doc, dict):
                metric.update(doc)
        names = [
            metric[key].strip() for key in ("metric_name", "name")
            if isinstance(metric.get(key), str) and metric[key].strip()
        ]
        if not names:
            problems.append(f"{label} 缺少非空字符串 metric_name / name")
            catalog.names_complete = False
            continue
        problem_count = len(problems)
        name = names[0]
        if len(names) == 2 and names[0] != names[1]:
            problems.append(f"{label} metric_name 与 name 不一致: {names[0]!r} != {names[1]!r}")
        if name in defined:
            problems.append(f"{label} 技能指标取数名重名（metric_name / name 须唯一）: {name}")
        defined.add(name)
        if "required_execution" in metric and not isinstance(metric["required_execution"], bool):
            problems.append(f"{label} required_execution 必须为 YAML 布尔值")
        if metric.get("required_execution") is True:
            sql = metric.get("sql_template")
            if not isinstance(sql, str) or not strip_code_fence(sql):
                problems.append(f"{label} required_execution: true 必须有非空字符串 sql_template（否则平台不注册）")
            else:
                catalog.required.add(name)
        if len(problems) > problem_count:
            catalog.invalid_names.update(names)
    return catalog


def string_value(literal: str) -> str:
    return ast.literal_eval(literal)


def direct_read_cell_names(text: str) -> set[str]:
    names: set[str] = set()
    for literal in CELL_SOURCE_RE.findall(text):
        source = string_value(literal)
        if source.startswith("cell:DATA-"):
            names.add(source.removeprefix("cell:DATA-"))
    for match in DIRECT_READ_CELL_RE.finditer(text):
        source = match.group(1).strip().rstrip("`")
        prefix = text[:match.start()].rstrip()
        for opening, closing in (("（", "）"), ("(", ")")):
            if prefix.endswith(opening) and source.endswith(closing):
                source = source[:-1].rstrip().rstrip("`")
                break
        names.add(source.removeprefix("cell:DATA-"))
    return names


def metric_access_bases(html: str) -> set[str]:
    data_aliases = set(ALIAS_RE.findall(html)) | {f"window.{RT_DATA}", f"globalThis.{RT_DATA}"}
    bases = {"M", "metrics"}
    for alias in data_aliases:
        for key in engineering_keys():
            base = rf"{re.escape(alias)}\.{key}"
            bases.add(f"{alias}.{key}")
            bases.update(re.findall(rf"(?:var|let|const)\s+(\w+)\s*=\s*\(?\s*{base}\b", html))
    return bases


def has_dynamic_metric_access(html: str) -> bool:
    for base in metric_access_bases(html):
        for index in re.findall(rf"(?<![\w.]){re.escape(base)}\s*(?:\?\.)?\s*\[\s*({JS_STRING}|[^\]]*)\s*\]", html):
            if not re.fullmatch(JS_STRING, index.strip()):
                return True
    return False


def template_metric_names(html: str) -> set[str]:
    names = {name for _, name in METRIC_REF_RE.findall(html)}
    for base in metric_access_bases(html):
        for literal in re.findall(rf"(?<![\w.]){re.escape(base)}\s*(?:\?\.)?\s*\[\s*({JS_STRING})\s*\]", html):
            names.add(string_value(literal))
        names.update(re.findall(rf"(?<![\w.]){re.escape(base)}(?:\.|\?\.)(\w+)", html))
    names.update(direct_read_cell_names(html))
    return names


def collect_template_metric_names(tdir: Path, html: str | None = None) -> set[str]:
    if html is None:
        path = tdir / "template.html"
        html = path.read_text(encoding="utf-8") if path.is_file() else ""
    names = template_metric_names(html)

    def walk(node: object) -> None:
        if isinstance(node, dict):
            source = node.get("source")
            if isinstance(source, str) and source.startswith("cell:DATA-"):
                names.add(source.removeprefix("cell:DATA-"))
            for value in node.values():
                walk(value)
        elif isinstance(node, list):
            for value in node:
                walk(value)
        elif isinstance(node, str):
            names.update(direct_read_cell_names(node))

    for filename in ("schema.json", "fill_guide.md", "sample_data.json"):
        path = tdir / filename
        if not path.is_file():
            continue
        text = path.read_text(encoding="utf-8")
        if path.suffix == ".json":
            try:
                walk(json.loads(text))
            except json.JSONDecodeError:
                continue
        else:
            names.update(direct_read_cell_names(text))
    return names


def parse_manifest(text: str) -> dict:
    if tomllib is not None:
        return tomllib.loads(text)
    # 正则兜底只提取顶层 `key = "value"` 形式的字符串键
    report("warn", "Python < 3.11 无 tomllib，manifest 校验降级为正则解析（建议升级 Python）")
    manifest: dict = {}
    for m in re.finditer(r'^\s*(\w+)\s*=\s*"([^"]*)"', text, re.MULTILINE):
        manifest[m.group(1)] = m.group(2)
    return manifest


def check_manifest(tdir: Path) -> dict:
    path = tdir / "manifest.toml"
    if not path.is_file():
        report("fail", "manifest.toml 缺失")
        return {}
    try:
        manifest = parse_manifest(path.read_text(encoding="utf-8"))
    except Exception as e:  # noqa: BLE001
        report("fail", f"manifest.toml 解析失败: {e}")
        return {}
    if str(manifest.get("report_schema", "")).lower() != "standalone":
        report("fail", "manifest.toml: report_schema 必须为 standalone")
    else:
        report("pass", "manifest.toml: report_schema = standalone")
    if not manifest.get("schema_version"):
        report("fail", "manifest.toml: 缺 schema_version")
    else:
        report("pass", f"manifest.toml: schema_version = {manifest['schema_version']}")
    if not manifest.get("description"):
        report("warn", "manifest.toml: 建议补充 description")
    return manifest


def load_schema(tdir: Path) -> dict | None:
    path = tdir / "schema.json"
    if not path.is_file():
        report("fail", "schema.json 缺失")
        return None
    try:
        schema = json.loads(path.read_text(encoding="utf-8"))
    except json.JSONDecodeError as e:
        report("fail", f"schema.json 非法 JSON: {e}")
        return None
    report("pass", "schema.json 是合法 JSON")
    try:
        import jsonschema

        jsonschema.validators.validator_for(schema).check_schema(schema)
        report("pass", "schema.json 通过 JSON Schema meta 校验")
    except ImportError:
        report("warn", "本机未装 jsonschema，跳过 meta-schema 校验")
    except Exception as e:  # noqa: BLE001
        report("fail", f"schema.json 不是合法 JSON Schema: {e}")
    props = schema.get("properties") or {}
    reserved = sorted(engineering_keys() & props.keys())
    if reserved:
        report("fail", f"schema.json properties 不得声明保留键: {', '.join(reserved)}")
    else:
        report("pass", "schema.json properties 未声明 metrics / __jarvis_metrics__")
    return schema


def check_template(tdir: Path, schema: dict | None) -> str | None:
    path = tdir / "template.html"
    if not path.is_file():
        report("fail", "template.html 缺失")
        return None
    html = path.read_text(encoding="utf-8")

    count = html.count(PLACEHOLDER)
    if count == 1:
        report("pass", f"template.html 含唯一 {PLACEHOLDER} 注入点")
    else:
        report("fail", f"template.html 注入点数量为 {count}，要求恰好 1 个（注释中出现也计数）")

    if re.search(rf"(?:window|globalThis)\.{RT_DATA}\s*=\s*{PLACEHOLDER}", html):
        report("pass", f"存在 {RT_DATA} 桥接赋值（注入点处于 JS 表达式位置）")
    else:
        report("fail", f"未找到 `window.{RT_DATA} = {PLACEHOLDER}` 桥接，注入点可能不在 JS 表达式位置")

    # JS 顶层字段读取 与 schema properties 一致性静态检查
    if schema is not None:
        engine_keys = engineering_keys()
        declared = set((schema.get("properties") or {}).keys()) | engine_keys
        accessed: set[str] = set()
        for alias in ALIAS_RE.findall(html):
            accessed.update(re.findall(rf"\b{re.escape(alias)}\.(\w+)", html))
        for pattern in DIRECT_ACCESS_RES:
            accessed.update(pattern.findall(html))
        accessed.discard(RT_DATA)
        unknown = sorted(accessed - declared)
        if unknown:
            report("fail", f"template.html 读取了 schema 未声明的顶层字段: {', '.join(unknown)}")
        else:
            report("pass", f"template.html 读取的顶层字段（{len(accessed)} 个）均在 schema 中声明或为工程注入键")
        unused = sorted(declared - accessed - engine_keys)
        if unused:
            report("warn", f"schema 声明但 template.html 未读取的字段: {', '.join(unused)}")
    return html


def check_metrics(tdir: Path, html: str | None) -> None:
    path = tdir / "metrics.jsonl"
    skill_dir = find_skill_dir(tdir)
    referenced = collect_template_metric_names(tdir, html)
    if skill_dir is not None:
        if path.exists():
            report("fail", "技能内置模板禁止携带 metrics.jsonl；请迁移到 metrics/METRIC-NNN.yaml 并设 required_execution: true")
        catalog = load_required_metrics(skill_dir)
        for problem in catalog.problems:
            report("fail", problem)
        if has_dynamic_metric_access(html or ""):
            report("warn", "模板存在动态指标索引，静态校验无法确认其取数名；请显式声明 cell:DATA 来源或使用字符串字面量索引")
        if not catalog.names_complete:
            return
        missing = sorted(referenced - catalog.required - catalog.invalid_names)
        if missing:
            report("fail", f"模板取数名未匹配 required_execution: true 指标的 metric_name / name: {', '.join(missing)}")
        elif not catalog.problems and referenced:
            report("pass", f"静态识别的 {len(referenced)} 个取数名均匹配必执行 metric_name / name")
        elif not catalog.problems and catalog.required:
            report("warn", "未静态识别到指标取数名，无法确认必执行指标的模板消费；文件直读不要求改用指标")
        return

    defined: set[str] = set()
    if path.is_file():
        report("warn", "独立模板包 metrics.jsonl 仅作兼容兜底，不推荐；建议与技能合并产出")
        bad_lines, dup = [], []
        for line_no, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
            line = line.strip()
            if not line:
                continue
            try:
                obj = json.loads(line)
            except json.JSONDecodeError:
                bad_lines.append(line_no)
                continue
            if not isinstance(obj, dict) or any(not isinstance(obj.get(key), str) or not obj[key].strip() for key in ("name", "sql")):
                bad_lines.append(line_no)
                continue
            if obj["name"] in defined:
                dup.append(obj["name"])
            defined.add(obj["name"])
        if bad_lines:
            report("fail", f"metrics.jsonl 第 {bad_lines} 行非法（非 JSON 或缺 name/sql）")
        else:
            report("pass", f"metrics.jsonl {len(defined)} 个 metric 定义均合法")
        if dup:
            report("warn", f"metrics.jsonl 重名 metric（运行期保留首个）: {', '.join(dup)}")
    missing = sorted(referenced - defined)
    if missing:
        report("warn", f"独立模板取数名未在 metrics.jsonl 定义，依赖会话 DATA cell: {', '.join(missing)}")
    elif referenced:
        report("pass", f"模板引用的 {len(referenced)} 个 metric 均有定义")


def check_fill_guide(tdir: Path, schema: dict | None, manifest_version: str | None = None) -> None:
    path = tdir / "fill_guide.md"
    props = list((schema or {}).get("properties") or {})
    if not path.is_file():
        if props:
            report("warn", "混合模板缺 fill_guide.md，填充质量不可控")
        return
    guide = path.read_text(encoding="utf-8")
    uncovered = [p for p in props if p not in guide]
    if uncovered:
        report("warn", f"fill_guide.md 未覆盖字段: {', '.join(uncovered)}")
    else:
        report("pass", f"fill_guide.md 覆盖全部 {len(props)} 个 schema 字段")
    # 版本号同步：fill_guide 若提及 schema_version，须与 manifest 一致（迭代改版易落下）
    if manifest_version:
        m = re.search(r"schema_version\s*[:=：]?\s*\"?(\d+)", guide)
        if m and m.group(1) != str(manifest_version):
            report("warn", f"fill_guide.md 版本号（{m.group(1)}）与 manifest schema_version（{manifest_version}）不一致")
        elif m:
            report("pass", f"fill_guide.md 版本号与 manifest schema_version（{manifest_version}）一致")


def check_sample(tdir: Path, schema: dict | None) -> None:
    path = tdir / "sample_data.json"
    if not path.is_file():
        report("warn", "无 sample_data.json，无法离线预览回归")
        return
    try:
        sample = json.loads(path.read_text(encoding="utf-8"))
    except json.JSONDecodeError as e:
        report("fail", f"sample_data.json 非法 JSON: {e}")
        return
    if schema is None:
        return
    try:
        import jsonschema

        # 保留键由工程注入，不属于 schema 的填充契约。
        llm_part = {k: v for k, v in sample.items() if k not in engineering_keys()}
        jsonschema.validate(instance=llm_part, schema=schema)
        report("pass", "sample_data.json（剔除工程注入键后）通过 schema 校验")
    except ImportError:
        report("warn", "本机未装 jsonschema，跳过 sample_data 校验")
    except Exception as e:  # noqa: BLE001
        report("fail", f"sample_data.json 未过 schema: {e}")


def check_direct_read_markers(schema: dict | None) -> None:
    """x-direct-read-allowed 标记合法性：标记须为对象，orient 取枚举、column_map 为字符串映射。"""
    if schema is None:
        return
    problems: list[str] = []
    count = 0

    def walk(node: object) -> None:
        nonlocal count
        if not isinstance(node, dict):
            return
        marker = node.get("x-direct-read-allowed")
        if marker is not None:
            count += 1
            if not isinstance(marker, dict):
                problems.append(f"第 {count} 个标记不是对象（可写空对象 {{}} 或 {{orient, column_map}}）")
            else:
                orient = marker.get("orient")
                if orient is not None and orient not in ("records", "columns", "matrix"):
                    problems.append(f"orient 取值非法：{orient!r}（合法：records/columns/matrix）")
                column_map = marker.get("column_map")
                if column_map is not None and (
                    not isinstance(column_map, dict)
                    or not all(isinstance(k, str) and isinstance(v, str) for k, v in column_map.items())
                ):
                    problems.append("column_map 必须是 源列名→字段名 的字符串映射")
        for child in (node.get("properties") or {}).values():
            walk(child)
        items = node.get("items")
        if isinstance(items, dict):
            walk(items)

    walk(schema)
    if problems:
        for p in problems:
            report("fail", f"x-direct-read-allowed 标记非法：{p}")
    elif count:
        report("pass", f"x-direct-read-allowed 标记 {count} 个均合法")


def main() -> int:
    if len(sys.argv) != 2:
        print(__doc__)
        return 2
    tdir = Path(sys.argv[1])
    if not tdir.is_dir():
        print(f"模板目录不存在: {tdir}")
        return 2

    manifest = check_manifest(tdir)
    schema = load_schema(tdir)
    check_direct_read_markers(schema)
    html = check_template(tdir, schema)
    check_metrics(tdir, html)
    check_fill_guide(tdir, schema, manifest.get("schema_version"))
    check_sample(tdir, schema)

    fails = sum(1 for r in results if r.startswith("[fail]"))
    warns = sum(1 for r in results if r.startswith("[warn]"))
    passes = sum(1 for r in results if r.startswith("[pass]"))
    print("\n".join(results))
    print(f"\n校验完成: {passes} pass / {warns} warn / {fails} fail")
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main())
