"""消费同一轮定型树 Go check 逐项验证过的范围外重构收据。"""

from __future__ import annotations

import json
import os
import subprocess
from dataclasses import dataclass
from pathlib import Path
from types import MappingProxyType
from typing import Any

from .canonical import (
    canonical_bytes,
    expect_exact_fields,
    expect_git_object,
    expect_object,
    expect_sha256,
    expect_sorted_unique_strings,
    expect_string,
    safe_relative_path,
    sha256_bytes,
    unique_object,
)
from .errors import UpstreamMergeError


BOOTSTRAP_COMMIT = "38a9929eac35a39c86de2f27de8f7a805d7dae52"
REFACTOR_REMOVALS = "backend/egressdata/upstream-refactor-removals.json"
REVIEW_SOURCE = "tools/upstream_merge/trial_retirements.py"
SCAN_PATTERN = "github.com/Wei-Shaw/sub2api/..."
BUILD_CONTEXTS = ("darwin/arm64", "linux/amd64")


@dataclass(frozen=True)
class ReviewedRetirement:
    fork_source_sha256: str
    replacement_id: str
    replacement_record_sha256: str
    receipt_sha256: str


# 本轮（Sub2API v0.2.32 正式合并）经审核的 5 个预期新增发送点精确 ID（含两对重构替代点）。
# 仅合并前 F 自身允许整组全缺；定型树 C 及 U-1 后源码 revision 相对 F 必须恰好出现这 5 个精确新增 ID，
# 整组全缺且旧点全留、部分出现、同数错 ID、替代错绑、类型回退或未分类一律阻断。
EXPECTED_ADDED_SINK_IDS: frozenset[str] = frozenset(
    {
        "github.com/Wei-Shaw/sub2api/internal/pkg/websearch.*ExaProvider.Search@backend/internal/pkg/websearch/exa.go#net_http_client_do#1",
        "github.com/Wei-Shaw/sub2api/internal/pkg/websearch.*SearchAPIProvider.Search@backend/internal/pkg/websearch/searchapi.go#net_http_client_do#1",
        "github.com/Wei-Shaw/sub2api/internal/service.*GeminiMessagesCompatService.ForwardInteractions@backend/internal/service/gemini_interactions_service.go#facade_http_upstream_do#1",
        "github.com/Wei-Shaw/sub2api/internal/service.*GeminiMessagesCompatService.forwardClaudeBodyAsOpenAI@backend/internal/service/gemini_chat_completions_compat_service.go#facade_http_upstream_do#1",
        "github.com/Wei-Shaw/sub2api/internal/service.*UpstreamBillingProbeService.fetchBilling@backend/internal/service/upstream_billing_probe.go#facade_http_upstream_do_tls#1",
    }
)

# 唯一审核入口：表必须提前随 fork 的工具闭集提交，不能从定型树、请求或报告装载。
# 收据摘要使用 canonical_bytes 对完整收据取 SHA-256；替代记录摘要只排除 line_hint。
# 收据自身的 source_blob_sha256 属于固定 bootstrap 历史源码，不是当前 fork 源码。
# 本轮 2 条经核退役点（上游 v0.2.32 范围外重构）：
#   1. forwardClaudeBodyAsChatCompletions -> forwardClaudeBodyAsOpenAI
#   2. probeLoadedAccount -> fetchBilling
REVIEWED_RETIREMENTS: MappingProxyType[str, ReviewedRetirement] = MappingProxyType(
    {
        "github.com/Wei-Shaw/sub2api/internal/service.*GeminiMessagesCompatService.forwardClaudeBodyAsChatCompletions@backend/internal/service/gemini_chat_completions_compat_service.go#facade_http_upstream_do#1": ReviewedRetirement(
            fork_source_sha256="48eeb51d359ac9cf77f0cc73fd114b3f0c50c9b98c6bcd7ffa2957e9e4372aeb",
            replacement_id="github.com/Wei-Shaw/sub2api/internal/service.*GeminiMessagesCompatService.forwardClaudeBodyAsOpenAI@backend/internal/service/gemini_chat_completions_compat_service.go#facade_http_upstream_do#1",
            replacement_record_sha256="26ce84acbc38896f80bc96d074246c21b7a7e4000d090b585cfe6f14ef0b3620",
            receipt_sha256="7629d29a7b6e888eccb1942e3d81b558c13e7422e340a3ccbbef4a23879b1037",
        ),
        "github.com/Wei-Shaw/sub2api/internal/service.*UpstreamBillingProbeService.probeLoadedAccount@backend/internal/service/upstream_billing_probe.go#facade_http_upstream_do_tls#1": ReviewedRetirement(
            fork_source_sha256="569c97f941ad419072d3756a04c35eed938619babe9a6522cdd9db2daa05f578",
            replacement_id="github.com/Wei-Shaw/sub2api/internal/service.*UpstreamBillingProbeService.fetchBilling@backend/internal/service/upstream_billing_probe.go#facade_http_upstream_do_tls#1",
            replacement_record_sha256="3810202598025090a2ee7b2120908b9d3ae8e2afb667fb0e2ab55ada99c7b344",
            receipt_sha256="a2779a0bef6dc2c09284ed11dd2f3015d1795020b7e9afd0dbd5abe07b971e41",
        ),
    }
)


def _git_bytes(root: Path, *args: str) -> bytes:
    completed = subprocess.run(
        ["git", "--no-replace-objects", "--literal-pathspecs", *args],
        cwd=root,
        env={**os.environ, "GIT_NO_LAZY_FETCH": "1", "GIT_TERMINAL_PROMPT": "0"},
        capture_output=True,
        check=False,
    )
    if completed.returncode != 0:
        raise UpstreamMergeError(f"读取固定 Git 对象失败（{args[0]}，退出码 {completed.returncode}）")
    return completed.stdout


def _commit_tree(root: Path, commit: str) -> str:
    expect_git_object(commit, "退役证据提交")
    # 不接受 tag、裸树或由 Git replace 改写的对象。
    if _git_bytes(root, "cat-file", "-t", commit) != b"commit\n":
        raise UpstreamMergeError("退役证据必须绑定固定提交")
    return expect_git_object(
        _git_bytes(root, "rev-parse", "--verify", f"{commit}^{{tree}}").decode("ascii").strip(), "退役证据树",
    )


def _regular_blob(root: Path, tree: str, path: str, *, optional: bool = False) -> bytes | None:
    path = safe_relative_path(path, "固定树文件路径")
    if any(ord(char) < 32 for char in path):
        raise UpstreamMergeError("固定树文件路径含控制字符")
    raw = _git_bytes(root, "ls-tree", "-z", "--full-tree", tree, "--", path)
    if not raw and optional:
        return None
    entry, separator, name = raw.removesuffix(b"\0").partition(b"\t")
    fields = entry.split()
    if not separator or name != path.encode("utf-8") or len(fields) != 3 or fields[:2] not in (
        [b"100644", b"blob"], [b"100755", b"blob"],
    ):
        raise UpstreamMergeError(f"固定树路径不是普通 blob：{path}")
    oid = expect_git_object(fields[2].decode("ascii"), "固定树 blob")
    return _git_bytes(root, "cat-file", "blob", oid)


def _assert_fixed_check_input(root: Path, fork_tree: str, trial_tree: str) -> None:
    fork_makefile = _regular_blob(root, fork_tree, "Makefile")
    if fork_makefile != _regular_blob(root, trial_tree, "Makefile"):
        raise UpstreamMergeError("定型树修改了 Go check 的固定 Makefile")
    assert fork_makefile is not None
    lines = fork_makefile.splitlines()
    prefix = b"EGRESS_REMOVAL_RECEIPTS := "
    assignments = [line.removeprefix(prefix) for line in lines if line.startswith(prefix)]
    expected_path = b"$(CURDIR)/" + REFACTOR_REMOVALS.encode("ascii")
    # 只识别受管 Makefile 的固定写法，不把未知目标或间接定义推断成等价命令。
    targets = [index for index, line in enumerate(lines) if line == b"egress-scanner-check:"]
    if len(assignments) == 1 and len(targets) == 1 and assignments[0].split(b",").count(expected_path) == 1:
        recipe = []
        for line in lines[targets[0] + 1:]:
            if not line.startswith(b"\t"):
                break
            recipe.append(line.strip())
        if (recipe and recipe[0] == b"@cd backend && go run ./cmd/egressscan -mode check " + b"\\"
                and recipe.count(b'-removals "$(EGRESS_REMOVAL_RECEIPTS)" ' + b"\\") == 1):
            return
    raise UpstreamMergeError("固定 Makefile 的 Go check 未明确使用 上游重构移除收据清单")


def _receipt_index(raw: bytes) -> tuple[int, dict[str, dict[str, Any]]]:
    def reject_constant(_: str) -> Any:
        raise UpstreamMergeError("上游重构移除收据包含非法 JSON 常量")

    try:
        value = json.loads(raw.decode("utf-8"), object_pairs_hook=unique_object, parse_constant=reject_constant)
        # JSON 中转义的孤立代理字符也不能进入规范摘要；不能由 Go 和 Python 各作不同解释。
        canonical_bytes(value)
    except UpstreamMergeError:
        raise
    except (UnicodeError, ValueError, RecursionError) as error:
        raise UpstreamMergeError("上游重构移除收据不是严格 UTF-8 JSON") from error
    manifest = expect_object(value, "上游重构移除收据清单")
    expect_exact_fields(manifest, {"schema_version", "bootstrap_commit", "receipts"}, "上游重构移除收据清单")
    version = manifest["schema_version"]
    if type(version) is not int or version != 3 or manifest["bootstrap_commit"] != BOOTSTRAP_COMMIT:
        raise UpstreamMergeError("上游重构移除收据 schema 或固定 bootstrap 锚点不匹配")
    receipts = manifest["receipts"]
    if not isinstance(receipts, list):
        raise UpstreamMergeError("上游重构移除收据清单缺少逐项数组")
    indexed: dict[str, dict[str, Any]] = {}
    for item in receipts:
        receipt = expect_object(item, "上游重构移除收据")
        candidate = expect_object(receipt.get("candidate"), "退役收据旧发送点")
        identity = expect_string(candidate.get("scan_candidate_id"), "退役收据旧发送点 ID")
        if identity in indexed:
            raise UpstreamMergeError(f"上游重构移除收据 ID 重复：{identity}")
        indexed[identity] = receipt
    return version, indexed


def _added_receipts(old: bytes | None, new: bytes | None) -> dict[str, dict[str, Any]]:
    if old == new:
        return {}
    if old is None or new is None:
        raise UpstreamMergeError("上游重构移除收据固定清单不能新增或删除整个文件")
    old_version, previous = _receipt_index(old)
    new_version, current = _receipt_index(new)
    # 按顺序追加，不允许删除、改写或重排历史项目。
    if (old_version != new_version or list(current)[:len(previous)] != list(previous)
            or any(canonical_bytes(current[key]) != canonical_bytes(item) for key, item in previous.items())):
        raise UpstreamMergeError("上游重构移除收据只允许追加，不得修改历史")
    return {key: item for key, item in current.items() if key not in previous}


def _check_snapshot(snapshot: dict[str, Any], commit: str, tree: str) -> None:
    if snapshot.get("source_commit") != commit or snapshot.get("source_tree") != tree:
        raise UpstreamMergeError("退役快照未绑定已检查的两棵提交树")
    if (snapshot.get("scan_pattern") != SCAN_PATTERN or snapshot.get("build_contexts") != list(BUILD_CONTEXTS)
            or snapshot.get("syntax_fallback_files", []) != [] or type(snapshot.get("packages_loaded")) is not int
            or snapshot["packages_loaded"] <= 0):
        raise UpstreamMergeError("退役快照缺少完整扫描范围或双平台矩阵，或出现类型检查回退")


def _scope_contexts(record: dict[str, Any]) -> list[str]:
    if (record.get("persona"), record.get("enforcement_state"), record.get("runtime_sink_id")) != (
        "out-of-scope", "not_applicable", "",
    ):
        raise UpstreamMergeError("退役旧点与替代点必须同为无运行时身份的范围外发送点")
    contexts = expect_sorted_unique_strings(record.get("build_contexts"), "退役发送点构建平台")
    if not set(contexts).issubset(BUILD_CONTEXTS):
        raise UpstreamMergeError("退役发送点构建平台不在固定双平台范围内")
    return contexts


def verify_trial_retirements(
    root: Path,
    fork_snapshot: dict[str, Any],
    trial_snapshot: dict[str, Any],
    before: dict[str, dict[str, Any]],
    after: dict[str, dict[str, Any]],
    check: dict[str, Any],
    *,
    enforce_expected_delta: bool = True,
) -> None:
    """只接受本次定型 Go check 覆盖的逐项新增收据；快照记录已由调用方去掉定位行号。

    当 ``enforce_expected_delta=True`` 且 ``fork_commit != trial_commit`` 且审核表非空时，
    强制校验 ``F→候选`` 恰好为审核集合（预期精确新增 ID 集合、全部审核退役点均已消失并带精确追加收据、
    无多余或错绑 ID；整组全缺且旧点全留、部分出现、同数错 ID 一律阻断）。
    """

    if check.get("outcome") != "passed" or type(check.get("exit_code")) is not int or check["exit_code"] != 0:
        raise UpstreamMergeError("定型 Go check 未通过，不能消费退役收据")
    fork_commit = expect_git_object(fork_snapshot.get("source_commit"), "退役 fork 提交")
    trial_commit = expect_git_object(trial_snapshot.get("source_commit"), "退役定型提交")
    fork_tree = _commit_tree(root, fork_commit)
    trial_tree = _commit_tree(root, trial_commit)
    if (fork_snapshot.get("source_tree") != fork_tree or trial_snapshot.get("source_tree") != trial_tree
            or check.get("source_commit") != trial_commit or check.get("source_tree") != trial_tree
            or check.get("fork_commit") != fork_commit or check.get("fork_tree") != fork_tree):
        raise UpstreamMergeError("定型 Go check 与快照未绑定同一轮 fork／定型提交树")

    # 固定目标已由 fork 闭集内的 Makefile 传给 Go check。读取两棵提交树里的同一清单，
    # 不读工作区，也不拿 Go 成功行中的总数推测具体 ID。
    receipts = _added_receipts(
        _regular_blob(root, fork_tree, REFACTOR_REMOVALS, optional=True),
        _regular_blob(root, trial_tree, REFACTOR_REMOVALS, optional=True),
    )
    removed = before.keys() - after.keys()
    added = after.keys() - before.keys()
    if receipts.keys() != removed:
        missing = "、".join(sorted(removed - receipts.keys()))
        extra = "、".join(sorted(receipts.keys() - removed))
        raise UpstreamMergeError(f"退役收据必须精确覆盖消失项：消失={missing}；多余或旧点仍在={extra}")

    # 强制核对 F→候选（C 或 U-1 后源码 revision）的精确差集：仅合并前 F 自身允许整组全缺。
    is_same_tree = fork_tree == trial_tree
    if enforce_expected_delta and not is_same_tree:
        if EXPECTED_ADDED_SINK_IDS:
            if added != EXPECTED_ADDED_SINK_IDS:
                missing_added = sorted(EXPECTED_ADDED_SINK_IDS - added)
                extra_added = sorted(added - EXPECTED_ADDED_SINK_IDS)
                raise UpstreamMergeError(
                    "F→候选新增发送点集合与本轮经审精确 ID 集合不符："
                    f"缺失={missing_added}；多余={extra_added}"
                )
        if REVIEWED_RETIREMENTS:
            expected_removed = set(REVIEWED_RETIREMENTS.keys())
            if removed != expected_removed:
                missing_ret = sorted(expected_removed - removed)
                extra_ret = sorted(removed - expected_removed)
                raise UpstreamMergeError(
                    "F→候选退役发送点集合与本轮经审集合不符（不允许整组全缺或部分退役）："
                    f"未退役/旧点仍在={missing_ret}；未登记消失={extra_ret}"
                )

    if not receipts:
        return
    _check_snapshot(fork_snapshot, fork_commit, fork_tree)
    _check_snapshot(trial_snapshot, trial_commit, trial_tree)
    unreviewed = receipts.keys() - REVIEWED_RETIREMENTS.keys()
    if unreviewed:
        raise UpstreamMergeError("存在没有 fork 预登记的退役发送点：" + "、".join(sorted(unreviewed)))
    if _regular_blob(root, fork_tree, REVIEW_SOURCE) != Path(__file__).read_bytes():
        raise UpstreamMergeError("本地退役预登记不属于本轮 fork 固定工具闭集")
    _assert_fixed_check_input(root, fork_tree, trial_tree)

    bootstrap_tree = _commit_tree(root, BOOTSTRAP_COMMIT)
    replacements: set[str] = set()
    for identity, receipt in receipts.items():
        expected = REVIEWED_RETIREMENTS[identity]
        expect_exact_fields(receipt, {
            "candidate", "kind", "source_blob_sha256", "reviewed_by", "review_ref", "rationale",
        }, "逐项范围外重构收据")
        if receipt["kind"] != "out_of_scope_refactored":
            raise UpstreamMergeError(f"退役类别不是范围外重构：{identity}")
        if sha256_bytes(canonical_bytes(receipt)) != expect_sha256(expected.receipt_sha256, "预登记收据摘要"):
            raise UpstreamMergeError(f"收据内容与 fork 预登记冲突：{identity}")
        old = before[identity]
        frozen = {key: value for key, value in receipt["candidate"].items() if key != "line_hint"}
        if canonical_bytes(old) != canonical_bytes(frozen):
            raise UpstreamMergeError(f"收据冻结记录与当前 fork 旧点不一致：{identity}")
        path = safe_relative_path(old.get("file"), "退役旧点源码")
        if not path.startswith("backend/") or not path.endswith(".go"):
            raise UpstreamMergeError(f"退役旧点不是 backend Go 源码：{identity}")
        historical = _regular_blob(root, bootstrap_tree, path)
        current = _regular_blob(root, fork_tree, path)
        assert historical is not None and current is not None
        if sha256_bytes(historical) != expect_sha256(receipt["source_blob_sha256"], "bootstrap 源码摘要"):
            raise UpstreamMergeError(f"固定 bootstrap 普通源码 blob 与收据冲突：{identity}")
        if sha256_bytes(current) != expect_sha256(expected.fork_source_sha256, "预登记 fork 源码摘要"):
            raise UpstreamMergeError(f"当前 fork 普通源码 blob 与预登记冲突：{identity}")

        replacement = expect_string(expected.replacement_id, "预登记替代发送点 ID")
        if replacement in replacements or replacement in before or replacement not in after:
            raise UpstreamMergeError(f"精确替代发送点未实际新增或被重复使用：{replacement}")
        replacements.add(replacement)
        new = after[replacement]
        if _scope_contexts(old) != _scope_contexts(new):
            raise UpstreamMergeError(f"替代发送点的平台覆盖与旧点不一致：{replacement}")
        if sha256_bytes(canonical_bytes(new)) != expect_sha256(expected.replacement_record_sha256, "预登记替代记录摘要"):
            raise UpstreamMergeError(f"替代发送点完整语义记录与预登记冲突：{replacement}")


def verify_candidate_sink_delta(
    root: Path,
    fork_commit: str,
    candidate_commit: str,
    fork_snapshot: dict[str, Any],
    candidate_snapshot: dict[str, Any],
    candidate_check: dict[str, Any],
    *,
    enforce_expected_delta: bool = True,
) -> dict[str, Any]:
    """不依赖 ``[F, U]`` 双父的 F→候选（如 U-1 后最新 SourceCandidate revision）精确差集与收据核验。

    供步骤 6 U-1 后任一 revision 触及发送路径或退役 JSON 时复用，执行与定型树预检完全一致的：
    - 两树提交/树/双平台/扫描范围/零类型回退绑定校验；
    - 同 ID 零漂移校验（仅忽略 ``line_hint``）；
    - F→最新候选 精确新增 ID 集合 + 退役收据与替代点逐项校验。
    """

    from .workflow import _verify_trial_sink_snapshots

    resolved_fork = expect_git_object(fork_commit, "fork 提交")
    resolved_candidate = expect_git_object(candidate_commit, "候选提交")
    candidate_tree = _commit_tree(root, resolved_candidate)
    fork_tree = _commit_tree(root, resolved_fork)
    bound_check = dict(candidate_check)
    bound_check.setdefault("fork_commit", resolved_fork)
    bound_check.setdefault("fork_tree", fork_tree)
    bound_check.setdefault("source_commit", resolved_candidate)
    bound_check.setdefault("source_tree", candidate_tree)

    error = _verify_trial_sink_snapshots(
        root,
        resolved_fork,
        {"commit": resolved_candidate, "tree": candidate_tree},
        fork_snapshot,
        candidate_snapshot,
        trial_check=bound_check,
        enforce_expected_delta=enforce_expected_delta,
    )
    if error is not None:
        raise UpstreamMergeError(error)

    before_ids = {item["scan_candidate_id"] for item in fork_snapshot.get("sinks", []) if isinstance(item, dict)}
    after_ids = {item["scan_candidate_id"] for item in candidate_snapshot.get("sinks", []) if isinstance(item, dict)}
    receipts = _added_receipts(
        _regular_blob(root, fork_tree, REFACTOR_REMOVALS, optional=True),
        _regular_blob(root, candidate_tree, REFACTOR_REMOVALS, optional=True),
    )
    return {
        "result": "verified",
        "fork_commit": resolved_fork,
        "fork_tree": fork_tree,
        "candidate_commit": resolved_candidate,
        "candidate_tree": candidate_tree,
        "added_sinks": sorted(after_ids - before_ids),
        "removed_sinks": sorted(before_ids - after_ids),
        "added_receipt_ids": sorted(receipts.keys()),
        "refactor_removals_sha256": sha256_bytes(
            _regular_blob(root, candidate_tree, REFACTOR_REMOVALS, optional=True) or b""
        ),
    }
