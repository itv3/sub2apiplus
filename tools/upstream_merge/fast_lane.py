"""试验区快线（``make upstream-gate-fast``）：试验 worktree 定型后、建正式 Plan 之前的检查集合。

v0.2.17 试验区全量门禁 64 分 29 秒，其中采集工具线 33 分 38 秒、go 测试线 14 分 29 秒；这两条线查出的失败全部是
冻结摘要类（试验区还没生成台账，本来就会红），没有一条功能问题。快线跳过这两条整线，换成“冲突相关的定向回归”，
功能问题仍在试验区发现，正式 U-4 全量兜底。

检查线（按执行顺序，遇错不停，按实测耗时从短到长，首条结论在一分钟内给出）：

* ``toolchain``：候选 ``toolchain-check``（候选树自己声明的 Go／lint 版本与本机实际版本一致），约 0.1 秒；
* ``secret-scan``：候选密钥扫描，与 U-4 同一份 ``secret_scan`` 门禁（取自 request 或标准模板），不到 1 秒；
* ``lint``：golangci-lint 默认、unit、integration 三种标签（遵循 ``UPSTREAM_GATE_GOLANGCI_LINT``），约 12 秒；
* ``frontend``：lint:check、typecheck、关键 vitest，约 28 秒；
* ``targeted-regression``：定向回归清单（见 ``targeted_regression.py``）里的 go test、前端用例、部署脚本检查等；
  清单要求退回全量时跑三组全量 go test；v0.2.18 演示清单约 10 分钟；
* ``egress-spec``：``make -k check-egress-spec``，归因只认 ``egress-spec-go-test`` 里的冻结摘要比对。试验区没有台账时
  冻结测试失败，执行器还会单独重跑一次失败单元做诊断，实测约 17 分钟，是最长的一条，所以放在功能检查之后；
* ``worktree``：全部检查结束后候选树必须仍然干净。

失败归因：``functional`` 阻断；``frozen_digest_pending_ledger``（冻结摘要类，台账尚未生成）记为“待台账闭合”，
不阻断快线。归因不清的一律按功能失败处理，规则见 ``fast_attribution.py``。总结论：

* ``passed``：全部通过；
* ``passed_pending_ledger``：失败项**只有**冻结摘要类，可以建正式 Plan，台账在 Plan 的最终 revision 由工具一次性生成；
* ``passed_with_gaps``：没有功能失败，但定向回归清单里有归不了类的文件（``unresolved``），快线不能证明它们被测过；
  用独立的退出码 3，输出逐项列出须补足的验证，补足并在汇报里写明之前不要建 Plan；
* ``failed``：有功能失败（含归因不清的），不得建 Plan，按现行修复规则处理。

结论优先级：failed > passed_with_gaps > passed_pending_ledger > passed。有待台账闭合项时，状态文件的 ``pending_ledger``
和输出照样逐项列出，不因为结论被更高优先级盖过而消失。

退出码：passed／passed_pending_ledger 为 0，failed 为 1，passed_with_gaps 为 3。``make`` 会把配方的任何非 0 退出码统一成 2，
所以经 make 运行时要靠输出末尾固定的 ``FAST-RESULT`` 一行或状态文件的 ``result`` 区分，不能只看退出码。

快线记录不是 U-4 全量收据：状态文件用独立 schema（``FAST_STATUS_SCHEMA``），``workflow._load_runner_status``
只认 full 模式的 schema，拒绝快线记录；正式 U-4 保留完整验收，不因快线通过而缺项。
"""

from __future__ import annotations

import json
import os
import sys
import tempfile
import time
from collections.abc import Callable, Sequence
from dataclasses import dataclass, field, replace
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from .canonical import expect_object, expect_sha256, file_binding, load_json, sha256_bytes
from .errors import UpstreamMergeError
from .fast_attribution import CLASS_FROZEN_PENDING, CLASS_FUNCTIONAL, CLASSIFICATIONS
from .gate_runner import (
    ATTRIBUTION_EGRESS_SPEC,
    ATTRIBUTION_GO_TEST,
    BUILD_TAGS,
    FAST_STATUS_SCHEMA,
    STATUS_SCHEMA,
    Lane,
    Step,
    StepResult,
    _go_test_step,
    _lint_step,
    resolve_integration,
    run_lanes,
)
from .gitops import assert_git_repository, commit_tree, rev_parse, status_paths
from .targeted_regression import (
    GO_TAG_SETS,
    frontend_vitest_argv,
    go_test_argv,
    load_targeted_regression,
)
from .toolchain import check_toolchain, describe_mismatches

RESULT_PASSED = "passed"
RESULT_PENDING = "passed_pending_ledger"
RESULT_GAPS = "passed_with_gaps"
RESULT_FAILED = "failed"
RESULTS = (RESULT_PASSED, RESULT_PENDING, RESULT_GAPS, RESULT_FAILED)
# 退出码：failed 与“有须补足的验证”各用独立的非 0 码，监视脚本能区分（经 make 时被统一成 2，见模块说明）。
EXIT_FAILED = 1
EXIT_GAPS = 3
FAST_RESULT_PREFIX = "FAST-RESULT"
DEFAULT_REQUEST_RELATIVE = "tools/upstream_merge/request_template_v2.json"
PENDING_LEDGER_LABEL = "待台账闭合"
NOT_U4_NOTICE = (
    "本记录是试验区快线记录，不是 U-4 全量收据：正式 U-4 仍执行完整的 12 类门禁（含采集工具线与整套 go test），"
    "快线通过不减少 U-4 的任何覆盖项"
)
# 对比用的全量状态文件里可能带的候选提交位置（full 模式现行的状态文件没有这个字段；将来加了或人工附上就能机器核对）。
COMPARE_COMMIT_PATHS = (("repository", "commit"), ("candidate_commit",), ("commit",))
IDENTITY_UNVERIFIED_NOTE = (
    "候选身份未经机器核对：对比用的全量状态文件不带候选提交号，两次运行是否针对同一候选只能靠操作员保证"
)
CACHE_NOTES = (
    "对比耗时的两次运行必须是同一候选、同一台机器；Go 编译缓存会影响先后两次的耗时（无法关闭），go test 一律 -count=1 不用结果缓存",
    "快线比原全量多出的耗时来自新增的定向回归（targeted-regression 线）与前置检查（toolchain、secret-scan），状态里分线列出",
)


def _now() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


# ---------------------------------------------------------------------------
# 启动前检查与上下文
# ---------------------------------------------------------------------------


@dataclass
class FastContext:
    """一次快线运行的输入与事实。"""

    repository_root: Path
    codex_source_root: Path
    manifest: dict[str, Any]
    manifest_path: Path
    manifest_sha256: str
    request_path: Path
    request_sha256: str
    status_file: Path
    log_dir: Path
    commit: str
    tree: str
    compare_with: Path | None = None
    # 对比用全量状态文件的读取结果（见 load_compare_status）；没有 --compare-with 时为 None。
    compare: dict[str, Any] | None = None
    # 内联前置检查记下的环境事实（Go／lint 版本、密钥扫描门禁 id），写进状态文件。
    records: dict[str, Any] = field(default_factory=dict)


def prepare_fast_run(
    repository_root: Path,
    codex_source_root: Path,
    *,
    targeted: Path | None,
    request: Path | None,
    status_file: Path | None,
    log_dir: Path | None,
    compare_with: Path | None,
    check_frontend: bool = True,
) -> FastContext:
    """快线开跑前的检查：清单可信且绑定当前 HEAD、候选树干净、前端依赖到位、输出位置未被占用。

    任何一项不满足都抛 ``UpstreamMergeError``，不执行任何检查线（拒绝比跑出无效结论好）。
    """

    root = assert_git_repository(repository_root)
    if targeted is None:
        raise UpstreamMergeError(
            "快线需要定向回归清单：先运行 targeted-regression-plan 生成，再用 UPSTREAM_GATE_TARGETED=<清单.json> 或 --targeted 传入"
        )
    manifest_path = targeted if targeted.is_absolute() else (Path.cwd() / targeted)
    manifest = load_targeted_regression(manifest_path)
    commit = rev_parse(root, "HEAD^{commit}")
    planned = manifest["inputs"]["candidate_commit"]
    if planned != commit:
        raise UpstreamMergeError(
            f"定向回归清单针对的候选提交 {planned[:12]} 不是当前 HEAD {commit[:12]}：候选变化后须重新生成清单"
        )
    dirty = status_paths(root)
    if dirty:
        raise UpstreamMergeError(
            f"试验 worktree 有未提交的改动（{', '.join(dirty[:5])}{' 等' if len(dirty) > 5 else ''}）："
            "快线按提交核对清单，先提交或清理，再重新生成清单"
        )
    if check_frontend:
        from .workflow import _assert_frontend_dependencies

        _assert_frontend_dependencies(root)
    request_path = request if request is not None else root / DEFAULT_REQUEST_RELATIVE
    if not request_path.is_absolute():
        request_path = Path.cwd() / request_path
    if request_path.is_symlink() or not request_path.is_file():
        raise UpstreamMergeError(f"request 或标准模板不是可信普通文件：{request_path}")
    resolved_log_dir = log_dir if log_dir is not None else None
    if resolved_log_dir is not None:
        if not resolved_log_dir.is_absolute():
            resolved_log_dir = Path.cwd() / resolved_log_dir
        if resolved_log_dir.exists():
            raise UpstreamMergeError(f"快线日志目录已存在，禁止覆盖上一轮证据：{resolved_log_dir}")
    resolved_status = status_file
    if resolved_status is not None:
        if not resolved_status.is_absolute():
            resolved_status = Path.cwd() / resolved_status
        if resolved_status.exists() or resolved_status.is_symlink():
            raise UpstreamMergeError(f"快线状态文件已存在，禁止覆盖上一轮证据：{resolved_status}")
        if not resolved_status.parent.is_dir():
            # 状态文件在整轮结束后才写；目录不存在要在开跑前就拒绝，不能跑完才发现写不出结果。
            raise UpstreamMergeError(f"快线状态文件所在目录不存在：{resolved_status.parent}")
    compare = None
    if compare_with is not None:
        if not compare_with.is_file():
            raise UpstreamMergeError(f"对比用的全量状态文件不存在：{compare_with}")
        compare = load_compare_status(compare_with, commit)
    # 全部校验通过之后才创建日志目录，拒绝启动不留垃圾。
    if resolved_log_dir is None:
        resolved_log_dir = Path(tempfile.mkdtemp(prefix="upstream-gate-fast-"))
    else:
        resolved_log_dir.mkdir(parents=True, mode=0o700)
    if resolved_status is None:
        resolved_status = resolved_log_dir / "fast-status.json"
    return FastContext(
        repository_root=root,
        codex_source_root=codex_source_root,
        manifest=manifest,
        manifest_path=manifest_path,
        manifest_sha256=file_binding(manifest_path)["sha256"],
        request_path=request_path,
        request_sha256=file_binding(request_path)["sha256"],
        status_file=resolved_status,
        log_dir=resolved_log_dir,
        commit=commit,
        tree=commit_tree(root, commit),
        compare_with=compare_with,
        compare=compare,
    )


# ---------------------------------------------------------------------------
# 检查线
# ---------------------------------------------------------------------------


def _toolchain_inline(context: FastContext) -> Callable[[], tuple[int, str]]:
    def run() -> tuple[int, str]:
        report = check_toolchain(context.repository_root, "candidate")
        context.records["toolchain"] = {
            "result": report["result"],
            "go": report["actual"]["go"],
            "golangci_lint": report["actual"]["golangci_lint"],
            "expected": report.get("expected"),
        }
        text = json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
        if report["result"] != "passed":
            text += "候选工具链版本核对未通过：" + "；".join(describe_mismatches(report)) + "\n"
            return 1, text
        return 0, text

    return run


def _secret_scan_inline(context: FastContext) -> Callable[[], tuple[int, str]]:
    def run() -> tuple[int, str]:
        from .gate_guard import candidate_secret_scan_from_request

        report = candidate_secret_scan_from_request(context.request_path, context.repository_root)
        context.records["secret_scan"] = {
            "result": report["result"],
            "gate_id": report["scan"].get("gate_id"),
            "request": str(context.request_path),
            "request_sha256": context.request_sha256,
        }
        text = json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
        if report["result"] != "passed":
            text += "候选密钥扫描未通过：" + "；".join(report["blockers"]) + "\n"
            return 1, text
        return 0, text

    return run


def render_checklist(manifest: dict[str, Any]) -> str:
    """把定向回归清单渲染成人读的检查清单：每个定向项与冲突／依赖的对应关系、不需要测试的文件、需要补足验证的文件。"""

    go = manifest["go"]
    facts = manifest["facts"]
    summary = manifest["summary"]
    lines = [
        "===== 定向回归清单 =====",
        f"候选提交 {manifest['inputs']['candidate_commit']}；fork {manifest['inputs']['fork_commit'][:12]}；"
        f"上游 {manifest['inputs']['upstream_ref']}（{manifest['inputs']['upstream_commit'][:12]}）；merge-base {manifest['inputs']['merge_base'][:12]}",
        f"冲突文件 {summary['conflict_file_count']} 个；实际修改 {summary['actual_modified_count']} 个；"
        f"仅上游改动且与上游相同 {facts['upstream_only_unchanged_count']} 个（Go 包仍按依赖规则纳入）",
    ]
    if go["fallback_full_go"]:
        lines.append("Go：退回全量 go test（默认、unit、integration 三组），理由：")
        lines.extend(f"  - {reason}" for reason in go["fallback_reasons"])
    else:
        lines.append(
            f"Go：定向 go test（估算 {go['estimated_seconds']} 秒，预算 {go['budget_seconds']} 秒；"
            f"integration 不在快线内：{go['integration']['reason']}）"
        )
        for label, data in go["tag_sets"].items():
            lines.append(f"  标签组 {label}：{len(data['packages'])} 个包" + ("" if data["packages"] else "（无）"))
            for covered in data["covered_by_egress_spec_lane"]:
                lines.append(f"    不重复执行 {covered}：出站规格线已按默认标签完整跑过")
        for entry in go["affected_packages"]:
            lines.append(f"  包 {entry['dir'] or '.'}：{'；'.join(entry['reasons'])}")
        if go["transitive_not_included"]:
            lines.append(f"传递导入者未纳入（预算）{len(go['transitive_not_included'])} 个，由正式 U-4 兜底：")
            lines.extend(f"  - 包 {item['package']}（距离 {item['distance']}）：{item['reason']}" for item in go["transitive_not_included"])
    frontend = manifest["frontend"]
    if frontend["spec_files"]:
        lines.append(f"前端：{len(frontend['changed_files'])} 个改动文件，按 import 依赖图选出 {len(frontend['spec_files'])} 个用例：")
        lines.extend(f"  - {spec}（{frontend['specs'][spec]['reason']}）" for spec in frontend["spec_files"])
    for spec, reason in frontend.get("excluded_specs", {}).items():
        lines.append(f"前端用例 {spec} 不跑：{reason}")
    lines.append(f"前端局限：{frontend['limitation']}（本次上游单侧改动的前端文件 {frontend['upstream_only_unselected_count']} 个）")
    for suite in manifest["python"]:
        lines.append(f"Python：{' '.join(suite['argv'])}（{suite['reason']}；涉及 {len(suite['files'])} 个文件）")
    for command in manifest["shell"]["commands"]:
        lines.append(f"部署脚本：{' '.join(command)}（{manifest['shell']['reason']}）")
    if any(manifest["shell"]["requires_docker"]):
        lines.append("  其中调用 docker 的命令在本机没有 Docker 时记为未执行，由 U-4／CI 补齐")
    if manifest["no_test_needed"]:
        lines.append(f"不需要测试的文件 {len(manifest['no_test_needed'])} 个：")
        lines.extend(f"  - {item['path']}：{item['reason']}" for item in manifest["no_test_needed"])
    if manifest["unresolved"]:
        lines.append(f"【须补足验证】归不了类的文件 {len(manifest['unresolved'])} 个，快线不能证明它们被测过：")
        lines.extend(f"  - {item['path']}：{item['reason']}" for item in manifest["unresolved"])
    return "\n".join(lines) + "\n"


def _checklist_inline(context: FastContext) -> Callable[[], tuple[int, str]]:
    def run() -> tuple[int, str]:
        return 0, render_checklist(context.manifest)

    return run


def _worktree_inline(context: FastContext) -> Callable[[], tuple[int, str]]:
    def run() -> tuple[int, str]:
        dirty = status_paths(context.repository_root)
        context.records["worktree_after_run"] = dirty
        if dirty:
            return 1, "检查结束后候选树被弄脏（与 U-4 同一条规则）：" + "、".join(dirty[:20]) + "\n"
        return 0, "检查结束后候选树仍然干净\n"

    return run


def _inline_step(name: str, label: str, inline: Callable[[], tuple[int, str]]) -> Step:
    return Step(name=name, argv=("(本进程内执行)", label), inline=inline)


# 与预检（workflow.run_preflight）完全一致的 5 个离线 Go 环境变量，确保本地快线与预检离线语义等价。
OFFLINE_GO_ENV_ITEMS: tuple[tuple[str, str], ...] = (
    ("GOPROXY", "off"),
    ("GOSUMDB", "off"),
    ("GONOPROXY", "none"),
    ("GOVCS", "*:off"),
    ("GOTOOLCHAIN", "local"),
)
OFFLINE_GO_ENV_KEYS: tuple[str, ...] = tuple(key for key, _value in OFFLINE_GO_ENV_ITEMS)


def _targeted_steps(context: FastContext) -> list[Step]:
    manifest = context.manifest
    go = manifest["go"]
    steps = [_inline_step("targeted-checklist", "定向回归清单", _checklist_inline(context))]
    if go["fallback_full_go"]:
        for tag in BUILD_TAGS:
            base = _go_test_step(tag)
            # 快线不用 -json 事件流：归因直接读分存的完整 stdout/stderr，并附带标签/包集元数据与离线变量。
            steps.append(
                replace(
                    base,
                    env=base.env + OFFLINE_GO_ENV_ITEMS,
                    go_json_name=None,
                    attribution=ATTRIBUTION_GO_TEST,
                    capture_streams=True,
                    evidence_meta=(("tags", tag or "default"), ("packages", "./...")),
                )
            )
    else:
        for label, tags in GO_TAG_SETS:
            packages = go["tag_sets"][label]["packages"]
            if packages:
                steps.append(
                    Step(
                        name=f"go-test-{label}-targeted",
                        argv=tuple(go_test_argv(tags, packages)),
                        cwd="backend",
                        env=OFFLINE_GO_ENV_ITEMS,
                        attribution=ATTRIBUTION_GO_TEST,
                        capture_streams=True,
                        evidence_meta=(("tags", tags or "default"), ("packages", ",".join(packages))),
                    )
                )
    frontend = manifest["frontend"]
    if frontend["spec_files"]:
        steps.append(Step("frontend-vitest-specs", tuple(frontend_vitest_argv(frontend["spec_files"]))))
    for index, suite in enumerate(manifest["python"], start=1):
        steps.append(Step(f"python-tests-{index}", tuple(suite["argv"]), cwd=suite["cwd"]))
    for index, (command, needs_docker) in enumerate(zip(manifest["shell"]["commands"], manifest["shell"]["requires_docker"]), start=1):
        # 脚本真的调用 docker 的（simple-mode 环境检查）本机没有 Docker 时记为未执行，由 U-4／CI 补齐，与 integration 同一规则。
        steps.append(Step(f"deploy-script-{index}", tuple(command), requires_docker=needs_docker))
    return steps


def build_fast_lanes(context: FastContext) -> list[Lane]:
    """快线的检查线，顺序即执行顺序。"""

    return [
        Lane("toolchain", (_inline_step("toolchain-check", "toolchain-check --role candidate", _toolchain_inline(context)),)),
        Lane("secret-scan", (_inline_step("candidate-secret-scan", "candidate-secret-scan", _secret_scan_inline(context)),)),
        Lane("lint", tuple(_lint_step(tag) for tag in BUILD_TAGS)),
        Lane(
            "frontend",
            (
                Step("frontend-lint", ("pnpm", "--dir", "frontend", "run", "lint:check")),
                Step("frontend-typecheck", ("pnpm", "--dir", "frontend", "run", "typecheck")),
                Step("frontend-critical-vitest", ("make", "test-frontend-critical")),
            ),
        ),
        Lane("targeted-regression", tuple(_targeted_steps(context))),
        Lane(
            "egress-spec",
            (
                Step(
                    "check-egress-spec",
                    ("make", "-k", f"CODEX_SPEC_SOURCE_ROOT={context.codex_source_root}", "check-egress-spec"),
                    env=OFFLINE_GO_ENV_ITEMS,
                    unit_executor=True,
                    unit_summary_subdir="check-egress-spec",
                    attribution=ATTRIBUTION_EGRESS_SPEC,
                ),
            ),
        ),
        Lane("worktree", (_inline_step("clean-after-run", "候选树仍干净", _worktree_inline(context)),)),
    ]


# ---------------------------------------------------------------------------
# 结论与状态文件
# ---------------------------------------------------------------------------


def classification_of(result: StepResult) -> str | None:
    """失败步骤的归因；通过与未执行的步骤没有归因。没有明确证明的失败一律是功能失败。"""

    if result.status != "failed":
        return None
    return result.classification if result.classification in CLASSIFICATIONS else CLASS_FUNCTIONAL


def fast_result(results: Sequence[StepResult], *, supplement_required: bool = False) -> str:
    """结论，优先级 failed > passed_with_gaps > passed_pending_ledger > passed。

    failed：有功能失败（含归因不清的）；passed_with_gaps：没有功能失败，但清单里有须补足验证的文件
    （``supplement_required``）；passed_pending_ledger：失败项只有冻结摘要类；否则 passed。
    """

    classes = [classification_of(item) for item in results if item.status == "failed"]
    if any(item != CLASS_FROZEN_PENDING for item in classes):
        return RESULT_FAILED
    if supplement_required:
        return RESULT_GAPS
    if classes:
        return RESULT_PENDING
    return RESULT_PASSED


def fast_exit_code(result: str) -> int:
    """passed 与 passed_pending_ledger 退出 0（待台账闭合不阻断），failed 退出 1，passed_with_gaps 退出 3。"""

    if result == RESULT_FAILED:
        return EXIT_FAILED
    if result == RESULT_GAPS:
        return EXIT_GAPS
    return 0


def _lane_seconds(results: Sequence[StepResult]) -> dict[str, float]:
    totals: dict[str, float] = {}
    for item in results:
        totals[item.lane] = round(totals.get(item.lane, 0.0) + item.duration_seconds, 1)
    return totals


def load_compare_status(path: Path, commit: str) -> dict[str, Any]:
    """读取对比用的全量状态文件：必须是 full 模式的 schema；记录文件 sha256；能取到候选提交号就与当前 HEAD 比对。

    full 模式现行的状态文件不带候选提交号，取不到时 ``candidate_identity`` 记 ``unverified``，并在对比字段的
    ``cache_notes`` 里写明“候选身份未经机器核对”；带了提交号而与当前 HEAD 不一致，直接拒绝（对比没有意义，宁可不记）。
    """

    document = expect_object(load_json(path, "对比用的全量状态文件"), "对比用的全量状态文件")
    if document.get("schema_version") != STATUS_SCHEMA or document.get("mode") != "full":
        raise UpstreamMergeError("--compare-with 必须是 upstream-gate-full 的状态文件（full 模式）")
    recorded: str | None = None
    for keys in COMPARE_COMMIT_PATHS:
        value: Any = document
        for key in keys:
            value = value.get(key) if isinstance(value, dict) else None
        if isinstance(value, str) and value:
            recorded = value
            break
    if recorded is not None and recorded != commit:
        raise UpstreamMergeError(
            f"对比用的全量状态文件针对的候选提交 {recorded[:12]} 不是快线的候选提交 {commit[:12]}：同一候选才能比耗时"
        )
    return {
        "path": str(path),
        "sha256": file_binding(path)["sha256"],
        "document": document,
        "candidate_commit": recorded,
        "candidate_identity": "verified" if recorded is not None else "unverified",
    }


def timing_comparison(results: Sequence[StepResult], elapsed: float, compare: dict[str, Any] | None) -> dict[str, Any]:
    """快线与原全量的耗时对比字段：全量的状态文件由 ``--compare-with`` 给出（同一候选、同一环境下另跑一次 upstream-gate-full）。

    ``compare`` 是 ``load_compare_status`` 的结果。记录对比文件的路径与 sha256、能取到的候选提交号和核对状态；
    取不到候选提交号时在 ``cache_notes`` 里写明“候选身份未经机器核对”。
    """

    fast_lanes = _lane_seconds(results)
    document: dict[str, Any] = {
        "full_status_file": compare["path"] if compare else None,
        "full_status_sha256": compare["sha256"] if compare else None,
        "full_candidate_commit": compare["candidate_commit"] if compare else None,
        "candidate_identity": compare["candidate_identity"] if compare else None,
        "fast_elapsed_seconds": elapsed,
        "full_elapsed_seconds": None,
        "saved_seconds": None,
        "lane_seconds": {"fast": fast_lanes, "full": None},
        "skipped_lanes": None,
        "added_lanes": None,
        "targeted_regression_seconds": fast_lanes.get("targeted-regression"),
        "cache_notes": list(CACHE_NOTES),
    }
    if compare is None:
        return document
    if compare["candidate_identity"] == "unverified":
        document["cache_notes"].append(IDENTITY_UNVERIFIED_NOTE)
    full = compare["document"]
    full_results = [
        StepResult(
            str(step["lane"]), str(step["step"]), str(step["status"]), step["exit_code"], float(step["duration_seconds"])
        )
        for step in full["steps"]
    ]
    full_lanes = _lane_seconds(full_results)
    full_elapsed = float(full["elapsed_seconds"])
    document.update(
        full_elapsed_seconds=full_elapsed,
        saved_seconds=round(full_elapsed - elapsed, 1),
        skipped_lanes=sorted(set(full_lanes) - set(fast_lanes)),
        added_lanes=sorted(set(fast_lanes) - set(full_lanes)),
    )
    document["lane_seconds"]["full"] = full_lanes
    return document


def fast_status_document(
    context: FastContext,
    results: Sequence[StepResult],
    *,
    started_at: str,
    finished_at: str,
    elapsed: float,
) -> dict[str, Any]:
    """快线的机器可读结果：实际执行项、逐项结论与归因、日志位置、耗时，以及绑定的清单摘要。"""

    verdict = fast_result(results, supplement_required=bool(context.manifest["supplement_required"]))
    steps = []
    for item in results:
        steps.append(
            {
                "lane": item.lane,
                "step": item.step,
                "status": item.status,
                "exit_code": item.exit_code,
                "duration_seconds": item.duration_seconds,
                "reason": item.reason,
                "classification": classification_of(item),
                "classification_reason": item.classification_reason
                if item.status == "failed"
                else None,
                "log": {"path": item.log_path, "start": item.log_range[0], "end": item.log_range[1]}
                if item.log_path and item.log_range
                else None,
                "detail": item.detail,
                **({"evidence": item.evidence} if item.evidence is not None else {}),
            }
        )
    manifest = context.manifest
    return {
        "schema_version": FAST_STATUS_SCHEMA,
        "mode": "fast",
        "not_u4_receipt": True,
        "notice": NOT_U4_NOTICE,
        "repository": {"root": str(context.repository_root), "commit": context.commit, "tree": context.tree},
        "started_at_utc": started_at,
        "finished_at_utc": finished_at,
        "elapsed_seconds": elapsed,
        "jobs": 1,
        "log_dir": str(context.log_dir),
        "targeted": {
            "path": str(context.manifest_path),
            "sha256": context.manifest_sha256,
            "identity_sha256": manifest["identity_sha256"],
            "candidate_commit": manifest["inputs"]["candidate_commit"],
            "fallback_full_go": manifest["go"]["fallback_full_go"],
            "fallback_reasons": manifest["go"]["fallback_reasons"],
            "supplement_required": manifest["supplement_required"],
            "supplement_reasons": manifest["supplement_reasons"],
            "transitive_not_included": manifest["go"]["transitive_not_included"],
            "summary": manifest["summary"],
        },
        "request": {"path": str(context.request_path), "sha256": context.request_sha256},
        "environment": {
            "toolchain": context.records.get("toolchain"),
            "secret_scan": context.records.get("secret_scan"),
            "worktree_after_run": context.records.get("worktree_after_run"),
        },
        "steps": steps,
        "executed": [item.key for item in results if item.status in ("passed", "failed")],
        "failed_functional": [item.key for item in results if classification_of(item) == CLASS_FUNCTIONAL],
        "pending_ledger": [item.key for item in results if classification_of(item) == CLASS_FROZEN_PENDING],
        "gaps": list(context.manifest["supplement_reasons"]),
        "not_executed": [item.key for item in results if item.status == "not_executed"],
        "lane_seconds": _lane_seconds(results),
        "timing_comparison": timing_comparison(results, elapsed, context.compare),
        "result": verdict,
    }


def write_fast_status(path: Path, document: dict[str, Any]) -> str:
    """写入状态文件（已存在即拒绝），返回文件的 sha256。"""

    raw = (json.dumps(document, ensure_ascii=False, indent=2, sort_keys=True) + "\n").encode("utf-8")
    with open(path, "xb") as handle:
        handle.write(raw)
    return file_binding(path)["sha256"]


# ---------------------------------------------------------------------------
# 输出
# ---------------------------------------------------------------------------


def _label(item: StepResult) -> str:
    cls = classification_of(item)
    if cls == CLASS_FROZEN_PENDING:
        return f"失败/{PENDING_LEDGER_LABEL}"
    if cls == CLASS_FUNCTIONAL:
        return "失败/功能"
    return item.status


def render_fast_summary(
    results: Sequence[StepResult], *, jobs: int, elapsed: float, supplement_reasons: Sequence[str] = ()
) -> str:
    lines = [
        "",
        f"===== 试验区快线汇总（总耗时 {elapsed} 秒）=====",
        f"{'检查线':<20}{'步骤':<30}{'结果':<22}{'耗时(秒)':>10}",
    ]
    for item in results:
        lines.append(f"{item.lane:<20}{item.step:<30}{_label(item):<22}{item.duration_seconds:>10}")
    functional = [item.key for item in results if classification_of(item) == CLASS_FUNCTIONAL]
    pending = [item.key for item in results if classification_of(item) == CLASS_FROZEN_PENDING]
    skipped = [item.key for item in results if item.status == "not_executed"]
    if functional:
        lines.append(f"结论：failed（功能失败 {len(functional)} 项，阻断，不得建正式 Plan）：{', '.join(functional)}")
    elif supplement_reasons:
        lines.append(
            f"结论：passed_with_gaps（退出码 {EXIT_GAPS}）——没有功能失败，但有 {len(supplement_reasons)} 项须补足验证，"
            "快线不能证明它们被测过；补足并在汇报里写明之前不要建正式 Plan"
        )
    elif pending:
        lines.append(f"结论：passed_pending_ledger——{PENDING_LEDGER_LABEL}，不阻断快线")
    else:
        lines.append("结论：passed")
    if supplement_reasons and not functional:
        lines.append("【须补足的验证】")
        lines.extend(f"  - {reason}" for reason in supplement_reasons)
    if pending:
        lines.append(
            f"【{PENDING_LEDGER_LABEL}】冻结摘要类失败 {len(pending)} 项：{', '.join(pending)}；"
            "试验区还没生成台账，台账在正式 Plan 的最终 revision 由工具一次性生成，U-4 前再做定向冻结检查"
        )
    if skipped:
        lines.append(f"未执行 {len(skipped)} 项：{', '.join(skipped)}（须由 U-4／CI 补齐）")
    return "\n".join(lines) + "\n"


def render_fast_progress(lane: Lane, results: Sequence[StepResult], *, done: int, total: int, elapsed: float) -> str:
    functional = [item.step for item in results if classification_of(item) == CLASS_FUNCTIONAL]
    pending = [item.step for item in results if classification_of(item) == CLASS_FROZEN_PENDING]
    skipped = [item.step for item in results if item.status == "not_executed"]
    if functional:
        verdict = f"功能失败 {len(functional)} 项（{'、'.join(functional)}）"
    elif pending:
        verdict = f"{PENDING_LEDGER_LABEL} {len(pending)} 项（{'、'.join(pending)}），其余通过"
    elif skipped:
        verdict = f"已执行的通过，未执行 {len(skipped)} 项（{'、'.join(skipped)}）"
    else:
        verdict = "全部通过"
    duration = sum(item.duration_seconds for item in results)
    return f"[进度] 检查线 {lane.name} 结束：{verdict}，本线 {duration:.1f} 秒；已结束 {done}/{total} 条，累计 {elapsed:.0f} 秒\n"


def render_closing(context: FastContext, document: dict[str, Any], status_sha256: str) -> str:
    suffix = {
        RESULT_PENDING: f"（{PENDING_LEDGER_LABEL}）",
        RESULT_GAPS: f"（有 {len(document['gaps'])} 项须补足验证，退出码 {EXIT_GAPS}）",
    }.get(document["result"], "")
    lines = [
        f"快线结论：{document['result']}{suffix}",
        NOT_U4_NOTICE,
        f"状态文件：{context.status_file}（sha256 {status_sha256}）",
        f"日志目录：{context.log_dir}",
        f"定向回归清单：{context.manifest_path}（sha256 {context.manifest_sha256}）",
    ]
    if document["targeted"]["supplement_required"]:
        lines.append(
            "【须补足验证】定向回归清单里有归不了类的文件，快线不能证明它们被测过；补足验证并在汇报里写明之前，不要把本次快线当作建 Plan 的依据："
        )
        lines.extend(f"  - {item}" for item in document["targeted"]["supplement_reasons"])
    if document["pending_ledger"] and document["result"] != RESULT_PENDING:
        lines.append(f"【{PENDING_LEDGER_LABEL}】同时还有冻结摘要类失败 {len(document['pending_ledger'])} 项：{', '.join(document['pending_ledger'])}")
    skipped = document["targeted"]["transitive_not_included"]
    if skipped:
        listed = "、".join(item["package"] for item in skipped[:10]) + (" 等" if len(skipped) > 10 else "")
        lines.append(
            f"【传递导入者未纳入（预算）】{len(skipped)} 个传递导入的包没有进定向回归（{listed}），由正式 U-4 全量兜底；原因见清单 go.transitive_not_included"
        )
    comparison = document["timing_comparison"]
    if comparison["full_elapsed_seconds"] is not None:
        lines.append(
            f"耗时对比：快线 {comparison['fast_elapsed_seconds']} 秒，原全量 {comparison['full_elapsed_seconds']} 秒，"
            f"节省 {comparison['saved_seconds']} 秒（定向回归线 {comparison['targeted_regression_seconds']} 秒）；"
            f"对比文件 sha256 {comparison['full_status_sha256']}"
        )
        if comparison["candidate_identity"] == "unverified":
            lines.append(f"  注意：{IDENTITY_UNVERIFIED_NOTE}")
    lines.append(fast_result_line(context, document))
    return "\n".join(lines) + "\n"


def fast_result_line(context: FastContext, document: dict[str, Any]) -> str:
    """输出末尾固定格式的一行结论，监视脚本读它（经 make 运行时退出码被统一成 2，区分不出 failed 与 passed_with_gaps）。"""

    def joined(items: Sequence[str]) -> str:
        return ",".join(items) if items else "-"

    return (
        f"{FAST_RESULT_PREFIX} result={document['result']} exit={fast_exit_code(document['result'])} "
        f"failed={joined(document['failed_functional'])} pending={joined(document['pending_ledger'])} "
        f"gaps={len(document['gaps'])} status={context.status_file}"
    )


# ---------------------------------------------------------------------------
# 入口
# ---------------------------------------------------------------------------


def run_fast(
    context: FastContext,
    *,
    lanes: Sequence[Lane] | None = None,
    stream=None,
    integration: tuple[bool, str | None] | None = None,
) -> tuple[int, dict[str, Any]]:
    """执行快线并写状态文件，返回 (退出码, 状态文档)。

    ``lanes`` 供测试注入合成检查线；``integration`` 供测试指定 integration 步骤是否执行。
    快线检查线一律串行（jobs=1）：满载并行会让计时敏感用例误判，与 full 模式同一原则。
    """

    stream = stream if stream is not None else sys.stdout.buffer
    if integration is None:
        integration = resolve_integration(os.environ.get("UPSTREAM_GATE_INTEGRATION", "auto").strip() or "auto")
    run_docker_steps, skip_reason = integration
    chosen = list(lanes) if lanes is not None else build_fast_lanes(context)
    started_at = _now()
    results, elapsed = run_lanes(
        chosen,
        jobs=1,
        repository_root=context.repository_root,
        log_dir=context.log_dir,
        stream=stream,
        run_docker_steps=run_docker_steps,
        docker_skip_reason=skip_reason,
        mode="fast",
        render=lambda results, *, jobs, elapsed: render_fast_summary(
            results, jobs=jobs, elapsed=elapsed, supplement_reasons=context.manifest["supplement_reasons"]
        ),
        progress=render_fast_progress,
        candidate_commit=context.commit,
        candidate_tree=context.tree,
    )
    document = fast_status_document(context, results, started_at=started_at, finished_at=_now(), elapsed=elapsed)
    sha = write_fast_status(context.status_file, document)
    stream.write(render_closing(context, document, sha).encode("utf-8"))
    stream.flush()
    return fast_exit_code(document["result"]), document


# ---------------------------------------------------------------------------
# 预检委托等价核验（B2）：强制比对 preflight 的 delegated 绑定与同 C/T 快线的实际执行记录
# ---------------------------------------------------------------------------

REQUIRED_EGRESS_GO_TEST_PACKAGES = (
    "./internal/officialegress/...",
    "./cmd/egressruntimedump/",
    "./cmd/egresscatalogstage/",
    "./cmd/egressprofiledump/",
    "./cmd/egressreleasegraphdump/",
    "./cmd/egressbindingdump/",
    "./cmd/egressconflictinventory/",
    "./cmd/egressseal/",
    "./cmd/egressscan/",
)
DELEGATION_TARGET_UNIT = "egress-spec:egress-spec-go-test"


def _extract_go_version(value: Any) -> str | None:
    """提取标准化 Go 版本字符串（如 go1.27.5），兼容 check_toolchain 返回的 dict 与字符串。"""

    if isinstance(value, dict):
        raw = value.get("version")
        if isinstance(raw, str) and raw.strip():
            return raw.strip()
        return None
    if isinstance(value, str) and value.strip():
        return value.strip()
    return None


def verify_preflight_delegation(
    preflight_report: dict[str, Any],
    fast_status: dict[str, Any],
    *,
    repository_root: Path | None = None,
) -> dict[str, Any]:
    """核验预检 ``official-egress-tests`` 委托到快线 ``egress-spec:egress-spec-go-test`` 的严格等价性。

    核验项（任一不满足即抛 ``UpstreamMergeError`` 阻断）：
    1. 预检报告中存在 ``id="official-egress-tests", status="delegated"`` 且携带完整绑定；
    2. 快线状态文件属于 ``FAST_STATUS_SCHEMA`` 且绑定同一 ``commit``（C）与 ``tree``（T）；
    3. 快线存在 ``egress-spec/check-egress-spec`` 步骤及其统一调度执行器 ``summary.json``；
    4. 执行器汇总里存在 ``egress-spec:egress-spec-go-test`` 单元且无未执行单元，单元未被信号终止或超时；
    5. 必须存在完整的旁路 ``sidecar.json``（严禁在 sidecar 缺失时回退裸日志），且其 ``commit``／``tree``／``truncated=False``、
       ``stdout``／``stderr`` 存在且 SHA-256 精确匹配、包集完整未过滤（包含 ``./internal/officialegress/...`` 与全部 8 个命令包）、
       有效标签／GOFLAGS／工具链 Go 版本／5 个离线环境变量与预检及快线状态三方精确等价；
    6. 额外 8 个命令包独立通过（若单元本身失败则必须经统一归因规则确认仅 ``internal/officialegress`` 冻结摘要待台账）。
    """

    from .fast_attribution import (
        EGRESS_SPEC_EXTRA_COMMAND_PACKAGES,
        classify_egress_spec_summary,
        parse_go_test_output,
        _relative_package,
    )

    checks = preflight_report.get("checks")
    if not isinstance(checks, list):
        raise UpstreamMergeError("预检报告缺少 checks 数组")
    delegated = next(
        (item for item in checks if isinstance(item, dict) and item.get("id") == "official-egress-tests"),
        None,
    )
    if delegated is None or delegated.get("status") != "delegated":
        raise UpstreamMergeError("预检报告未包含 delegated 状态的 official-egress-tests 检查项")
    if delegated.get("delegated_to") != DELEGATION_TARGET_UNIT:
        raise UpstreamMergeError(
            f"预检委托目标单元非法：{delegated.get('delegated_to')!r}，期望 {DELEGATION_TARGET_UNIT!r}"
        )

    expected_commit = delegated.get("commit")
    expected_tree = delegated.get("tree")
    if not expected_commit or not expected_tree:
        raise UpstreamMergeError("预检委托记录缺少 C/T 提交与树绑定")

    if fast_status.get("schema_version") != FAST_STATUS_SCHEMA or fast_status.get("mode") != "fast":
        raise UpstreamMergeError("快线状态文件 schema 或 mode 非法")
    fast_repo = fast_status.get("repository") or {}
    if fast_repo.get("commit") != expected_commit or fast_repo.get("tree") != expected_tree:
        raise UpstreamMergeError(
            f"快线 C/T 绑定与预检委托不一致：fast=({fast_repo.get('commit')}, {fast_repo.get('tree')}) "
            f"!= preflight=({expected_commit}, {expected_tree})"
        )

    # 核对工具链约束（Go 版本：统一使用 go env GOVERSION 格式，兼容 dict["version"] 与字符串）
    expected_constraints = delegated.get("constraints") or {}
    expected_go = _extract_go_version((expected_constraints.get("toolchain") or {}).get("go"))
    if not expected_go:
        raise UpstreamMergeError("预检委托记录缺少 Go 工具链版本约束，无法证明工具链等价")
    actual_toolchain = ((fast_status.get("environment") or {}).get("toolchain")) or {}
    actual_go = _extract_go_version(actual_toolchain.get("go"))
    if not actual_go:
        raise UpstreamMergeError("快线状态缺少实际 Go 工具链版本证据，无法证明工具链等价")
    if expected_go != actual_go:
        raise UpstreamMergeError(f"工具链 Go 版本不等价：preflight={expected_go} != fast={actual_go}")

    egress_step = next(
        (
            step
            for step in (fast_status.get("steps") or [])
            if isinstance(step, dict)
            and step.get("lane") == "egress-spec"
            and step.get("step") == "check-egress-spec"
        ),
        None,
    )
    if egress_step is None or egress_step.get("status") not in ("passed", "failed"):
        raise UpstreamMergeError("快线未实际执行 egress-spec/check-egress-spec 步骤")
    step_evidence = egress_step.get("evidence") or {}
    summary_raw = step_evidence.get("unit_summary_path")
    if not isinstance(summary_raw, str) or not summary_raw:
        # 兼容从 log_dir 推导默认执行器汇总路径
        log_dir_raw = fast_status.get("log_dir")
        if isinstance(log_dir_raw, str) and log_dir_raw:
            summary_raw = str(Path(log_dir_raw) / "egress-spec-check-egress-spec-units" / "check-egress-spec" / "summary.json")
    if not isinstance(summary_raw, str) or not Path(summary_raw).is_file():
        raise UpstreamMergeError(f"快线缺少出站规格执行器汇总文件：{summary_raw}")

    # 核对 GOFLAGS 与 5 个离线环境变量约束
    expected_goflags = expected_constraints.get("goflags", "")
    if not isinstance(expected_goflags, str):
        raise UpstreamMergeError("预检委托记录 GOFLAGS 约束非法")
    actual_goflags = step_evidence.get("goflags", "")
    if not isinstance(actual_goflags, str) or expected_goflags != actual_goflags:
        raise UpstreamMergeError(f"GOFLAGS 不等价：preflight={expected_goflags!r} != fast={actual_goflags!r}")
    expected_offline = expected_constraints.get("offline")
    if not isinstance(expected_offline, dict):
        raise UpstreamMergeError("预检委托记录缺少离线环境变量约束")
    actual_offline = step_evidence.get("offline")
    if not isinstance(actual_offline, dict):
        raise UpstreamMergeError("快线步骤缺少离线环境变量证据")
    for key in OFFLINE_GO_ENV_KEYS:
        expected_val = expected_offline.get(key)
        if not isinstance(expected_val, str) or not expected_val:
            raise UpstreamMergeError(f"预检委托记录缺少离线环境变量 {key} 约束")
        if actual_offline.get(key) != expected_val:
            raise UpstreamMergeError(
                f"离线环境变量 {key} 不等价：preflight={expected_val!r} != fast={actual_offline.get(key)!r}"
            )

    summary = expect_object(load_json(Path(summary_raw), "egress-spec summary"), "egress-spec summary")
    if summary.get("units_not_run"):
        raise UpstreamMergeError(f"出站规格执行器存在未执行单元：{summary['units_not_run']}")
    target_unit = next(
        (u for u in (summary.get("units") or []) if isinstance(u, dict) and u.get("unit_id") == DELEGATION_TARGET_UNIT),
        None,
    )
    if target_unit is None:
        raise UpstreamMergeError(f"出站规格执行器汇总缺少目标单元 {DELEGATION_TARGET_UNIT}")
    if target_unit.get("signal") or target_unit.get("timed_out"):
        raise UpstreamMergeError(f"目标单元 {DELEGATION_TARGET_UNIT} 被信号终止或超时")

    # 强制校验 sidecar（禁止在 sidecar 缺失时静默回退裸日志）。
    # 兼容两种合法布局：
    # 1) summary 单元条目显式携带 sidecar（dict/str）；
    # 2) unit_executor.py run-commands 真实布局：summary 单元条目不含 sidecar 键，
    #    实际 sidecar 位于 <log_dir>/../units/<stem>.sidecar.json，并由同目录
    #    <stem>.record.json（受 summary.record_sha256 锚定）记录 sidecar.path 与 sidecar.sha256。
    sidecar_info = target_unit.get("sidecar")
    sidecar_path: Path | None = None
    expected_sidecar_sha: str | None = None
    if isinstance(sidecar_info, dict) and isinstance(sidecar_info.get("path"), str) and sidecar_info["path"]:
        sidecar_path = Path(sidecar_info["path"])
        if isinstance(sidecar_info.get("sha256"), str) and sidecar_info["sha256"]:
            expected_sidecar_sha = sidecar_info["sha256"]
    elif isinstance(sidecar_info, str) and sidecar_info:
        sidecar_path = Path(sidecar_info)
    elif isinstance(target_unit.get("log"), str) and target_unit["log"]:
        log_path = Path(target_unit["log"])
        stem = log_path.name.removesuffix(".log")
        units_dir = log_path.parent.parent / "units"
        record_path = units_dir / f"{stem}.record.json"
        if record_path.is_symlink():
            raise UpstreamMergeError(f"目标单元 {DELEGATION_TARGET_UNIT} 的 record 文件不得为符号链接：{record_path}")
        if record_path.is_file():
            record_raw = record_path.read_bytes()
            record_obj = expect_object(load_json(record_path, "单元 record"), "单元 record")
            expected_record_sha = target_unit.get("record_sha256")
            if isinstance(expected_record_sha, str) and expected_record_sha:
                expected_sha = expect_sha256(expected_record_sha, "单元 record 摘要")
                if isinstance(record_obj.get("record_sha256"), str) and record_obj["record_sha256"]:
                    from tools.ci.unit_records import seal_ok
                    if not seal_ok(record_obj, "record_sha256") or record_obj["record_sha256"] != expected_sha:
                        raise UpstreamMergeError(f"目标单元 {DELEGATION_TARGET_UNIT} 的 record.json 摘要不匹配（疑似被篡改）")
                elif sha256_bytes(record_raw) != expected_sha:
                    raise UpstreamMergeError(f"目标单元 {DELEGATION_TARGET_UNIT} 的 record.json 摘要不匹配（疑似被篡改）")
            rec_sidecar = record_obj.get("sidecar")
            if isinstance(rec_sidecar, dict) and isinstance(rec_sidecar.get("path"), str) and rec_sidecar["path"]:
                sidecar_path = Path(rec_sidecar["path"])
                if isinstance(rec_sidecar.get("sha256"), str) and rec_sidecar["sha256"]:
                    expected_sidecar_sha = rec_sidecar["sha256"]
        if sidecar_path is None:
            candidate_sidecar = units_dir / f"{stem}.sidecar.json"
            if candidate_sidecar.exists() or candidate_sidecar.is_symlink():
                sidecar_path = candidate_sidecar
    if sidecar_path is None or sidecar_path.is_symlink() or not sidecar_path.is_file():
        raise UpstreamMergeError(f"目标单元 {DELEGATION_TARGET_UNIT} 缺少有效 sidecar 留证（禁止回退裸日志）")
    if expected_sidecar_sha is not None:
        actual_sidecar_sha = sha256_bytes(sidecar_path.read_bytes())
        if actual_sidecar_sha != expect_sha256(expected_sidecar_sha, "sidecar 摘要"):
            raise UpstreamMergeError(f"目标单元 {DELEGATION_TARGET_UNIT} 的 sidecar 文件摘要不匹配（疑似被篡改）")

    sidecar = expect_object(load_json(sidecar_path, "egress-spec-go-test sidecar"), "egress-spec-go-test sidecar")
    if sidecar.get("truncated") is not False:
        raise UpstreamMergeError("egress-spec-go-test 旁路输出被截断或缺少 truncated=false 声明")
    if sidecar.get("commit") != expected_commit or sidecar.get("tree") != expected_tree:
        raise UpstreamMergeError(
            f"egress-spec-go-test sidecar C/T 绑定不一致：sidecar=({sidecar.get('commit')}, {sidecar.get('tree')}) "
            f"!= preflight=({expected_commit}, {expected_tree})"
        )
    if sidecar.get("tags") != "default":
        raise UpstreamMergeError(f"egress-spec-go-test 构建标签不是默认标签：{sidecar.get('tags')!r}")
    if not isinstance(sidecar.get("goflags"), str) or sidecar.get("goflags") != expected_goflags:
        raise UpstreamMergeError(
            f"egress-spec-go-test 实际 GOFLAGS 不等价：{sidecar.get('goflags')!r} != {expected_goflags!r}"
        )
    sidecar_go = _extract_go_version((sidecar.get("toolchain") or {}).get("go"))
    if not sidecar_go:
        raise UpstreamMergeError("egress-spec-go-test sidecar 缺少实际 Go 工具链版本证据")
    if sidecar_go != expected_go:
        raise UpstreamMergeError(
            f"egress-spec-go-test sidecar Go 版本不等价：sidecar={sidecar_go} != preflight={expected_go}"
        )
    sidecar_offline = sidecar.get("offline")
    if not isinstance(sidecar_offline, dict):
        raise UpstreamMergeError("egress-spec-go-test sidecar 缺少离线环境变量证据")
    for key in OFFLINE_GO_ENV_KEYS:
        expected_val = expected_offline[key]
        if sidecar_offline.get(key) != expected_val:
            raise UpstreamMergeError(
                f"egress-spec-go-test sidecar 离线环境变量 {key} 不等价：sidecar={sidecar_offline.get(key)!r} != preflight={expected_val!r}"
            )
    sidecar_pkgs = sidecar.get("packages")
    if not isinstance(sidecar_pkgs, list) or not sidecar_pkgs:
        raise UpstreamMergeError("egress-spec-go-test sidecar 缺少完整 packages 列表")
    if not set(REQUIRED_EGRESS_GO_TEST_PACKAGES).issubset(set(sidecar_pkgs)):
        missing = sorted(set(REQUIRED_EGRESS_GO_TEST_PACKAGES) - set(sidecar_pkgs))
        raise UpstreamMergeError(f"egress-spec-go-test 包集被过滤，缺少：{missing}")
    sidecar_cmd = sidecar.get("command")
    if not isinstance(sidecar_cmd, list) or not sidecar_cmd:
        raise UpstreamMergeError("egress-spec-go-test sidecar 缺少 command 列表")
    if any(arg in ("-run", "-skip", "-tags") or str(arg).startswith(("-run=", "-skip=", "-tags=")) for arg in sidecar_cmd):
        raise UpstreamMergeError(f"egress-spec-go-test 命令带过滤或非默认标签参数：{sidecar_cmd}")
    sidecar_exit = sidecar.get("exit_code")
    if type(sidecar_exit) is not int:
        raise UpstreamMergeError(f"egress-spec-go-test sidecar 退出码非法：{sidecar_exit!r}")
    if bool(target_unit.get("passed")) != (sidecar_exit == 0):
        raise UpstreamMergeError(
            f"egress-spec-go-test sidecar 退出码 {sidecar_exit} 与单元状态 passed={target_unit.get('passed')!r} 矛盾"
        )

    out_parts: list[str] = []
    for stream_key in ("stdout", "stderr"):
        s_info = sidecar.get(stream_key)
        if not isinstance(s_info, dict):
            raise UpstreamMergeError(f"egress-spec-go-test sidecar 缺少完整 {stream_key} 描述")
        s_path_raw = s_info.get("path")
        if not isinstance(s_path_raw, str) or not s_path_raw:
            raise UpstreamMergeError(f"egress-spec-go-test 缺少完整 {stream_key} 文件路径")
        s_path = Path(s_path_raw)
        if s_path.is_symlink() or not s_path.is_file():
            raise UpstreamMergeError(f"egress-spec-go-test 缺少完整 {stream_key} 文件：{s_path}")
        expected_sha = expect_sha256(s_info.get("sha256"), f"egress-spec-go-test {stream_key} 摘要")
        raw_bytes = s_path.read_bytes()
        actual_sha = sha256_bytes(raw_bytes)
        if actual_sha != expected_sha:
            raise UpstreamMergeError(
                f"egress-spec-go-test {stream_key} 实际 SHA-256 与 sidecar 不一致（疑似被截断或篡改）"
            )
        recorded_bytes = s_info.get("bytes")
        if recorded_bytes is not None and (type(recorded_bytes) is not int or recorded_bytes != len(raw_bytes)):
            raise UpstreamMergeError(
                f"egress-spec-go-test {stream_key} 字节数与 sidecar 不一致：{len(raw_bytes)} != {recorded_bytes!r}"
            )
        out_parts.append(raw_bytes.decode("utf-8", errors="replace"))
    unit_text = "\n".join(out_parts)

    # 核对命令本身未被过滤（若 summary 单元带 argv）
    unit_argv = target_unit.get("argv") or []
    if any(arg in ("-run", "-skip", "-tags") or str(arg).startswith(("-run=", "-skip=", "-tags=")) for arg in unit_argv):
        raise UpstreamMergeError(f"目标单元 {DELEGATION_TARGET_UNIT} argv 含过滤或标签参数：{unit_argv}")

    from .fast_attribution import extra_command_package_passed

    segments, _ = parse_go_test_output(unit_text)
    if not segments:
        raise UpstreamMergeError(f"目标单元 {DELEGATION_TARGET_UNIT} 输出中未解析到 go test 包结果，证据不完整")
    seen_rel = {
        _relative_package(seg.package): seg.verdict
        for seg in segments
        if _relative_package(seg.package) is not None
    }
    if "internal/officialegress" not in seen_rel:
        raise UpstreamMergeError("egress-spec-go-test 输出缺少 internal/officialegress 包实跑记录")
    repo_root_for_extra = Path(fast_repo["root"]) if isinstance(fast_repo.get("root"), str) and fast_repo["root"] else None
    passed_extra = {
        _relative_package(seg.package)
        for seg in segments
        if extra_command_package_passed(seg, repo_root_for_extra)
    }
    # 额外 8 个命令包必须独立通过（含无测试文件的受审纯 CLI 包），不随移交流程豁免。
    failed_or_missing_extra = [
        pkg for pkg in EGRESS_SPEC_EXTRA_COMMAND_PACKAGES if pkg not in passed_extra
    ]
    if failed_or_missing_extra:
        raise UpstreamMergeError(
            f"快线额外 8 个命令包未全部独立通过：{failed_or_missing_extra}"
        )

    attribution_result: dict[str, Any] | None = None
    if not target_unit.get("passed"):
        recompute_root: Path | None = None
        if isinstance(fast_repo.get("root"), str) and fast_repo["root"]:
            candidate_root = Path(fast_repo["root"])
            if (candidate_root / "docs" / "egress" / "maintenance").is_dir():
                recompute_root = candidate_root
        if recompute_root is None:
            recompute_root = repository_root
        attribution = classify_egress_spec_summary(
            Path(summary_raw),
            repository_root=recompute_root,
            expected_commit=expected_commit,
            expected_tree=expected_tree,
            require_extra_packages_passed=True,
        )
        if attribution.classification != CLASS_FROZEN_PENDING:
            raise UpstreamMergeError(
                f"被委托单元 {DELEGATION_TARGET_UNIT} 失败且不能归因为待台账闭合：{attribution.reason}"
            )
        attribution_result = {
            "classification": attribution.classification,
            "reason": attribution.reason,
            "failed_tests": attribution.failed_tests,
            "recomputed_paths": attribution.recomputed_paths,
        }

    return {
        "result": "verified",
        "delegated_check_id": "official-egress-tests",
        "delegated_to": DELEGATION_TARGET_UNIT,
        "commit": expected_commit,
        "tree": expected_tree,
        "unit_passed": bool(target_unit.get("passed")),
        "extra_command_packages_passed": list(EGRESS_SPEC_EXTRA_COMMAND_PACKAGES),
        "attribution": attribution_result,
    }

