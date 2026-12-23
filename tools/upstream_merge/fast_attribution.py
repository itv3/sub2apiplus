"""试验区快线的失败归因：把“冻结摘要类”失败和功能失败分开，归因不清一律按功能失败处理。

背景：v0.2.17 试验区全量 64 分 29 秒，查出的失败里，出站规格线只有 1 条、go 测试线 47 条，全部是冻结摘要类
（试验区还没生成台账，冻结测试本来就会红），没有一条功能问题。快线不能被这类已知的待办挡住，但也绝不能
把真正的功能失败误当成“待台账闭合”放过。所以归因规则是保守的：

* 只有**全部**失败项都能证明属于冻结摘要类才记 ``frozen_digest_pending_ledger``；其余任何情况
  （其他单元失败、日志读不到或解析不了、编译失败、panic、超时、信号、失败用例不在冻结测试包里、
  用例名或失败信息不像摘要比对）一律记 ``functional``。
* 出站规格线（``make -k check-egress-spec``）只认 ``egress-spec-go-test`` 一个单元。仓库里其余子检查有的也是
  摘要比对（transition／maintenance 系列 Python 检查），但试验区真实日志里它们从未成为失败来源，没有证据
  就不放进白名单（宁可按功能失败阻断，也不放过）。需要加入时，必须在 ``EGRESS_SPEC_FROZEN_UNITS`` 里逐个写明依据。
* go test 的失败只认**显式白名单**（``frozen_test_sources.py``）：失败信息里每一条 ``<测试文件>:<行>: …``
  都必须来自白名单登记的测试源文件，且信息含该文件登记的失败信息标记。白名单只收“其失败点只是把台账登记摘要与仓库文件
  当前摘要比对”的测试（逐个读过源码，守卫用例会重新核对）。用例名、失败信息里的“漂移”“摘要”字样都不构成证据——
  ``TestClaudeProductionRejectsSharedSelectorCoordinateDrift``（selector fail-close）、``TestCodexIdentityFactsRejectConditionDrift``
  （身份条件）、``TestChangeset5CurrentFinalWireComparatorRejectsWireDrift``（真实 wire 比较）名字和信息里都带
  Drift／漂移，却是功能测试，早先的宽松规则把它们误判成了“待台账闭合”。原则：误判为冻结类必须不可能，
  冻结类被误判为功能失败可以接受（按功能阻断，人工看一眼就能放行）。

本模块只依赖标准库，由 ``gate_runner`` 在步骤结束后调用；归因只是记录，不改变步骤的通过／失败状态。
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from .canonical import sha256_bytes, sha256_file
from .errors import UpstreamMergeError
from .freeze import load_frozen_edges
from .frozen_test_sources import registered_markers

CLASS_FUNCTIONAL = "functional"
CLASS_FROZEN_PENDING = "frozen_digest_pending_ledger"
CLASSIFICATIONS = (CLASS_FUNCTIONAL, CLASS_FROZEN_PENDING)

# 冻结测试所在的包（相对模块根）。白名单里的文件只在这两个包里；其余包失败一律按功能失败处理。
MODULE_PREFIX = "github.com/Wei-Shaw/sub2api/"
FROZEN_TEST_PACKAGES = ("internal/officialegress", "internal/service")
# 出站规格线里允许记为冻结摘要类的单元（去掉 egress-spec: 前缀后的目标名）。
EGRESS_SPEC_UNIT_PREFIX = "egress-spec:"
EGRESS_SPEC_FROZEN_UNITS = ("egress-spec-go-test",)
# 出站规格线中除 internal/officialegress/... 外的 8 个命令包，必须独立通过，不得随移交流程豁免。
EGRESS_SPEC_EXTRA_COMMAND_PACKAGES = (
    "cmd/egressruntimedump",
    "cmd/egresscatalogstage",
    "cmd/egressprofiledump",
    "cmd/egressreleasegraphdump",
    "cmd/egressbindingdump",
    "cmd/egressconflictinventory",
    "cmd/egressseal",
    "cmd/egressscan",
)
# 上述 8 个命令包中本身无 *_test.go 的纯 CLI 工具包（go test 编译验证通过后输出 `? ... [no test files]`）。
EGRESS_SPEC_NO_TEST_COMMAND_PACKAGES = frozenset((
    "cmd/egressreleasegraphdump",
    "cmd/egressbindingdump",
    "cmd/egressconflictinventory",
))


def extra_command_package_passed(segment: "_Segment", repository_root: Path | None = None) -> bool:
    """判断额外命令包的 go test 段落是否独立通过（含无测试文件的纯编译 CLI 包校验）。"""

    relative = _relative_package(segment.package)
    if relative is None:
        return False
    if segment.verdict == "ok":
        return True
    if (
        segment.verdict == "?"
        and "[no test files]" in segment.rest
        and relative in EGRESS_SPEC_NO_TEST_COMMAND_PACKAGES
    ):
        if repository_root is not None:
            pkg_dir = repository_root / "backend" / relative
            if not pkg_dir.is_dir() or any(pkg_dir.glob("*_test.go")):
                return False
        return True
    return False

# 失败信息的每一条形如 ``upstream_v0180_source_transition_test.go:120: …``：取出测试源文件名与文字。
_FAIL_ENTRY_RE = re.compile(r"^(?P<file>[\w.-]+_test\.go):\d+:\s?(?P<text>.*)$")
_PACKAGE_RESULT_RE = re.compile(r"^(?P<verdict>ok|FAIL|\?)\s+(?P<package>\S+)(?P<rest>.*)$")
_TOP_LEVEL_FAIL_RE = re.compile(r"^--- FAIL: (?P<name>\S+) \(")
# 任何一条都说明失败不是“断言不相等”这类可归因的用例失败，按功能失败处理。
_CRASH_MARKER_RE = re.compile(
    r"^(?:panic: |fatal error: |SIGQUIT|panic\(|signal: |test timed out after|FAIL\s+.*\[(?:build|setup) failed\]"
    r"|# [^\s]+|.*\[build failed\]|.*\[setup failed\])",
    re.MULTILINE,
)
# 从失败信息文本中提取候选相对路径与可选 got/want 摘要，供只读冻结边复算核验。
_PATH_EQ_RE = re.compile(r"\bpath=([^\s，；,:：]+)")
_COLON_PATH_RE = re.compile(
    r"(?:不一致|漂移|transition)[：:]\s*([A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*)"
)
_GOT_SHA_RE = re.compile(r"\bgot=([0-9a-f]{64})\b")
_WANT_SHA_RE = re.compile(r"\bwant=([0-9a-f]{64})\b")
# 允许的仓库相对路径外观（含多级路径、带扩展名文件、顶层合法点文件如 .gitignore 以及 Makefile/Dockerfile，排除无意义词）。
_PLAUSIBLE_PATH_RE = re.compile(
    r"^(?:[A-Za-z0-9._-]+/)+[A-Za-z0-9._-]+$|^[A-Za-z0-9._-]+\.[A-Za-z0-9._-]+$|^\.[A-Za-z0-9_-][A-Za-z0-9._-]*$|^(?:Makefile|Dockerfile)$"
)


@dataclass
class Attribution:
    """一次归因的结论与依据；``failed_tests``、``packages`` 与 ``recomputed_paths`` 供状态文件追溯。"""

    classification: str
    reason: str
    failed_tests: list[str] = field(default_factory=list)
    packages: list[str] = field(default_factory=list)
    recomputed_paths: list[dict[str, Any]] = field(default_factory=list)
    evidence: dict[str, Any] = field(default_factory=dict)

    def as_detail(self) -> dict[str, Any]:
        detail: dict[str, Any] = {"failed_tests": self.failed_tests, "packages": self.packages}
        if self.recomputed_paths:
            detail["recomputed_paths"] = self.recomputed_paths
        if self.evidence:
            detail["evidence"] = self.evidence
        return detail


def _functional(reason: str, **kwargs: Any) -> Attribution:
    return Attribution(CLASS_FUNCTIONAL, reason, **kwargs)


def _extract_candidate_path(text: str) -> str | None:
    """从冻结失败信息中提取候选仓库相对路径（用于只读复算）；提不出返回 None。"""

    match = _PATH_EQ_RE.search(text)
    if match is not None:
        candidate = match.group(1).strip()
        if _PLAUSIBLE_PATH_RE.fullmatch(candidate):
            return candidate
    match = _COLON_PATH_RE.search(text)
    if match is not None:
        candidate = match.group(1).strip()
        if _PLAUSIBLE_PATH_RE.fullmatch(candidate):
            return candidate
    return None


def _recompute_frozen_drift(
    repository_root: Path,
    entries_with_paths: list[tuple[str, str, str, str | None, str | None]],
) -> tuple[list[dict[str, Any]], str | None]:
    """复用 ``freeze.load_frozen_edges`` 逐项复算候选路径的登记前序摘要、当前摘要与来源收据。

    任何一条记录无法精确复算为“已登记冻结路径的普通内容漂移”（例如路径不在冻结台账中、文件缺失、
    文件摘要与已登记摘要完全相同说明不是普通漂移、或日志里声明的 got 与候选实际摘要不一致），
    一律返回阻断理由。
    """

    try:
        _edges, registered, receipts = load_frozen_edges(repository_root)
    except (OSError, UpstreamMergeError) as error:
        return [], f"无法加载冻结边台账进行逐项复算：{error}"

    recomputed: list[dict[str, Any]] = []
    seen: set[tuple[str, str]] = set()
    for test_name, source, text, got_sha, want_sha in entries_with_paths:
        rel_path = _extract_candidate_path(text)
        if rel_path is None:
            return [], (
                f"失败用例 {test_name}（{source}）未给出可逐项复算的精确冻结路径，"
                "无法证明属于纯普通摘要漂移"
            )
        if rel_path not in registered:
            return [], f"失败用例 {test_name} 提及路径 {rel_path} 不在冻结台账已登记路径集合中"
        target = repository_root / Path(*rel_path.split("/"))
        if target.is_symlink() or not target.is_file():
            return [], f"失败用例 {test_name} 提及的冻结路径在候选中不存在或非常规文件：{rel_path}"
        current_sha = sha256_file(target)
        prior_digests = sorted(registered[rel_path])
        if got_sha is not None and got_sha != current_sha:
            return [], (
                f"失败用例 {test_name} 报告的 {rel_path} 摘要 got={got_sha[:12]} "
                f"与候选实际摘要 {current_sha[:12]} 不一致（疑似错绑或陈旧日志）"
            )
        if want_sha is not None and want_sha not in registered[rel_path]:
            return [], (
                f"失败用例 {test_name} 报告的 {rel_path} 期望摘要 want={want_sha[:12]} "
                "不在冻结台账已登记摘要集合中"
            )
        if current_sha in registered[rel_path]:
            return [], (
                f"失败用例 {test_name} 提及路径 {rel_path} 的当前摘要 {current_sha[:12]} "
                "已在冻结台账登记集合中，失败原因不是普通文件漂移（疑似提交错绑或结构/合同错误）"
            )
        source_receipts = sorted(receipts.get(rel_path, set()))
        if not source_receipts:
            return [], f"冻结路径 {rel_path} 缺少来源收据，无法证明普通漂移归属"
        key = (test_name, rel_path)
        if key not in seen:
            seen.add(key)
            recomputed.append(
                {
                    "test": test_name,
                    "source": source,
                    "path": rel_path,
                    "registered_prior_sha256s": prior_digests,
                    "current_sha256": current_sha,
                    "source_receipts": source_receipts,
                }
            )
    return recomputed, None


def _validate_evidence_envelope(evidence: dict[str, Any] | None) -> str | None:
    """校验传入的执行留证：不能截断、不能缺真实退出码、不能有信号或超时、不能有错绑字段。"""

    if evidence is None:
        return None
    if evidence.get("truncated") is True:
        return "测试输出已被截断，无法证明无混合功能失败"
    if evidence.get("signal") or evidence.get("timed_out"):
        return "底层进程被信号终止或超时，禁止按待台账闭合放行"
    real_exit = evidence.get("underlying_exit_code")
    if real_exit is not None:
        if type(real_exit) is not int or real_exit == 0:
            return f"底层真实退出码异常（{real_exit!r}），与失败结论矛盾"
    expected_commit = evidence.get("expected_commit")
    actual_commit = evidence.get("commit")
    if expected_commit and actual_commit and expected_commit != actual_commit:
        return f"证据提交绑定不一致：{actual_commit[:12]} != {expected_commit[:12]}"
    expected_tree = evidence.get("expected_tree")
    actual_tree = evidence.get("tree")
    if expected_tree and actual_tree and expected_tree != actual_tree:
        return f"证据树绑定不一致：{actual_tree[:12]} != {expected_tree[:12]}"
    return None


@dataclass
class _Segment:
    package: str
    verdict: str
    rest: str
    lines: list[str]
    failures: list[tuple[str, list[str]]] = field(default_factory=list)


def _split_failures(lines: list[str]) -> list[tuple[str, list[str]]]:
    """一个包的输出里，顶层 ``--- FAIL:`` 用例及紧随其后的缩进信息行。

    go test 把用例自己的输出缩进 4 格接在 ``--- FAIL`` 行之后；子测试的 ``--- FAIL`` 行本身也缩进，不算顶层。
    被测代码直接写到标准错误的日志不缩进，会截断信息行——这时信息行为空或不足，下游按功能失败处理。
    """

    failures: list[tuple[str, list[str]]] = []
    index = 0
    while index < len(lines):
        match = _TOP_LEVEL_FAIL_RE.match(lines[index])
        index += 1
        if match is None:
            continue
        message: list[str] = []
        while index < len(lines) and lines[index][:1] in (" ", "\t"):
            message.append(lines[index].strip())
            index += 1
        failures.append((match.group("name"), message))
    return failures


def parse_go_test_output(text: str) -> tuple[list[_Segment], list[str]]:
    """把 ``go test`` 的多包输出切成“每包一段”，返回 (各包段落, 最后一个包结果行之后的残余行)。

    ``go test`` 对多个包按包缓冲输出，一个包的全部输出连续出现、以 ``ok／FAIL／?  <包>`` 结果行收尾，
    所以结果行之前累积的行就是该包的输出。
    """

    segments: list[_Segment] = []
    buffer: list[str] = []
    for line in text.splitlines():
        match = _PACKAGE_RESULT_RE.match(line)
        # “FAIL”单独成行是汇总行；带包名的才是包结果行。
        if match is not None and match.group("package") not in ("", "FAIL"):
            segment = _Segment(match.group("package"), match.group("verdict"), match.group("rest").strip(), buffer)
            segment.failures = _split_failures(buffer)
            segments.append(segment)
            buffer = []
        else:
            buffer.append(line)
    return segments, buffer


def _relative_package(package: str) -> str | None:
    if package.startswith(MODULE_PREFIX):
        return package[len(MODULE_PREFIX) :]
    return None


def _message_entries(message: list[str]) -> list[tuple[str, str]]:
    """把一个失败用例的信息行拆成 (测试文件名, 文字) 条目；没有 ``文件:行:`` 前缀的行并入上一条。"""

    entries: list[tuple[str, str]] = []
    for line in message:
        match = _FAIL_ENTRY_RE.match(line)
        if match is not None:
            entries.append((match.group("file"), match.group("text")))
        elif entries:
            file, text = entries[-1]
            entries[-1] = (file, f"{text} {line}")
    return entries


def _whitelisted_failure(message: list[str], package: str) -> str | None:
    """失败用例的全部信息条目都命中白名单时返回 None；否则返回未命中的说明（用于归因理由）。"""

    entries = _message_entries(message)
    if not entries:
        return "失败信息里没有 ``<测试文件>:<行>:`` 条目，看不出失败点在哪个测试文件"
    for file, text in entries:
        source = f"{package}/{file}"
        markers = registered_markers(source)
        if not markers:
            return f"失败点所在的测试文件 {source} 不在冻结摘要类白名单里：{text[:100] or '（无信息）'}"
        if not any(marker in text for marker in markers):
            return f"{source} 的失败信息不是它登记的摘要比对信息：{text[:100] or '（无信息）'}"
    return None


def classify_go_test_output(
    text: str,
    *,
    repository_root: Path | None = None,
    evidence: dict[str, Any] | None = None,
    require_extra_packages_passed: tuple[str, ...] = (),
) -> Attribution:
    """对一段 go test 输出做保守归因：全部失败命中白名单且（传入仓库根时）全部可逐项复算冻结边才记 pending。

    * ``repository_root``：给出时强制复用 ``freeze.load_frozen_edges`` 逐项复算候选路径、已登记前序摘要、
      候选当前摘要与来源收据；任何一项不能复算为普通内容漂移即判 functional 阻断。
    * ``evidence``：底层执行留证（完整 stdout/stderr 摘要、真实退出码、截断标志、C/T 绑定等），
      出现截断、信号、超时、错绑或退出码矛盾一律阻断。
    * ``require_extra_packages_passed``：要求输出中这些包必须独立出现 ``ok`` 结果行（如出站规格线的额外 8 个命令包）。
    """

    envelope_problem = _validate_evidence_envelope(evidence)
    if envelope_problem is not None:
        return _functional(envelope_problem, evidence=dict(evidence or {}))
    if not text.strip():
        return _functional("go test 输出为空，无法归因", evidence=dict(evidence or {}))
    segments, leftover = parse_go_test_output(text)
    failing = [segment for segment in segments if segment.verdict == "FAIL"]
    if not failing:
        return _functional(
            "没有从 go test 输出里解析出失败的包（输出不完整或不是 go test 的格式）",
            evidence=dict(evidence or {}),
        )
    if _CRASH_MARKER_RE.search("\n".join(leftover)):
        return _functional(
            "go test 输出的包结果行之外出现 panic、信号、超时或编译错误迹象",
            evidence=dict(evidence or {}),
        )
    # 若要求额外命令包独立通过，必须逐包在 ok 段落（或无测试文件的受审纯 CLI 包 ? [no test files]）里核实，不能缺失、跳过或失败。
    if require_extra_packages_passed:
        passed_rel = {
            _relative_package(seg.package)
            for seg in segments
            if extra_command_package_passed(seg, repository_root)
        }
        missing_extra = [pkg for pkg in require_extra_packages_passed if pkg not in passed_rel]
        if missing_extra:
            return _functional(
                f"额外必需命令包未独立通过：{', '.join(missing_extra)}",
                evidence=dict(evidence or {}),
            )

    failed_tests: list[str] = []
    packages: list[str] = []
    entries_for_recompute: list[tuple[str, str, str, str | None, str | None]] = []
    for segment in failing:
        relative = _relative_package(segment.package)
        packages.append(relative or segment.package)
        if "[build failed]" in segment.rest or "[setup failed]" in segment.rest:
            return _functional(f"包 {segment.package} 编译或装配失败", packages=packages, evidence=dict(evidence or {}))
        if _CRASH_MARKER_RE.search("\n".join(segment.lines)):
            return _functional(
                f"包 {segment.package} 的输出里有 panic、信号、超时或编译错误迹象",
                packages=packages,
                evidence=dict(evidence or {}),
            )
        if relative not in FROZEN_TEST_PACKAGES:
            return _functional(
                f"包 {segment.package} 不在冻结测试所在的包 {list(FROZEN_TEST_PACKAGES)} 里",
                packages=packages,
                evidence=dict(evidence or {}),
            )
        if not segment.failures:
            return _functional(
                f"包 {segment.package} 失败，但没有解析出顶层失败用例",
                packages=packages,
                evidence=dict(evidence or {}),
            )
        for name, message in segment.failures:
            problem = _whitelisted_failure(message, relative)
            if problem is not None:
                return _functional(
                    f"失败用例 {name}：{problem}",
                    failed_tests=failed_tests + [name],
                    packages=packages,
                    evidence=dict(evidence or {}),
                )
            failed_tests.append(name)
            for file_name, entry_text in _message_entries(message):
                got_match = _GOT_SHA_RE.search(entry_text)
                want_match = _WANT_SHA_RE.search(entry_text)
                entries_for_recompute.append(
                    (
                        name,
                        f"{relative}/{file_name}",
                        entry_text,
                        got_match.group(1) if got_match else None,
                        want_match.group(1) if want_match else None,
                    )
                )

    recomputed: list[dict[str, Any]] = []
    if repository_root is not None:
        recomputed, recompute_error = _recompute_frozen_drift(repository_root, entries_for_recompute)
        if recompute_error is not None:
            return _functional(
                recompute_error,
                failed_tests=failed_tests,
                packages=packages,
                evidence=dict(evidence or {}),
            )

    return Attribution(
        CLASS_FROZEN_PENDING,
        f"{len(failed_tests)} 个失败用例全部命中冻结摘要类白名单（待台账闭合）：包 {', '.join(packages)}",
        failed_tests=failed_tests,
        packages=packages,
        recomputed_paths=recomputed,
        evidence=dict(evidence or {}),
    )


def _read_egress_unit_evidence(unit: dict[str, Any]) -> tuple[str, dict[str, Any], str | None]:
    """读取出站规格单元的完整输出与底层旁路留证（stdout/stderr/真实退出码/截断状态）。"""

    evidence: dict[str, Any] = {
        "unit_id": unit.get("unit_id"),
        "wrapper_exit_code": unit.get("exit_code"),
        "signal": unit.get("signal"),
        "timed_out": unit.get("timed_out"),
        "log": unit.get("log"),
        "truncated": False,
    }
    sidecar_raw = unit.get("sidecar")
    sidecar_path: Path | None = None
    if isinstance(sidecar_raw, dict) and isinstance(sidecar_raw.get("path"), str):
        sidecar_path = Path(sidecar_raw["path"])
    elif isinstance(sidecar_raw, str) and sidecar_raw:
        sidecar_path = Path(sidecar_raw)
    elif isinstance(unit.get("log"), str) and unit["log"]:
        log_path = Path(unit["log"])
        candidate = log_path.parent.parent / "units" / (log_path.name.removesuffix(".log") + ".sidecar.json")
        if candidate.is_file():
            sidecar_path = candidate

    if sidecar_path is not None and sidecar_path.is_file():
        try:
            payload = json.loads(sidecar_path.read_text(encoding="utf-8"))
        except (OSError, ValueError) as error:
            return "", evidence, f"单元 {unit.get('unit_id')} 的旁路留证不可读（{error}）"
        if not isinstance(payload, dict):
            return "", evidence, f"单元 {unit.get('unit_id')} 的旁路留证格式非法"
        evidence["sidecar_path"] = str(sidecar_path)
        evidence["underlying_exit_code"] = payload.get("exit_code")
        evidence["command"] = payload.get("command")
        evidence["packages"] = payload.get("packages")
        evidence["tags"] = payload.get("tags")
        evidence["goflags"] = payload.get("goflags")
        evidence["toolchain"] = payload.get("toolchain")
        evidence["offline"] = payload.get("offline")
        evidence["commit"] = payload.get("commit")
        evidence["tree"] = payload.get("tree")
        evidence["truncated"] = bool(payload.get("truncated", False))
        stdout_info = payload.get("stdout") or {}
        stderr_info = payload.get("stderr") or {}
        parts: list[str] = []
        for stream_name, info in (("stdout", stdout_info), ("stderr", stderr_info)):
            if not isinstance(info, dict) or not isinstance(info.get("path"), str):
                return "", evidence, f"单元 {unit.get('unit_id')} 的旁路留证缺少完整 {stream_name} 路径"
            stream_path = Path(info["path"])
            try:
                raw_bytes = stream_path.read_bytes()
            except OSError as error:
                return "", evidence, f"单元 {unit.get('unit_id')} 的 {stream_name} 文件不可读（{error}）"
            expected_sha = info.get("sha256")
            actual_sha = sha256_bytes(raw_bytes)
            if expected_sha and actual_sha != expected_sha:
                return "", evidence, f"单元 {unit.get('unit_id')} 的 {stream_name} 摘要不一致（疑似被截断或篡改）"
            evidence[f"{stream_name}_path"] = str(stream_path)
            evidence[f"{stream_name}_sha256"] = actual_sha
            evidence[f"{stream_name}_bytes"] = len(raw_bytes)
            parts.append(raw_bytes.decode("utf-8", errors="replace"))
        return "\n".join(parts), evidence, None

    try:
        log_path = Path(unit["log"])
        raw = log_path.read_bytes()
    except (OSError, KeyError, TypeError) as error:
        return "", evidence, f"单元 {unit.get('unit_id')} 的日志不可读（{error}）"
    evidence["log_sha256"] = sha256_bytes(raw)
    evidence["log_bytes"] = len(raw)
    return raw.decode("utf-8", errors="replace"), evidence, None


def classify_egress_spec_summary(
    summary_path: Path,
    *,
    repository_root: Path | None = None,
    expected_commit: str | None = None,
    expected_tree: str | None = None,
    require_extra_packages_passed: bool = False,
) -> Attribution:
    """出站规格线（统一调度执行器汇总 ``summary.json``）的归因：只认 ``egress-spec-go-test`` 一个单元。"""

    try:
        summary = json.loads(summary_path.read_text(encoding="utf-8"))
        units = summary["units"]
        failed = [unit for unit in units if not unit["passed"]]
    except (OSError, ValueError, KeyError, TypeError) as error:
        return _functional(f"统一调度执行器汇总不可读：{summary_path}（{error}）")
    if not failed:
        return _functional("步骤失败，但执行器汇总里没有失败单元（执行器自身或 make 在启动单元之前失败）")
    if summary.get("units_not_run"):
        return _functional(f"执行器汇总里有未执行的单元：{summary['units_not_run'][:5]}，检查没有完整跑完")
    names: list[str] = []
    for unit in failed:
        unit_id = str(unit.get("unit_id", ""))
        name = unit_id[len(EGRESS_SPEC_UNIT_PREFIX) :] if unit_id.startswith(EGRESS_SPEC_UNIT_PREFIX) else unit_id
        names.append(name)
    others = [name for name in names if name not in EGRESS_SPEC_FROZEN_UNITS]
    if others:
        return _functional(f"失败单元里有不属于冻结摘要类白名单 {list(EGRESS_SPEC_FROZEN_UNITS)} 的：{others}", packages=names)
    combined: list[str] = []
    collected_evidence: dict[str, Any] = {}
    for unit in failed:
        if unit.get("signal") or unit.get("timed_out"):
            return _functional(f"单元 {unit.get('unit_id')} 被信号终止或超时", packages=names)
        text, unit_evidence, read_error = _read_egress_unit_evidence(unit)
        if read_error is not None:
            return _functional(read_error, packages=names, evidence=unit_evidence)
        if expected_commit:
            unit_evidence["expected_commit"] = expected_commit
        if expected_tree:
            unit_evidence["expected_tree"] = expected_tree
        collected_evidence = unit_evidence
        combined.append(text)
    result = classify_go_test_output(
        "\n".join(combined),
        repository_root=repository_root,
        evidence=collected_evidence,
        require_extra_packages_passed=EGRESS_SPEC_EXTRA_COMMAND_PACKAGES if require_extra_packages_passed else (),
    )
    result.packages = result.packages or names
    return result
