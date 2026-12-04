# Consistency Audit Checklist

After all files of a skill package are finished, a full consistency audit must be run before delivery. The audit is cross-validation — checking reference closure and format compliance file to file — not a rewrite of content.

The audit has two steps: run the validators first, then manually review semantics and any new-spec checks not yet implemented. Skill-linked template validation requires PyYAML for metric manuals; standalone validation/preview remain stdlib-only, jsonschema optional. New authoring checks are distinct from current platform load checks; new-spec FAIL is not equivalent to current platform rejection.

## Step 1: Run the Validators

```bash
python scripts/validate_skill.py <skill-package-directory>
```

The script covers the machine-decidable format items (frontmatter required keys and enums, the objective contract schema, file naming and order numbers, size budgets, metric reference cross-closure, report/ directory structure, report linkage contracts R1/R2/R3/R4, web_report template package machine validation). Any FAIL must be fixed before continuing.

When the skill package contains web report template packages, also run per theme under report/web_report/<theme>/:

```bash
# Item-by-item package validation (validate_skill.py invokes it automatically;
# running it standalone shows the full [pass]/[warn]/[fail] list)
python scripts/validate_template.py <template-package-directory>

# Generate preview.html and confirm in a browser that rendering matches the target
# finished page and charts draw
python scripts/preview_template.py <template-package-directory>
```

preview.html is a local preview artifact; delete it after confirmation — it is not delivered with the skill package.

## Step 2: Cross-Validation Checklist (must be walked item by item)

1. **Metric reference closure**:
   - every metric ID appearing in the objectives files (gates[].metrics and metrics_deps[].id in frontmatter, `[METRIC-NNN]` in the body) and in SKILL.md prerequisites has a same-named file under metrics/;
   - every metric in metrics/ is referenced at least once (in SKILL.md prerequisites or some objective);
   - the "metric calculation compendium" quick-reference table in approach.md has exactly as many rows as there are metric files — no omissions, no fabrications.
2. **Table name reference closure**:
   - every table name appearing in objectives' "Tables Used" and SKILL.md prerequisites has a corresponding manual under tables/;
   - every `{table, measure}` referenced by metric-manual numerators/denominators can be found as a same-named measure in the corresponding table manual's measures.
3. **SKILL.md frontmatter validity**: the frontmatter is valid YAML; name contains only letters, digits, hyphens, and underscores and matches the directory name; archetype/provenance/visibility values are legal; virtual table definitions (if any) have complete fields with exactly one of source_table / source_sql.
4. **Filename order contiguity**: files under objectives/ match `objective_{order}_{name}.md`, with order contiguous from 1, no duplicates, and consistent with the objective order of the analysis plan.
5. **Size compliance** (utf-8 bytes):
   - SKILL.md and approach.md combined under 32768;
   - each single objective file under 32768, all objectives/ files combined under 65536;
   - all metrics/ files combined under 49152.
6. **Objective contract and body, reviewed item by item**:
   - every objective file starts with a valid YAML frontmatter with contract_version/gates/metrics_deps present;
   - every gate has a unique id, a legal type value (no chart entries in hand-written files), a block-scalar check, and no vague wording like "output done / generated / reasonable / appropriate";
   - body sections complete and in fixed order (objective title, analysis approach, value list, tables used, deliverables, chart methodology), and containing **no** "## Gates" or "## Metrics" sections;
   - the value list has the three fixed header columns; deliverables state fixed filenames and column names, consistent with the frontmatter deliverables.
7. **Definition consistency spot check**: sample several core metrics and cross-check definition, sql_template, the approach compendium excerpt, and the objective value lists for consistency; for ratio metrics, the non-additivity note, the NULLIF division guard, and the LIKE parameter caveat are all in place.
8. **Report material coverage closure** (when report/ exists): re-verify R1/R2/R3/R4 — JS / jarvis-metric / cell retrieval names exactly match session-unique `metric_name` in skill manuals with `required_execution: true`; preserve Chinese, spaces, × and full-width parentheses, without new key fields or English renaming. Unconsumed required metrics are WARN, reviewed individually. Schema properties declares neither `metrics` nor `__jarvis_metrics__`; embedded templates contain no metrics.jsonl. Every schema field and text-report material has a valid objective/gate source whose check covers it. File direct-read marks close to deliverables with four locks; same-line `Direct read: cell:DATA-<metric_name>` (Chinese `直读：cell:DATA-<metric_name>`) closes to a required-execution metric, not a file, with schema marking and DATA shape/column checks. File-only objective examples need no required-execution migration.
9. **Web template semantic consistency review** (when web_report/ exists): check the eight items of section 9 of references/web-report-template.md one by one — SQL semantics unified, the same number physically same-source, granularity and copy consistent, schema orphan-field audit, sample_data reconciliation, render-function defensive consistency, file/cell direct-read contract comparison (file ↔ schema ↔ deliverables; cell ↔ schema ↔ required-execution DATA result), and template-specific assertions. Cell and JS consumption may share the same DATA result; independent SQL/LLM recounting may not. Check fillVars supports original non-ASCII names rather than `\w` only. Parameter review confirms LLM batch completion happens first; failed completion may retain literals, and nonstandard input does not guarantee zero rows.

## Audit Results on Disk

The audit process and conclusions must be written into `AUDIT.md`: item by item, the check points, the verification method, and the result (pass / problems found and how they were fixed), plus the validator run output. Problems must be fixed and re-verified before delivery — delivering with known defects is forbidden.

## Pre-Delivery Live Test

After the audit, load-test the skill package once in your runtime environment (e.g. drop it into the runtime skill directory and load it via /load-skill), confirming the skill loads and browses normally.
