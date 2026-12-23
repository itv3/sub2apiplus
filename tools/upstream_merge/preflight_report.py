"""预检报告的前五项独立计算（第六项 CI 作业覆盖见 ``ci_jobs.py``，第七项主干密钥扫描见 ``workflow.py``）。

预检在试合并之外还必须回答四个问题：request 模板是否过期、上游是否改动了工具闭集、
上游改动命中了多少冻结台账路径、上游是否新增了扫描器要分类的发送点。v0.2.3 合并
时这四个问题都是到 U-1／U-4 才暴露的，每次都作废一个 Plan。这里把它们做成纯函数，
由 ``run_preflight`` 组装进报告；因冲突而 blocked 时五项都照常输出。

第五项（扫描器覆盖）不依赖试合并结果（UM-13）：v0.2.10 试合并有 77 个冲突，旧实现只标
deferred，上游新增的 4 个发送点直到 Plan 003 门禁才暴露。现在预检另建一棵 ``-X ours``
试扫描树（冲突块取 fork 侧，仅供扫描），在其上运行 ``make egress-scanner-check``，把
"未匹配任何分类规则"与"[新增]"两类列为尚未在主干预先登记的上游新增发送点。

``-X ours`` 对 ``backend/go.mod`` 的冲突块取 fork 侧、非冲突区带入上游改动，拼出的 go.mod 常与 go.sum、
源码不一致，扫描器报 "go: updates to go.mod needed" 而得不出结论（v0.2.17 合并预检即如此）。现在扫描前先
在试扫描树离线 ``go mod tidy``，结果记入 ``go_mod_tidy``；整理失败且扫描因此没有结论时，报告的 ``error``
前面会加上整理失败的说明。
"""

from __future__ import annotations

import re
from pathlib import Path, PurePosixPath
from typing import Any

from .canonical import expect_object, load_json, sha256_file
from .errors import UpstreamMergeError
from .freeze import _receipt_path_index, _rule_matches, load_freeze_registry, load_frozen_edges
from .gitops import _tool_source_paths, changed_paths

REQUEST_TEMPLATE_RELATIVE = "tools/upstream_merge/request_template_v2.json"
REQUEST_TEMPLATE_SCHEMA = "official-egress-upstream-merge-request-template/v1"
EXPECTED_EXECUTION_GROUP_COUNT = 3
GATE_COMPARE_FIELDS = ("id", "category", "mode", "cwd", "execution_group", "argv")
OFFICIAL_EGRESS_ROOT = "backend/internal/officialegress"
CLAUDE_RELEASE_CATALOG = f"{OFFICIAL_EGRESS_ROOT}/catalogdata/claude/release-catalog.json"
RUNTIME_RELEASE_CATALOG = f"{OFFICIAL_EGRESS_ROOT}/catalogdata/runtime/release-catalog.json"
SINK_DETAIL_FIELDS = ("scan_candidate_id", "file", "func", "package", "sink_kind", "protocol", "sink_type")
# 门禁 argv 里的只读源码根（如 CODEX_SPEC_SOURCE_ROOT=...）。它指向被 git 忽略、只在主仓库存在的
# 本地资源，必须由 request-render 用 {source_repository} 渲染成主仓库路径（UM-18）。
SOURCE_ROOT_ARGUMENT = re.compile(r"([A-Z][A-Z0-9_]*_SOURCE_ROOT)=(.+)")
SOURCE_REPOSITORY_PLACEHOLDER = "{source_repository}"


def load_request_template(repository_root: Path) -> dict[str, Any]:
    """读取标准 request 模板；模板属于工具闭集，结构漂移即 fail-close。"""

    path = repository_root / PurePosixPath(REQUEST_TEMPLATE_RELATIVE)
    if path.is_symlink() or not path.is_file():
        raise UpstreamMergeError(f"标准 request 模板不存在：{REQUEST_TEMPLATE_RELATIVE}")
    template = expect_object(load_json(path, "RequestTemplate"), "RequestTemplate")
    if template.get("schema_version") != REQUEST_TEMPLATE_SCHEMA:
        raise UpstreamMergeError("RequestTemplate schema_version 非法")
    request = expect_object(template.get("request"), "RequestTemplate.request")
    gates = request.get("gates")
    if not isinstance(gates, list) or not gates:
        raise UpstreamMergeError("RequestTemplate.request.gates 必须是非空数组")
    return template


def _render_repository(value: Any, repository_root: Path) -> Any:
    """模板比对时把 {repository} 与 {source_repository} 都渲染成主仓库路径，两种写法都能逐字比对。"""

    if isinstance(value, str):
        return value.replace("{repository}", str(repository_root)).replace(
            SOURCE_REPOSITORY_PLACEHOLDER, str(repository_root)
        )
    if isinstance(value, list):
        return [_render_repository(item, repository_root) for item in value]
    return value


def _source_root_findings(request_gates: dict[Any, dict[str, Any]]) -> list[str]:
    """核对门禁里的只读源码根：必须已渲染、不得用执行时的 {repository}、目录必须存在。

    {repository} 在 gates-run 时渲染成候选工作树，被 git 忽略的源码树不在那里；v0.2.13 合并因此让
    check-egress-spec-local-source 连红两轮。同一问题在多个门禁重复出现时只报一次。
    """

    findings: list[str] = []
    for gate_id in sorted(request_gates, key=str):
        for item in request_gates[gate_id].get("argv") or []:
            if not isinstance(item, str):
                continue
            if SOURCE_REPOSITORY_PLACEHOLDER in item:
                message = f"门禁 argv 里的 {SOURCE_REPOSITORY_PLACEHOLDER} 未渲染：request 须由 request-render 生成"
            else:
                match = SOURCE_ROOT_ARGUMENT.fullmatch(item)
                if match is None:
                    continue
                variable, value = match.groups()
                if "{repository}" in value:
                    message = f"{variable} 用了执行时的 {{repository}}，会被渲染成候选工作树（那里没有被忽略的源码树）"
                elif not Path(value).is_dir():
                    message = f"{variable} 指向的源码根不存在：{value}"
                else:
                    continue
            if message not in findings:
                findings.append(message)
    return findings


def _relative_to_root(repository_root: Path, absolute: Any) -> str | None:
    if not isinstance(absolute, str) or not absolute:
        return None
    try:
        return Path(absolute).resolve(strict=False).relative_to(repository_root.resolve()).as_posix()
    except ValueError:
        return None


def _claude_release_findings(repository_root: Path, client: dict[str, Any]) -> list[str]:
    findings: list[str] = []
    try:
        catalog = expect_object(
            load_json(repository_root / PurePosixPath(CLAUDE_RELEASE_CATALOG), "ClaudeReleaseCatalog"),
            "ClaudeReleaseCatalog",
        )
        selectors = expect_object(catalog.get("selectors"), "ClaudeReleaseCatalog.selectors")
        active = expect_object(selectors.get("production_active"), "selectors.production_active")
        release_sha = active.get("release_sha256")
        release = next(
            (item for item in catalog.get("releases", []) if isinstance(item, dict) and item.get("release_sha256") == release_sha),
            None,
        )
        if release is None:
            return ["Claude production_active 指向的 release 不在 releases 中"]
        profile = expect_object(release.get("profile"), "release.profile")
        expected_profile = f"{OFFICIAL_EGRESS_ROOT}/{profile['path']}"
        actual_profile = _relative_to_root(repository_root, client.get("active_path"))
        if actual_profile != expected_profile:
            findings.append(f"Claude active_path 不是当前 production_active 的 profile，期望 {expected_profile}")
        elif sha256_file(repository_root / PurePosixPath(actual_profile)) != profile.get("sha256"):
            findings.append("Claude active profile 内容摘要与 release catalog 不一致")
        if client.get("target_version") != release.get("version"):
            findings.append(f"Claude target_version 与 production_active release 不一致，期望 {release.get('version')}")
        rollback = selectors.get("production_rollback")
        receipt = None
        if isinstance(rollback, dict) and isinstance(rollback.get("deployment"), dict):
            receipt = rollback["deployment"].get("receipt")
        if isinstance(receipt, dict) and isinstance(receipt.get("path"), str):
            actual_rollback = _relative_to_root(repository_root, client.get("rollback_path"))
            if actual_rollback != receipt["path"]:
                findings.append(f"Claude rollback_path 不是当前 production_rollback 收据，期望 {receipt['path']}")
            elif sha256_file(repository_root / PurePosixPath(actual_rollback)) != receipt.get("sha256"):
                findings.append("Claude rollback 收据内容摘要与 release catalog 不一致")
    except (UpstreamMergeError, OSError, KeyError, TypeError, AttributeError) as error:
        findings.append(f"无法解析 Claude release catalog：{error}")
    return findings


def _codex_release_findings(repository_root: Path, client: dict[str, Any]) -> list[str]:
    findings: list[str] = []
    try:
        runtime = expect_object(
            load_json(repository_root / PurePosixPath(RUNTIME_RELEASE_CATALOG), "RuntimeReleaseCatalog"),
            "RuntimeReleaseCatalog",
        )
        binding = expect_object(runtime.get("snapshot_catalog"), "RuntimeReleaseCatalog.snapshot_catalog")
        catalog_path = repository_root / PurePosixPath(OFFICIAL_EGRESS_ROOT) / PurePosixPath(binding["path"])
        if sha256_file(catalog_path) != binding.get("sha256"):
            findings.append("Codex snapshot catalog 内容摘要与 runtime release catalog 绑定不一致")
        snapshots = expect_object(load_json(catalog_path, "SnapshotCatalog"), "SnapshotCatalog").get("snapshots")
        if not isinstance(snapshots, list):
            return findings + ["Codex snapshot catalog 缺少 snapshots"]
        by_file = {
            f"{OFFICIAL_EGRESS_ROOT}/catalogdata/runtime/{item['file']}": item
            for item in snapshots
            if isinstance(item, dict) and isinstance(item.get("file"), str)
        }
        for field, label in (("active_path", "active"), ("rollback_path", "rollback")):
            relative = _relative_to_root(repository_root, client.get(field))
            snapshot = by_file.get(relative or "")
            if snapshot is None:
                findings.append(f"Codex {label} profile 不在当前 snapshot catalog 中：{relative}")
                continue
            digest = sha256_file(repository_root / PurePosixPath(relative))
            if digest not in {snapshot.get("digest"), snapshot.get("blob_sha256")}:
                findings.append(f"Codex {label} profile 内容摘要与 snapshot catalog 不一致：{relative}")
            if field == "active_path" and client.get("target_version") != snapshot.get("version"):
                findings.append(f"Codex target_version 与 active profile 版本不一致，期望 {snapshot.get('version')}")
    except (UpstreamMergeError, OSError, KeyError, TypeError, AttributeError) as error:
        findings.append(f"无法解析 Codex release catalog：{error}")
    return findings


def template_validity(repository_root: Path, request: dict[str, Any], template: dict[str, Any]) -> dict[str, Any]:
    """比对 request 与标准模板：schema、门禁定义、执行组模式、Persona 与 release catalog 绑定。"""

    findings: list[str] = []
    expected_request = template["request"]
    if request.get("schema_version") != expected_request.get("schema_version"):
        findings.append(f"request schema_version 不是 {expected_request.get('schema_version')}")
    request_gates = {gate.get("id"): gate for gate in request.get("gates", []) if isinstance(gate, dict)}
    template_gates = {gate.get("id"): gate for gate in expected_request.get("gates", []) if isinstance(gate, dict)}
    missing = sorted(set(template_gates) - set(request_gates))
    extra = sorted(set(request_gates) - set(template_gates))
    if missing or extra:
        findings.append(f"门禁 id 集合与模板不一致：缺失={missing}，多余={extra}")
    for gate_id in sorted(set(request_gates) & set(template_gates)):
        for field in GATE_COMPARE_FIELDS:
            actual = _render_repository(request_gates[gate_id].get(field), repository_root)
            expected = _render_repository(template_gates[gate_id].get(field), repository_root)
            if actual != expected:
                findings.append(f"门禁 {gate_id} 的 {field} 与模板不一致")
    findings.extend(_source_root_findings(request_gates))
    groups = {gate.get("execution_group") for gate in request_gates.values()}
    if any(gate.get("mode") != "command" for gate in request_gates.values()):
        findings.append("存在非 command 模式的门禁，receipt_replay 类型已退休")
    effective_groups = {group for group in groups if isinstance(group, str) and group}
    if None in groups or len(effective_groups) != len(groups) or len(effective_groups) != EXPECTED_EXECUTION_GROUP_COUNT:
        findings.append(
            f"执行组数量为 {len(effective_groups)}，要求 {EXPECTED_EXECUTION_GROUP_COUNT} 且每个门禁都有 execution_group"
        )
    clients = request.get("official_clients", {})
    template_clients = expected_request.get("official_clients", {})
    for client_key in ("claude", "codex"):
        actual_persona = (clients.get(client_key) or {}).get("persona")
        expected_persona = (template_clients.get(client_key) or {}).get("persona")
        if actual_persona != expected_persona:
            findings.append(f"{client_key} persona 与模板不一致")
    if isinstance(clients.get("claude"), dict):
        findings.extend(_claude_release_findings(repository_root, clients["claude"]))
    if isinstance(clients.get("codex"), dict):
        findings.extend(_codex_release_findings(repository_root, clients["codex"]))
    template_path = repository_root / PurePosixPath(REQUEST_TEMPLATE_RELATIVE)
    return {
        "status": "passed" if not findings else "failed",
        "template_path": REQUEST_TEMPLATE_RELATIVE,
        "template_sha256": sha256_file(template_path) if template_path.is_file() else "",
        "gate_count": len(request_gates),
        "execution_group_count": len(effective_groups),
        "findings": findings,
    }


def _upstream_changed_paths(repository_root: Path, merge_base: str, upstream_commit: str) -> tuple[list[dict[str, str]], set[str]]:
    changes = changed_paths(repository_root, merge_base, upstream_commit)
    touched: set[str] = set()
    for change in changes:
        touched.add(change["path"])
        if change.get("old_path"):
            touched.add(change["old_path"])
    return changes, touched


def tool_bundle_disturbance(repository_root: Path, merge_base: str, upstream_commit: str) -> dict[str, Any]:
    """上游相对 merge-base 改动了哪些工具闭集文件；有改动不阻断，但必须在 U-1 前决定处置。"""

    bundle = set(_tool_source_paths(repository_root))
    _changes, touched = _upstream_changed_paths(repository_root, merge_base, upstream_commit)
    hit = sorted(bundle & touched)
    return {
        "status": "clean" if not hit else "disturbed",
        "bundle_path_count": len(bundle),
        "changed_bundle_paths": hit,
    }


def freeze_coverage(
    repository_root: Path,
    merge_base: str,
    upstream_commit: str,
    conflict_paths: list[str],
) -> dict[str, Any]:
    """上游改动命中了多少冻结台账路径，以及哪些命中还需要注册表登记的额外动作。"""

    edges, registered, receipts = load_frozen_edges(repository_root)
    registry = load_freeze_registry(repository_root)
    receipt_index = _receipt_path_index(repository_root, receipts)
    changes, touched = _upstream_changed_paths(repository_root, merge_base, upstream_commit)
    hit = sorted(path for path in touched if path in registered)
    rule_hits: dict[str, list[str]] = {}
    for rule in registry["rules"]:
        matched = sorted(path for path in hit if _rule_matches(rule, path, receipt_index))
        if matched:
            rule_hits[rule["id"]] = matched
    return {
        "status": "computed",
        "frozen_path_count": len(registered),
        "frozen_edge_count": len(edges),
        "upstream_changed_path_count": len(changes),
        "frozen_hit_count": len(hit),
        "frozen_hit_paths": hit,
        "conflicting_frozen_paths": sorted(set(hit) & set(conflict_paths)),
        "registry_rule_hits": rule_hits,
    }


def _sink_detail(sink: dict[str, Any]) -> dict[str, Any]:
    return {field: sink.get(field) for field in SINK_DETAIL_FIELDS}


def candidate_sink_diff(
    fork_snapshot: dict[str, Any] | None,
    candidate_snapshot: dict[str, Any] | None,
    *,
    deferred_reason: str | None = None,
) -> dict[str, Any]:
    """试合并无冲突时，候选树相对 fork 新增／移除的发送点（有冲突时标 deferred）。"""

    if deferred_reason is not None:
        return {"status": "deferred", "reason": deferred_reason}
    if not isinstance(fork_snapshot, dict) or not isinstance(candidate_snapshot, dict):
        return {"status": "failed", "reason": "fork 或候选发送面快照缺失"}
    fork_sinks = {
        sink.get("scan_candidate_id"): sink
        for sink in fork_snapshot.get("sinks", [])
        if isinstance(sink, dict) and isinstance(sink.get("scan_candidate_id"), str)
    }
    candidate_sinks = {
        sink.get("scan_candidate_id"): sink
        for sink in candidate_snapshot.get("sinks", [])
        if isinstance(sink, dict) and isinstance(sink.get("scan_candidate_id"), str)
    }
    added = sorted(set(candidate_sinks) - set(fork_sinks))
    removed = sorted(set(fork_sinks) - set(candidate_sinks))
    return {
        "status": "computed",
        "fork_sink_count": len(fork_sinks),
        "candidate_sink_count": len(candidate_sinks),
        "added_sink_count": len(added),
        "removed_sink_count": len(removed),
        "added_sinks": [_sink_detail(candidate_sinks[item]) for item in added],
        "removed_sinks": [_sink_detail(fork_sinks[item]) for item in removed],
    }


# egressscan -mode check 的输出格式（backend/cmd/egressscan/main.go 与 classify.go 的 unclassifiedError）：
#   漂移："  [新增] <ID>  (<callee> @ <file>:<line>)"、"  [变更] <ID>  <说明>"、"  [消失] <ID>  (<callee>)"
#   扫描失败："N 条 sink 未匹配任何分类规则：" 下的 "  - <ID>  (...)"；"N 条分类结果不完整：" 下的 "  - <ID>：<问题>"
DRIFT_LINE_RE = re.compile(r"^\s+\[(新增|变更|消失)\]\s+(\S+)")
LIST_LINE_RE = re.compile(r"^\s+-\s+([^\s：]+)")
DRIFT_KEYS = {"新增": "added", "变更": "changed", "消失": "removed"}
POSITIVE_LINE_RE = re.compile(
    r"^✅ 当前发送面通过：bootstrap=\d+，受审补录=\d+，受审移除=\d+，1A 基础设施=\d+$"
)
# 受限伴生错误格式：首轮因某精确 ID 未匹配分类规则而由同一轮 classify 伴生的空 endpoint_evidence 错误。
COMPANION_EMPTY_ENDPOINT_RE = re.compile(
    r'^-\s+(?P<id>[^\s：]+)：endpoint_evidence 非法:\s*""$'
)
# 默认诊断中可识别的漂移/扫描非错误框架行（标题、说明、make 包装错误行等）；
# 除这些外，若非零退出或退出 0 时夹带未识别错误行，必须判为未知错误并阻断。
_KNOWN_NOISE_PATTERNS = (
    re.compile(r"^❌ 发送面相对基线发生漂移：?$"),
    re.compile(r"^扫描失败：$"),
    re.compile(r"^\d+\s*条\s*sink\s*未匹配任何分类规则：?$"),
    re.compile(r"^\d+\s*条分类结果不完整：?$"),
    re.compile(r"^新增发送点必须在\s+cmd/egressscan/classify\.go\s+显式登记。?$"),
    re.compile(r"^in-scope 必须用 funcExact 精确到函数：多平台共用文件里，文件级通配会产生错误绑定。$"),
    re.compile(r"^bootstrap_commit 之后新增的裸 sink 禁止进入 legacy，必须立即失败。$"),
    re.compile(r"^仅 pre-bootstrap 遗漏可进入受审补录清单，并须通过 replay 证明其在锚点提交中已存在。$"),
    re.compile(r"^请先补齐分类规则后重跑"),
    re.compile(r"^如确认发送面变动合规"),
    re.compile(r"^exit status \d+$"),
    re.compile(r"^make(?:\[\d+\])?:\s*\*\*\*.*Error\s+\d+$"),
)
# 两类陈旧/部分组元数据或变更关键字（不得在默认诊断中静默放过为 passed）。
_PARTIAL_GROUP_MARKER = "上游新增发送点只出现"
_STALE_EXEMPTION_MARKER = "基础设施豁免已陈旧"
_SYNTAX_FALLBACK_MARKER = "syntax_fallback_files"
UPSTREAM_SCAN_METHOD = (
    "受维护分支 HEAD 与目标 tag 以 -X ours 试合并（冲突块取 fork 侧，仅供扫描），先在试扫描树离线 "
    "go mod tidy 修正拼合后的 backend/go.mod（失败如实记入 go_mod_tidy），再运行 "
    "make egress-scanner-check；冲突块内的上游新增发送点看不到，由试验区完整门禁兜底"
)
# 试扫描树离线 go mod tidy 失败、且扫描器因此没有得出结论（outcome=error）时，加在报告 error 前面的说明，
# 让 run_preflight 里"上游发送点试扫描未得出结论"那条阻断能直接看出根因。
GO_MOD_TIDY_FAILED_HINT = (
    "试扫描树离线 go mod tidy 失败：上游新增依赖可能不在本机模块缓存，"
    "可先在联网环境对上游 tag 执行 go mod download 后重跑预检"
)
REGISTRATION_HINT = (
    "在主干 backend/cmd/egressscan/post_bootstrap_acceptance.go 的 reviewedPostBootstrapSinkAdditions "
    "按候选树实际分类预先登记（absentBeforeMerge＋同一 mergeGroup）；缺分类规则的先在 classify.go 补规则；"
    "登记后重封基线，再 plan-create；决定不接通的（如邀请好友按 B 方案），在试验区删除该调用、由 U-2 surface-scan "
    "确认即可，不必登记"
)


def _is_known_scanner_boilerplate(line: str) -> bool:
    stripped = line.strip()
    if not stripped:
        return True
    if POSITIVE_LINE_RE.fullmatch(stripped):
        return True
    return any(pattern.search(stripped) for pattern in _KNOWN_NOISE_PATTERNS)


def parse_scanner_check_output(stdout: str, stderr: str, exit_code: int) -> dict[str, Any]:
    """解析扫描器基线检查的输出，按漂移与扫描失败两类归并发送点 ID，并严格拦下假绿与未知错误。"""

    parsed: dict[str, Any] = {
        "exit_code": exit_code,
        "added": [],
        "changed": [],
        "removed": [],
        "unclassified": [],
        "classification_problems": [],
        "metadata_changes": [],
        "unrecognized_lines": [],
    }
    section: str | None = None
    for raw_line in f"{stdout}\n{stderr}".splitlines():
        drift = DRIFT_LINE_RE.match(raw_line)
        if drift:
            if drift.group(2).startswith("["):
                # "[变更] [基线元数据] …" 是扫描器对基线元数据（如加载包数／类型回退）的比较，不是发送点。
                parsed["metadata_changes"].append(raw_line.strip())
            else:
                parsed[DRIFT_KEYS[drift.group(1)]].append({"scan_candidate_id": drift.group(2), "line": raw_line.strip()})
            continue
        if "条 sink 未匹配任何分类规则" in raw_line:
            section = "unclassified"
            continue
        if "条分类结果不完整" in raw_line:
            section = "classification_problems"
            continue
        listed = LIST_LINE_RE.match(raw_line)
        if listed and section is not None:
            parsed[section].append({"scan_candidate_id": listed.group(1), "line": raw_line.strip()})
            continue
        if raw_line.strip() and not raw_line.startswith(" "):
            section = None
        if not _is_known_scanner_boilerplate(raw_line):
            parsed["unrecognized_lines"].append(raw_line.strip())

    for key in ("added", "changed", "removed", "unclassified", "classification_problems"):
        parsed[key] = sorted(
            {item["scan_candidate_id"]: item for item in parsed[key]}.values(),
            key=lambda item: item["scan_candidate_id"],
        )
    positive = len(re.findall(
        r"^✅ 当前发送面通过：bootstrap=\d+，受审补录=\d+，受审移除=\d+，1A 基础设施=\d+$", stdout, re.M,
    ))
    findings = any(parsed[key] for key in (
        "unclassified", "classification_problems", "added", "changed", "removed", "metadata_changes",
    ))
    unrecognized = parsed["unrecognized_lines"]
    # 反例 3：退出 0 且成功行夹带任何未识别错误或异常行，必须判 error 阻断。
    if (
        exit_code == 0
        and (positive != 1 or findings or bool(unrecognized) or "扫描失败：" in f"{stdout}\n{stderr}")
    ) or (exit_code != 0 and positive):
        parsed["outcome"] = "error"
        parsed["error"] = "扫描缺少唯一的成功记录，或记录与退出码／发现／未识别输出矛盾"
    elif exit_code == 0:
        parsed["outcome"] = "passed"
    elif parsed["unclassified"] or parsed["classification_problems"]:
        if unrecognized:
            parsed["outcome"] = "error"
            parsed["error"] = "扫描失败中混入未识别错误：" + "；".join(unrecognized[:5])
        else:
            parsed["outcome"] = "scan_failed"
    elif parsed["added"] or parsed["changed"] or parsed["removed"] or parsed["metadata_changes"]:
        # 反例 2：元数据漂移或变更混入未知错误，必须判 error 阻断，不能降级成普通 drift。
        if unrecognized:
            parsed["outcome"] = "error"
            parsed["error"] = "扫描漂移中混入未识别错误：" + "；".join(unrecognized[:5])
        else:
            parsed["outcome"] = "drift"
    else:
        parsed["outcome"] = "error"
        parsed["error"] = (stderr.strip() or stdout.strip())[-2000:]
    return parsed


def _has_syntax_fallback_drift(metadata_changes: list[str]) -> bool:
    return any(_SYNTAX_FALLBACK_MARKER in item for item in metadata_changes)


def _partial_group_items(changed: list[dict[str, Any]], metadata_changes: list[str]) -> list[str]:
    found = [item["line"] for item in changed if _PARTIAL_GROUP_MARKER in item.get("line", "")]
    found.extend(item for item in metadata_changes if _PARTIAL_GROUP_MARKER in item)
    return found


def _stale_exemption_items(changed: list[dict[str, Any]]) -> list[dict[str, Any]]:
    return [item for item in changed if _STALE_EXEMPTION_MARKER in item.get("line", "")]


def _is_companion_empty_endpoint_problem(problem: dict[str, Any], first_unclassified_ids: set[str]) -> bool:
    """判定某条首轮分类问题是否严格属于首轮精确未分类 ID 所伴生的空 endpoint_evidence 错误。"""

    line = str(problem.get("line", "")).strip()
    match = COMPANION_EMPTY_ENDPOINT_RE.fullmatch(line)
    if match is None:
        return False
    problem_id = problem.get("scan_candidate_id")
    return problem_id == match.group("id") and problem_id in first_unclassified_ids


def _resolve_classification_problems(
    upstream_scan: dict[str, Any],
) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """区分真实分类问题与首轮未分类 ID 伴生且次轮已消失的空 endpoint_evidence 问题。

    仅当：
    1. 存在 ``before_temporary_classification``（首轮原始诊断完整保留）且次轮临时分类未出现 ``outcome == "error"``；
    2. 次轮 ``classification_problems`` 为空（伴生错在次轮临时分类后已彻底消失）；
    3. 首轮每条待归并的 ``classification_problems`` 均精确匹配 ``COMPANION_EMPTY_ENDPOINT_RE``，
       且其 ID 精确属于首轮 ``unclassified`` 集合，且也出现在 ``temporarily_classified`` 中；
    才把该条归入 ``collapsed_companion_problems``；其余任何问题均保留在 ``active_problems`` 并阻断。
    """

    first_scan = upstream_scan.get("before_temporary_classification") or {}
    first_problems = list(first_scan.get("classification_problems", []))
    second_problems = list(upstream_scan.get("classification_problems", []))
    first_unclassified_ids = {item["scan_candidate_id"] for item in first_scan.get("unclassified", [])}
    temp_classified_ids = set(upstream_scan.get("temporarily_classified", []))
    second_succeeded = (
        bool(first_scan)
        and upstream_scan.get("outcome") in {"passed", "drift"}
        and not second_problems
    )

    active: dict[tuple[str, str], dict[str, Any]] = {}
    collapsed: dict[tuple[str, str], dict[str, Any]] = {}
    for item in first_problems:
        key = (item["scan_candidate_id"], item["line"])
        if (
            second_succeeded
            and item["scan_candidate_id"] in temp_classified_ids
            and _is_companion_empty_endpoint_problem(item, first_unclassified_ids)
        ):
            collapsed[key] = item
        else:
            active[key] = item
    for item in second_problems:
        key = (item["scan_candidate_id"], item["line"])
        active[key] = item
    return (
        [active[key] for key in sorted(active)],
        [collapsed[key] for key in sorted(collapsed)],
    )


def _rename_candidates(removed: list[dict[str, Any]], added: list[dict[str, Any]]) -> list[dict[str, str]]:
    """按"同文件同发送类型、函数改名"或"同函数同发送类型、换文件"配对消失与新增的发送点。"""

    def split(identifier: str) -> tuple[str, str, str] | None:
        if "@" not in identifier or "#" not in identifier:
            return None
        function, location = identifier.split("@", 1)
        file_part, _, kind = location.partition("#")
        return function, file_part, kind

    pairs: list[dict[str, str]] = []
    used: set[str] = set()
    for old in removed:
        old_parts = split(old["scan_candidate_id"])
        if old_parts is None:
            continue
        for new in added:
            identifier = new["scan_candidate_id"]
            new_parts = split(identifier)
            if identifier in used or new_parts is None or old_parts[2] != new_parts[2]:
                continue
            if old_parts[1] == new_parts[1] or old_parts[0] == new_parts[0]:
                pairs.append({"before": old["scan_candidate_id"], "after": identifier})
                used.add(identifier)
                break
    return pairs


def _go_mod_tidy_failed(go_mod_tidy: Any) -> bool:
    return isinstance(go_mod_tidy, dict) and go_mod_tidy.get("status") == "failed"


def scanner_coverage(upstream_scan: dict[str, Any] | None, candidate_merge: dict[str, Any]) -> dict[str, Any]:
    """第五项：上游新增发送点是否已在主干预先登记（UM-13），另附试合并无冲突时的 fork→候选差异。

    ``go_mod_tidy`` 原样带出试扫描树的离线 ``go mod tidy`` 结果（试扫描没有产出结果时为 None）。
    整理失败但扫描仍得出结论（passed／drift 等）时只记录、不额外阻断；整理失败且扫描因此没有得出
    结论（outcome=error）时，报告的 ``error`` 前面加上整理失败的说明，让阻断信息直接看出根因。
    """

    if not isinstance(upstream_scan, dict):
        return {
            "status": "failed",
            "method": UPSTREAM_SCAN_METHOD,
            "reason": "试扫描没有产出结果",
            "go_mod_tidy": None,
            "candidate_merge": candidate_merge,
        }
    # 同一发送点可能既缺分类规则（第一轮）又在补临时分类后报"[新增]"（第二轮），按 ID 合并。
    missing_classification = {item["scan_candidate_id"] for item in upstream_scan["unclassified"]}
    merged = {item["scan_candidate_id"]: item for item in upstream_scan["unclassified"] + upstream_scan["added"]}
    unregistered = [
        {**merged[identifier], "missing_classification": identifier in missing_classification}
        for identifier in sorted(merged)
    ]
    active_problems, collapsed_companion = _resolve_classification_problems(upstream_scan)
    metadata_changes = list(upstream_scan.get("metadata_changes", []))
    changed_sinks = list(upstream_scan["changed"])
    has_syntax_fallback = _has_syntax_fallback_drift(metadata_changes)
    partial_groups = _partial_group_items(changed_sinks, metadata_changes)
    stale_exemptions = _stale_exemption_items(changed_sinks)

    failure_reasons: list[str] = []
    if upstream_scan["outcome"] == "error":
        error = upstream_scan.get("error", "")
        if _go_mod_tidy_failed(upstream_scan.get("go_mod_tidy")):
            exit_code = upstream_scan["go_mod_tidy"].get("exit_code")
            detail = f"退出码 {exit_code}" if isinstance(exit_code, int) else "未能执行"
            error = f"{GO_MOD_TIDY_FAILED_HINT}（go mod tidy {detail}）。扫描器输出：{error}"
        failure_reasons.append(error)
    if active_problems:
        failure_reasons.append("发送点分类不完整，详见 classification_problems")
    # 默认诊断防假绿：仅有 syntax_fallback_files、仅报部分组、仅报陈旧基础设施豁免，均不得判 passed。
    if has_syntax_fallback:
        failure_reasons.append("试扫描出现类型检查回退（syntax_fallback_files），不得判为通过")
    if partial_groups:
        failure_reasons.append("试扫描报部分组缺失：" + "；".join(partial_groups))
    if stale_exemptions:
        ids = "、".join(item["scan_candidate_id"] for item in stale_exemptions)
        failure_reasons.append(f"试扫描报陈旧基础设施豁免：{ids}")

    if failure_reasons:
        status = "failed"
    elif unregistered:
        status = "blocked"
    elif upstream_scan["outcome"] == "scan_failed":
        # 只有分类不完整、没有未分类项时，扫描器不会进入基线比较，看不到[新增]，不能判为通过。
        status = "failed"
        failure_reasons.append("扫描失败且未得出基线比较结论")
    else:
        status = "passed"

    go_mod_tidy = upstream_scan.get("go_mod_tidy")
    report: dict[str, Any] = {
        "status": status,
        "method": UPSTREAM_SCAN_METHOD,
        "scan_exit_code": upstream_scan["exit_code"],
        "go_mod_tidy": go_mod_tidy,
        "unregistered_added_count": len(unregistered),
        "unregistered_added_sinks": unregistered,
        "unclassified_sinks": upstream_scan["unclassified"],
        "temporarily_classified": upstream_scan.get("temporarily_classified", []),
        "classification_problems": active_problems,
        "collapsed_companion_problems": collapsed_companion,
        "changed_sinks": changed_sinks,
        "metadata_changes": metadata_changes,
        "removed_sinks": upstream_scan["removed"],
        "rename_candidates": _rename_candidates(upstream_scan["removed"], upstream_scan["added"]),
        "unresolved_conflict_count": upstream_scan.get("unresolved_conflict_count", 0),
        "candidate_merge": candidate_merge,
    }
    if "before_temporary_classification" in upstream_scan:
        report["before_temporary_classification"] = upstream_scan["before_temporary_classification"]
    if "raw_artifacts" in upstream_scan:
        report["raw_artifacts"] = upstream_scan["raw_artifacts"]
    if unregistered:
        report["registration_hint"] = REGISTRATION_HINT
    if failure_reasons:
        report["error"] = "；".join(reason for reason in failure_reasons if reason)
    return report


def _explain_default_diagnostic_with_trial_evidence(
    upstream_report: dict[str, Any],
    trial_scan: dict[str, Any],
    fork_snapshot: dict[str, Any] | None,
    trial_snapshot: dict[str, Any] | None,
) -> tuple[bool, list[dict[str, Any]], list[str]]:
    """依统一规则用同轮 F/C 证据逐项证明默认拼树特有差异，不手工豁免、不吞真实失败。

    返回 ``(是否可完全归因为默认拼树特有, 逐项证明列表, 仍须阻断的原因列表)``。
    仅当定型树 C 自身复扫完全干净（``outcome == "passed"``，无类型回退、无分类问题、无未闭环变更）
    且 F/C 原始快照齐全时，才检查默认拼树中哪些差异纯属 ``-X ours`` 拼树产物：
    1. 真实分类问题（``classification_problems``）或 ``scan_error``（未知错误/工具失败）一律不能归因豁免；
    2. 仅首轮未分类伴生且次轮已消失的空 ``endpoint_evidence`` 已由 ``collapsed_companion_problems`` 显式记录；
    3. 默认拼树特有的 ``syntax_fallback_files``：仅当同轮 F/C 原始快照均无 ``syntax_fallback_files`` 且
       定型树 ``trial_scan["metadata_changes"]`` 为空、默认拼树 ``unresolved_conflict_count > 0``（或存在默认拼树独有未接通发送点）时，
       才证明它仅是 ``-X ours`` 半冲突拼树导致的类型检查回退，非 C 的问题；
    4. 默认拼树特有的陈旧基础设施豁免（如 ``ContentModerationService.moderationHTTPClient``）：必须用同轮
       F 与 C 原始快照逐项证明该精确 ID 在 F 和 C 中均实际保留且语义记录未变，仅在默认拼树被 ``-X ours`` 遮蔽；
    5. 默认拼树特有的部分组提示：仅当同轮 C 复扫无部分组提示、且 C 快照完整覆盖已登记发送面时证明其属默认拼树差异；
    6. 若默认拼树出现上述之外的任何失败原因，一律继续阻断。
    """

    if upstream_report.get("status") != "failed":
        return True, [], []
    if trial_scan.get("outcome") != "passed" or trial_scan.get("metadata_changes") or trial_scan.get("classification_problems"):
        return False, [], ["默认试扫描未得出结论，且定型树复扫本身未干净通过"]
    if not isinstance(fork_snapshot, dict) or not isinstance(trial_snapshot, dict):
        return False, [], ["默认试扫描未得出结论，且缺少同轮 F/C 原始快照无法逐项证明归因"]

    if upstream_report.get("classification_problems"):
        return False, [], ["默认试扫描存在不可归并的真实分类问题，见 upstream_diagnostic.classification_problems"]

    # 扫描器本身异常（exit_code 异常、go mod tidy 导致无法扫描、未知错误行等）不得归因豁免。
    raw_error = str(upstream_report.get("error") or "")
    for fatal_marker in (
        "扫描缺少唯一的成功记录",
        "混入未识别错误",
        "试扫描树离线 go mod tidy 失败",
        "试扫描没有产出结果",
        "扫描失败且未得出基线比较结论",
    ):
        if fatal_marker in raw_error:
            return False, [], [f"默认试扫描出现底层异常，不可由定型树归因：{fatal_marker}"]

    fork_sinks = {
        sink.get("scan_candidate_id"): {k: v for k, v in sink.items() if k != "line_hint"}
        for sink in fork_snapshot.get("sinks", [])
        if isinstance(sink, dict) and isinstance(sink.get("scan_candidate_id"), str)
    }
    trial_sinks = {
        sink.get("scan_candidate_id"): {k: v for k, v in sink.items() if k != "line_hint"}
        for sink in trial_snapshot.get("sinks", [])
        if isinstance(sink, dict) and isinstance(sink.get("scan_candidate_id"), str)
    }

    proofs: list[dict[str, Any]] = []
    unexplained: list[str] = []

    # 1. 默认拼树独有的陈旧基础设施豁免：必须逐项证明该 ID 在 F 与 C 中均保留且完整。
    for item in _stale_exemption_items(upstream_report.get("changed_sinks", [])):
        cid = item["scan_candidate_id"]
        if cid in fork_sinks and cid in trial_sinks and fork_sinks[cid] == trial_sinks[cid]:
            proofs.append(
                {
                    "kind": "default_only_stale_exemption",
                    "scan_candidate_id": cid,
                    "proof": "同轮 F 与 C 原始快照均保留该精确 ID 且语义记录一致，仅默认 -X ours 拼树报豁免陈旧",
                }
            )
        else:
            unexplained.append(f"默认试扫描陈旧豁免无法由同轮 F/C 快照证明保留：{cid}")

    # 2. 默认拼树独有的 syntax_fallback_files：必须证明同轮 F/C 均零回退，且默认拼树确有冲突或额外未接通项。
    if _has_syntax_fallback_drift(upstream_report.get("metadata_changes", [])):
        fork_fb = fork_snapshot.get("syntax_fallback_files") or []
        trial_fb = trial_snapshot.get("syntax_fallback_files") or []
        default_unreg = {item["scan_candidate_id"] for item in upstream_report.get("unregistered_added_sinks", [])}
        default_only_unreg = sorted(cid for cid in default_unreg if cid not in trial_sinks)
        if not fork_fb and not trial_fb and (upstream_report.get("unresolved_conflict_count", 0) > 0 or default_only_unreg):
            proofs.append(
                {
                    "kind": "default_only_syntax_fallback",
                    "default_only_unregistered_sinks": default_only_unreg,
                    "unresolved_conflict_count": upstream_report.get("unresolved_conflict_count", 0),
                    "proof": "同轮 F 与 C 原始快照均无类型检查回退，仅默认 -X ours 半冲突拼树触发回退",
                }
            )
        else:
            unexplained.append("默认试扫描出现 syntax_fallback_files 且无法证明仅由默认拼树冲突引起")

    # 3. 默认拼树独有的部分组提示：仅当 C 自身无此提示且未漏掉已登记发送点。
    partial_groups = _partial_group_items(
        upstream_report.get("changed_sinks", []),
        upstream_report.get("metadata_changes", []),
    )
    if partial_groups:
        default_unreg = {item["scan_candidate_id"] for item in upstream_report.get("unregistered_added_sinks", [])}
        default_only_unreg = sorted(cid for cid in default_unreg if cid not in trial_sinks)
        if upstream_report.get("unresolved_conflict_count", 0) > 0 or default_only_unreg:
            proofs.append(
                {
                    "kind": "default_only_partial_group",
                    "items": partial_groups,
                    "proof": "同轮定型树 C 完整复扫已通过且无部分组缺失，默认拼树差异源于 -X ours 冲突取舍",
                }
            )
        else:
            unexplained.append("默认试扫描报部分组缺失且无默认拼树冲突证据支撑")

    # 若 upstream_report 标了 failed，但上述三类加伴生问题都未命中（说明还有未知的失败来源），必须继续阻断。
    if not proofs and not unexplained:
        unexplained.append("默认试扫描未得出结论，且无明确可归因的默认拼树特有差异")

    return (len(unexplained) == 0), proofs, unexplained


def trial_scanner_coverage(
    upstream_report: dict[str, Any],
    trial_binding: dict[str, str] | None,
    trial_scan: dict[str, Any] | None,
    trial_error: str | None,
    *,
    candidate_merge: dict[str, Any] | None = None,
    fork_snapshot: dict[str, Any] | None = None,
    trial_snapshot: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """定型树决定待登记项；原始试扫描异常、候选不完整或元数据漂移仍阻断。"""

    candidate = candidate_merge if candidate_merge is not None else upstream_report["candidate_merge"]
    if trial_binding is None or trial_scan is None:
        return {
            "status": "failed",
            "method": "双父定型树全量复扫",
            "error": trial_error or "没有定型树复扫证据",
            "upstream_diagnostic": upstream_report,
            "candidate_merge": candidate,
        }
    coverage = scanner_coverage(trial_scan, candidate)
    coverage.update({
        "method": "双父定型树全量复扫（不补临时分类，不改依赖文件）",
        "trial": trial_binding,
        "upstream_diagnostic": upstream_report,
    })
    errors: list[str] = [trial_error] if trial_error is not None else []
    if upstream_report["status"] == "failed":
        explained, proofs, unexplained = _explain_default_diagnostic_with_trial_evidence(
            upstream_report, trial_scan, fork_snapshot, trial_snapshot
        )
        if explained and proofs:
            coverage["default_diagnostic_attribution"] = {
                "status": "attributed_to_default_merge_only",
                "proofs": proofs,
            }
        else:
            errors.extend(unexplained or ["默认试扫描未得出结论，见 upstream_diagnostic"])
    if trial_scan["classification_problems"]:
        errors.append("定型树分类结果不完整")
    if trial_scan["metadata_changes"]:
        errors.append("定型树扫描元数据漂移（含范围、构建矩阵或类型检查回退）")
    if trial_scan["changed"]:
        errors.append("定型树已有发送点或合同发生未承接的变化")
    if trial_scan["removed"]:
        errors.append("定型树移除了已有发送点，未见扫描器认可的承接")
    if errors:
        coverage["status"] = "failed"
        if coverage.get("error"):
            errors.append(coverage["error"])
        coverage["error"] = "；".join(errors)
    if coverage["status"] != "passed" and not coverage.get("error"):
        coverage["error"] = "定型树仍有未闭合的发送点或分类"
    return coverage


def conflict_closure(conflict_paths: list[str], upstream_changed_path_count: int) -> dict[str, Any]:
    return {
        "conflict_count": len(conflict_paths),
        "conflict_paths": list(conflict_paths),
        "upstream_changed_path_count": upstream_changed_path_count,
    }
