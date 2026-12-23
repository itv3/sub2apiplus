"""试验区快线的失败归因：冻结摘要类只认显式白名单，其余（含名字或信息里带“漂移”的功能测试）一律功能失败。

夹具 ``data/v0217_trial_frozen_go_test.txt`` 是 v0.2.17 试验区全量门禁（gate-r2）go test 默认标签组日志的原文截取：
officialegress 包、service 包共 46 个冻结摘要类失败用例及其失败信息，不含改写。
守卫用例（``WhitelistAuditTest``）逐个重新核对白名单里每一项仍然满足登记依据，源码变了、条目陈旧就失败。
"""

from __future__ import annotations

import json
import re
import tempfile
import unittest
from pathlib import Path

from tools.upstream_merge.fast_attribution import (
    CLASS_FROZEN_PENDING,
    CLASS_FUNCTIONAL,
    classify_egress_spec_summary,
    classify_go_test_output,
    parse_go_test_output,
)
from tools.upstream_merge.frozen_test_sources import (
    COMPOUND_HELPER_EVIDENCE,
    FROZEN_COMPOUND_SOURCES,
    FROZEN_SPECIAL_SOURCES,
    FROZEN_TEST_SOURCES,
    registered_markers,
)

SOURCE_ROOT = Path(__file__).resolve().parents[3]
BACKEND = SOURCE_ROOT / "backend"
FIXTURE = Path(__file__).resolve().parent / "data" / "v0217_trial_frozen_go_test.txt"
PACKAGE = "github.com/Wei-Shaw/sub2api/"

# 守卫用例用的审计判据，与 frozen_test_sources 模块说明里的登记依据一致。
AUDIT_WINDOW = 40
READ_RE = re.compile(r"os\.ReadFile\(|readFile\(|readCompatibilityClosureSource\(|RepoPath\(")
DIGEST_RE = re.compile(r"Digest\(|sha256|SHA256|sha256Hex\(")
WANT_RE = re.compile(r"ToSHA256|CurrentSHA256|expected")


def go_failure(package: str, test: str, file: str, message: str, line: int = 100) -> str:
    """一个包的 go test 输出：一个失败用例，失败信息首行带 ``文件:行:`` 前缀，以包结果行收尾。"""

    return (
        f"--- FAIL: {test} (0.00s)\n"
        f"    {file}:{line}: {message}\n"
        "FAIL\n"
        f"FAIL\t{PACKAGE}{package}\t0.500s\n"
    )


def frozen_block(package: str = "internal/officialegress") -> str:
    """白名单里确有登记的一条真实失败：officialegress 的 v0.2.3 台账测试。"""

    return go_failure(
        package,
        "TestUpstreamV023SourceTransitionIsFrozen",
        "upstream_v023_source_transition_test.go",
        "上游 v0.2.3 源码 transition 当前摘要不一致：README_CN.md",
        263,
    )


class RealTrialLogTest(unittest.TestCase):
    def setUp(self) -> None:
        self.text = FIXTURE.read_text(encoding="utf-8")

    def failures(self) -> dict[str, list[str]]:
        segments, _leftover = parse_go_test_output(self.text)
        return {
            segment.package.removeprefix(PACKAGE): [name for name, _message in segment.failures]
            for segment in segments
            if segment.verdict == "FAIL"
        }

    def filtered_without_tightened_ambiguous(self) -> str:
        """剔除已收紧移出白名单的 5 条歧义用例（4 条 v4 提交绑定不一致 + 1 条裸 invalid argument），
        验证其余 41 条纯摘要比对失败仍全部命中白名单。"""

        removed_tests = {
            "TestUpstreamMergeFrameworkV4SuccessorIsFrozen",
            "TestUpstreamMergeFrameworkV4SuccessorRejectsMutation",
            "TestUpstreamMergeFrameworkV4SuccessorServiceIsFrozen",
            "TestUpstreamMergeFrameworkV4SuccessorServiceRejectsMutation",
            "TestUpstreamV0180SourceTransitionIsFrozen",
        }
        out: list[str] = []
        skip = False
        for line in self.text.splitlines():
            if line.startswith("--- FAIL: "):
                name = line.split()[2]
                skip = name in removed_tests
                if skip:
                    continue
            elif skip:
                if line[:1] in (" ", "\t"):
                    continue
                skip = False
            out.append(line)
        return "\n".join(out) + "\n"

    def test_fixture_has_the_real_frozen_failures_of_both_packages(self) -> None:
        failed = self.failures()
        self.assertEqual(set(failed), {"internal/officialegress", "internal/service"})
        self.assertEqual(sum(len(names) for names in failed.values()), 46)

    def test_tightened_whitelist_blocks_ambiguous_v4_and_invalid_argument_in_v0217_fixture(self) -> None:
        # 收紧后，v0.2.17 历史日志里含歧义的 v4 提交绑定不一致与裸 invalid argument 必须阻断（判 functional）。
        result = classify_go_test_output(self.text)
        self.assertEqual(result.classification, CLASS_FUNCTIONAL)
        self.assertIn("TestUpstreamMergeFrameworkV4SuccessorIsFrozen", result.reason)
        # 剔除这 5 条歧义用例（其中 2 个同名 TestUpstreamV0180SourceTransitionIsFrozen 分别位于两包，共 6 条）后，
        # 其余 40 条纯摘要比对用例全部归因 pending_ledger。
        clean = classify_go_test_output(self.filtered_without_tightened_ambiguous())
        self.assertEqual(clean.classification, CLASS_FROZEN_PENDING, clean.reason)
        self.assertEqual(len(clean.failed_tests), 40)
        self.assertEqual(sorted(set(clean.packages)), ["internal/officialegress", "internal/service"])

    def test_the_three_remaining_claude_compound_entries_stay_covered(self) -> None:
        result = classify_go_test_output(self.filtered_without_tightened_ambiguous())
        self.assertEqual(result.classification, CLASS_FROZEN_PENDING, result.reason)
        for name in (
            "TestClaudeOfficialClientOnlyTransitionIsFrozen",
            "TestClaudeOfflineCIStabilizationTransitionIsFrozen",
            "TestClaudeOfflineReleaseRepairTransitionIsFrozen",
        ):
            self.assertIn(name, result.failed_tests)

    def test_without_the_compound_entries_exactly_those_failures_become_functional(self) -> None:
        from tools.upstream_merge import fast_attribution, frozen_test_sources

        original = (dict(frozen_test_sources.FROZEN_COMPOUND_SOURCES), dict(frozen_test_sources.FROZEN_SPECIAL_SOURCES))
        try:
            frozen_test_sources.FROZEN_COMPOUND_SOURCES.clear()
            frozen_test_sources.FROZEN_SPECIAL_SOURCES.clear()
            segments, _ = parse_go_test_output(self.text)
            vague = []
            for segment in segments:
                if segment.verdict != "FAIL":
                    continue
                relative = segment.package.removeprefix(PACKAGE)
                for name, message in segment.failures:
                    if fast_attribution._whitelisted_failure(message, relative) is not None:
                        vague.append(name)
        finally:
            frozen_test_sources.FROZEN_COMPOUND_SOURCES.update(original[0])
            frozen_test_sources.FROZEN_SPECIAL_SOURCES.update(original[1])
        self.assertEqual(len(vague), 8)
        self.assertEqual(sum(name.startswith("TestUpstreamMergeFrameworkV4Successor") for name in vague), 4)

    def test_one_extra_functional_failure_turns_the_whole_step_functional(self) -> None:
        base = self.filtered_without_tightened_ambiguous()
        mixed = base.replace(
            "FAIL\tgithub.com/Wei-Shaw/sub2api/internal/officialegress",
            "--- FAIL: TestSomethingElseBreaks (0.00s)\n    other_test.go:9: expected 1, got 2\n"
            "FAIL\tgithub.com/Wei-Shaw/sub2api/internal/officialegress",
            1,
        )
        result = classify_go_test_output(mixed)
        self.assertEqual(result.classification, CLASS_FUNCTIONAL)
        self.assertIn("TestSomethingElseBreaks", result.reason)

    def test_a_failure_in_another_package_makes_the_step_functional(self) -> None:
        base = self.filtered_without_tightened_ambiguous()
        result = classify_go_test_output(base + frozen_block("internal/handler"))
        self.assertEqual(result.classification, CLASS_FUNCTIONAL)
        self.assertIn("internal/handler", result.reason)


class MisclassificationTest(unittest.TestCase):
    """验收发现的四个误判反例：名字或信息里带“漂移”“Frozen”，实际是功能测试，必须判功能失败。"""

    def assert_functional(self, package: str, test: str, file: str, message: str) -> None:
        result = classify_go_test_output(go_failure(package, test, file, message))
        self.assertEqual(result.classification, CLASS_FUNCTIONAL, result.reason)
        self.assertIn(test, result.reason)

    def test_selector_fail_close_test_with_drift_in_name_and_message(self) -> None:
        self.assert_functional(
            "internal/officialegress",
            "TestClaudeProductionRejectsSharedSelectorCoordinateDrift",
            "claude_release_catalog_test.go",
            "共享 selector 漂移未 fail-close：<nil>",
        )

    def test_codex_identity_condition_drift_test(self) -> None:
        self.assert_functional(
            "internal/officialegress",
            "TestCodexIdentityFactsRejectConditionDrift",
            "executor_invocation_test.go",
            "SessionID 与 session_id_present 条件漂移未被拒绝",
        )

    def test_real_wire_comparator_test_whose_source_file_reads_the_ledger_tree(self) -> None:
        self.assert_functional(
            "internal/service",
            "TestChangeset5CurrentFinalWireComparatorRejectsWireDrift",
            "official_egress_changeset5_final_wire_test.go",
            "跨平台 current final-wire 比较器未拒绝真实 wire 字段漂移",
        )

    def test_final_wire_frozen_test_failing_with_a_bare_low_level_error(self) -> None:
        for message in ("invalid argument", "变更集 6 post final-wire 三件套摘要漂移"):
            with self.subTest(message=message):
                self.assert_functional(
                    "internal/service",
                    "TestChangeset6PostFinalWireIsFrozenAndMatchesChangeset5",
                    "official_egress_changeset6_final_wire_test.go",
                    message,
                )

    def test_frozen_sounding_name_and_digest_wording_are_no_evidence_in_an_unregistered_file(self) -> None:
        self.assert_functional(
            "internal/service", "TestSomethingIsFrozen", "billing_service_test.go", "某某 transition 当前摘要不一致：a.go"
        )

    def test_functional_tests_named_retirement_or_transition_are_functional(self) -> None:
        self.assert_functional(
            "internal/service", "TestGPT55RetirementCatalogs", "openai_model_retirement_test.go", "expected catalog to hide the model"
        )
        self.assert_functional(
            "internal/service", "TestCanTransitionBatchImageJob", "batch_image_test.go", "unexpected transition"
        )


class FrozenRuleTest(unittest.TestCase):
    def test_registered_file_and_marker_is_pending(self) -> None:
        result = classify_go_test_output(frozen_block())
        self.assertEqual(result.classification, CLASS_FROZEN_PENDING)
        self.assertEqual(result.failed_tests, ["TestUpstreamV023SourceTransitionIsFrozen"])

    def test_images_retirement_source_digest_drift_is_pending(self) -> None:
        text = go_failure(
            "internal/officialegress",
            "TestImagesDeadCodeRetirementReceiptIsComplete",
            "catalog_retirements_test.go",
            "Images dead-code 退休源码摘要漂移: path=backend/internal/service/openai_images.go got=a want=b",
        )
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FROZEN_PENDING)

    def test_images_retirement_receipt_catalog_and_other_references_stay_functional(self) -> None:
        for message in (
            "Images dead-code 退休收据漂移: got=a want=b",
            "Images dead-code 退休闭环非法: missing catalog binding",
            "Images dead-code 退休引用摘要漂移: path=backend/internal/officialegress/catalogdata/maintenance-removal-receipts.json got=a want=b",
        ):
            with self.subTest(message=message):
                text = go_failure(
                    "internal/officialegress",
                    "TestImagesDeadCodeRetirementReceiptIsComplete",
                    "catalog_retirements_test.go",
                    message,
                )
                self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)

    def test_test_name_is_irrelevant_only_the_registered_source_and_marker_count(self) -> None:
        text = go_failure(
            "internal/officialegress", "TestAnythingAtAll", "upstream_v023_source_transition_test.go",
            "上游 v0.2.3 源码 transition 当前摘要不一致：x",
        )
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FROZEN_PENDING)

    def test_registered_file_with_another_message_is_functional(self) -> None:
        # 同一个冻结测试文件里的变异测试：校验器错误地接受变异，信息不是摘要比对。
        text = go_failure(
            "internal/officialegress", "TestUpstreamV023SourceTransitionRejectsMutation",
            "upstream_v023_source_transition_test.go", "变异后的上游 v0.2.3 源码 transition 被错误接受",
        )
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)

    def test_marker_from_another_file_or_another_package_does_not_transfer(self) -> None:
        message = "上游 v0.2.3 源码 transition 当前摘要不一致：x"
        # 同文件名但包不同的另一个登记文件有自己的标记集合；这里换成未登记的文件名
        text = go_failure("internal/officialegress", "TestX", "some_other_test.go", message)
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)
        text = go_failure("internal/handler", "TestX", "upstream_v023_source_transition_test.go", message)
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)

    def test_every_message_entry_must_be_registered_not_just_the_first(self) -> None:
        text = (
            "--- FAIL: TestUpstreamV023SourceTransitionIsFrozen (0.00s)\n"
            "    upstream_v023_source_transition_test.go:263: 上游 v0.2.3 源码 transition 当前摘要不一致：README_CN.md\n"
            "    helper_test.go:12: expected 3 got 2\n"
            "FAIL\n"
            f"FAIL\t{PACKAGE}internal/officialegress\t0.5s\n"
        )
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)

    def test_message_without_a_source_file_prefix_is_functional(self) -> None:
        text = (
            "--- FAIL: TestUpstreamV023SourceTransitionIsFrozen (0.00s)\n"
            "    上游 v0.2.3 源码 transition 当前摘要不一致：README_CN.md\n"
            "FAIL\n"
            f"FAIL\t{PACKAGE}internal/officialegress\t0.5s\n"
        )
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)

    def test_continuation_lines_join_the_entry_they_follow(self) -> None:
        text = (
            "--- FAIL: TestUpstreamV023SourceTransitionIsFrozen (0.00s)\n"
            "    upstream_v023_source_transition_test.go:263: 上游 v0.2.3 源码 transition 当前摘要不一致：\n"
            "        README_CN.md\n"
            "FAIL\n"
            f"FAIL\t{PACKAGE}internal/officialegress\t0.5s\n"
        )
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FROZEN_PENDING)

    def test_crash_signs_make_the_step_functional(self) -> None:
        for extra in (
            "panic: runtime error: index out of range [3] with length 3\n",
            "fatal error: all goroutines are asleep - deadlock!\n",
            "signal: killed\n",
            "test timed out after 10m0s\n",
            "# github.com/Wei-Shaw/sub2api/internal/service\ninternal/service/x.go:12:3: undefined: foo\n",
        ):
            with self.subTest(extra=extra.splitlines()[0]):
                self.assertEqual(classify_go_test_output(extra + frozen_block()).classification, CLASS_FUNCTIONAL)

    def test_build_and_setup_failures_are_functional(self) -> None:
        for suffix in ("[build failed]", "[setup failed]"):
            with self.subTest(suffix=suffix):
                text = f"FAIL\t{PACKAGE}internal/officialegress {suffix}\n"
                self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)

    def test_failed_package_without_failed_test_lines_is_functional(self) -> None:
        text = f"some output\nFAIL\nFAIL\t{PACKAGE}internal/service\t1.0s\n"
        self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)

    def test_empty_unparsable_or_passing_output_is_functional(self) -> None:
        for text in ("", "   \n", "not go test output\n", f"ok  \t{PACKAGE}internal/service\t1.0s\n"):
            with self.subTest(text=text[:20]):
                self.assertEqual(classify_go_test_output(text).classification, CLASS_FUNCTIONAL)

    def test_subtest_failures_do_not_count_as_top_level_names(self) -> None:
        text = (
            "--- FAIL: TestUpstreamV023SourceTransitionIsFrozen (0.00s)\n"
            "    upstream_v023_source_transition_test.go:263: 上游 v0.2.3 源码 transition 当前摘要不一致：x\n"
            "    --- FAIL: TestUpstreamV023SourceTransitionIsFrozen/sub (0.00s)\n"
            "FAIL\n"
            f"FAIL\t{PACKAGE}internal/officialegress\t0.5s\n"
        )
        result = classify_go_test_output(text)
        self.assertEqual(result.classification, CLASS_FROZEN_PENDING)
        self.assertEqual(result.failed_tests, ["TestUpstreamV023SourceTransitionIsFrozen"])


class WhitelistAuditTest(unittest.TestCase):
    """白名单的登记依据逐项重新核对：陈旧或不再满足依据的条目让这里失败。"""

    def source_lines(self, source: str) -> list[str]:
        path = BACKEND / source
        self.assertTrue(path.is_file(), f"白名单里的测试源文件不存在：{source}")
        return path.read_text(encoding="utf-8", errors="replace").splitlines()

    def literal_sites(self, lines: list[str], marker: str) -> list[int]:
        """标记出现在字符串字面量里的行号（0 起）。"""

        sites = [
            index
            for index, line in enumerate(lines)
            if marker in line and re.search(r'"[^"]*' + re.escape(marker), line) and "name:" not in line and "mutate" not in line
        ]
        return sites

    def test_registry_shape(self) -> None:
        for source in [*FROZEN_TEST_SOURCES, *FROZEN_COMPOUND_SOURCES, *FROZEN_SPECIAL_SOURCES]:
            self.assertRegex(source, r"^internal/(officialegress|service)/[a-z0-9_]+_test\.go$", source)
        for markers in FROZEN_TEST_SOURCES.values():
            self.assertTrue(markers and all(marker.strip() for marker in markers))
        self.assertGreaterEqual(len(FROZEN_TEST_SOURCES), 80)

    def test_every_direct_entry_still_is_a_read_digest_compare_site(self) -> None:
        checked = 0
        for source, markers in FROZEN_TEST_SOURCES.items():
            lines = self.source_lines(source)
            for marker in markers:
                sites = self.literal_sites(lines, marker)
                self.assertTrue(sites, f"{source} 里找不到标记：{marker}")
                for site in sites:
                    context = "\n".join(lines[max(0, site - AUDIT_WINDOW) : site + 1])
                    after = "\n".join(lines[site : site + 5])
                    with self.subTest(source=source, marker=marker, line=site + 1):
                        self.assertRegex(context, READ_RE, "失败点前文没有读仓库文件")
                        self.assertRegex(context, DIGEST_RE, "失败点前文没有算摘要")
                        self.assertIn("!=", context, "失败点前文没有 != 比较")
                        if "path=%s got=%s want=%s" in "\n".join(lines[max(0, site - 1) : site + 2]) or "got=%s want=%s" in after:
                            self.assertRegex(after, WANT_RE, "got/want 信息里的 want 不是台账登记摘要")
                    checked += 1
        self.assertGreaterEqual(checked, 150)

    def test_compound_entries_call_a_digest_matching_helper_right_before_the_message(self) -> None:
        for source, entries in FROZEN_COMPOUND_SOURCES.items():
            package_dir = BACKEND / Path(source).parent
            package_text = {path: path.read_text(encoding="utf-8", errors="replace") for path in package_dir.glob("*_test.go")}
            lines = self.source_lines(source)
            for marker, helper in entries:
                with self.subTest(source=source, marker=marker):
                    sites = self.literal_sites(lines, marker)
                    self.assertTrue(sites, f"{source} 里找不到标记：{marker}")
                    for site in sites:
                        nearby = "\n".join(lines[max(0, site - 14) : site + 1])
                        self.assertIn(f"{helper}(", nearby, "失败点前文没有调用做摘要比对的函数")
                    defining = [text for text in package_text.values() if f"func {helper}(" in text]
                    self.assertEqual(len(defining), 1, f"{helper} 的定义应恰有一处")
                    for fragment in COMPOUND_HELPER_EVIDENCE[helper]:
                        self.assertIn(fragment, defining[0], f"{helper} 所在源文件缺少 {fragment}")
        self.assertEqual(
            set(COMPOUND_HELPER_EVIDENCE), {helper for entries in FROZEN_COMPOUND_SOURCES.values() for _marker, helper in entries}
        )

    def test_v4_ambiguous_commit_binding_and_invalid_argument_are_excluded(self) -> None:
        # B1 收紧规则：移除歧义过宽的 v4 混合提交绑定标记与裸 invalid argument 特例，仅保留纯摘要不匹配标记。
        self.assertEqual(FROZEN_SPECIAL_SOURCES, {})
        for pkg in ("internal/officialegress", "internal/service"):
            src = f"{pkg}/upstream_merge_framework_v4_successor_test.go"
            markers = registered_markers(src)
            self.assertIn("上游合并框架 v0.2.3 successor 当前摘要不一致：", markers)
            self.assertNotIn("上游合并框架 v0.2.3 successor 通用 transition 提交绑定不一致", markers)
        self.assertNotIn("invalid argument", registered_markers("internal/service/upstream_v0180_source_transition_test.go"))

    def test_registered_markers_combine_all_three_registries(self) -> None:
        source = "internal/officialegress/claude_official_client_only_transition_test.go"
        self.assertIn("Claude official-client-only transition 条目非法", registered_markers(source))
        self.assertEqual(registered_markers("internal/service/billing_service_test.go"), ())
        self.assertEqual(
            registered_markers("internal/officialegress/upstream_v0180_source_transition_test.go"),
            ("上游 v0.1.180 source transition 当前摘要不一致：",),
        )

    def test_known_functional_tests_are_not_registered(self) -> None:
        # 四个误判反例所在的文件，以及名字带 Retirement／Transition 的功能测试所在的文件，一律不在白名单里
        for source in (
            "internal/officialegress/claude_release_catalog_test.go",
            "internal/officialegress/executor_invocation_test.go",
            "internal/service/official_egress_changeset5_final_wire_test.go",
            "internal/service/official_egress_changeset6_final_wire_test.go",
            "internal/service/openai_model_retirement_test.go",
            "internal/service/batch_image_test.go",
        ):
            self.assertEqual(registered_markers(source), (), source)


class EgressSpecSummaryTest(unittest.TestCase):
    """出站规格线：只认 egress-spec-go-test 单元，且日志里的失败全是冻结摘要类。"""

    def setUp(self) -> None:
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)

    def unit(self, name: str, *, passed: bool, log: str | None = None, **extra) -> dict:
        path = self.root / f"{name.replace(':', '_')}.log"
        if log is not None:
            path.write_text(log, encoding="utf-8")
        return {"unit_id": f"egress-spec:{name}", "passed": passed, "exit_code": 0 if passed else 2, "log": str(path), **extra}

    def write_summary(self, units: list[dict], **extra) -> Path:
        path = self.root / "summary.json"
        path.write_text(json.dumps({"units": units, "diagnostic": [], **extra}), encoding="utf-8")
        return path

    def frozen_log(self) -> str:
        return frozen_block("internal/officialegress")

    def test_only_go_test_unit_failed_with_frozen_log_is_pending(self) -> None:
        summary = self.write_summary(
            [self.unit("egress-spec-go-vet", passed=True), self.unit("egress-spec-go-test", passed=False, log=self.frozen_log())]
        )
        result = classify_egress_spec_summary(summary)
        self.assertEqual(result.classification, CLASS_FROZEN_PENDING, result.reason)

    def test_go_test_unit_failing_with_a_misclassification_prone_test_is_functional(self) -> None:
        log = go_failure(
            "internal/officialegress",
            "TestClaudeProductionRejectsSharedSelectorCoordinateDrift",
            "claude_release_catalog_test.go",
            "共享 selector 漂移未 fail-close：<nil>",
        )
        summary = self.write_summary([self.unit("egress-spec-go-test", passed=False, log=log)])
        self.assertEqual(classify_egress_spec_summary(summary).classification, CLASS_FUNCTIONAL)

    def test_another_failed_unit_makes_it_functional(self) -> None:
        summary = self.write_summary(
            [
                self.unit("egress-spec-go-test", passed=False, log=self.frozen_log()),
                self.unit("egress-spec-gofmt", passed=False, log="gofmt: bad file\n"),
            ]
        )
        result = classify_egress_spec_summary(summary)
        self.assertEqual(result.classification, CLASS_FUNCTIONAL)
        self.assertIn("egress-spec-gofmt", result.reason)

    def test_python_transition_unit_is_not_whitelisted(self) -> None:
        # 摘要比对类的 Python 子检查没有真实日志证据，宁可按功能失败阻断，不放进白名单。
        summary = self.write_summary([self.unit("egress-spec-maintenance-transition", passed=False, log="FAIL: x\n")])
        self.assertEqual(classify_egress_spec_summary(summary).classification, CLASS_FUNCTIONAL)

    def test_unreadable_missing_or_malformed_inputs_are_functional(self) -> None:
        self.assertEqual(classify_egress_spec_summary(self.root / "absent.json").classification, CLASS_FUNCTIONAL)
        broken = self.root / "broken.json"
        broken.write_text("{not json", encoding="utf-8")
        self.assertEqual(classify_egress_spec_summary(broken).classification, CLASS_FUNCTIONAL)
        shapeless = self.root / "shapeless.json"
        shapeless.write_text(json.dumps({"units": [{"unit_id": 1}]}), encoding="utf-8")
        self.assertEqual(classify_egress_spec_summary(shapeless).classification, CLASS_FUNCTIONAL)

    def test_unreadable_unit_log_is_functional(self) -> None:
        summary = self.write_summary([self.unit("egress-spec-go-test", passed=False)])  # 日志文件根本没写
        result = classify_egress_spec_summary(summary)
        self.assertEqual(result.classification, CLASS_FUNCTIONAL)
        self.assertIn("日志不可读", result.reason)

    def test_no_failed_unit_in_summary_is_functional(self) -> None:
        summary = self.write_summary([self.unit("egress-spec-go-test", passed=True)])
        self.assertEqual(classify_egress_spec_summary(summary).classification, CLASS_FUNCTIONAL)

    def test_units_that_never_ran_make_it_functional(self) -> None:
        summary = self.write_summary(
            [self.unit("egress-spec-go-test", passed=False, log=self.frozen_log())], units_not_run=["egress-spec-go-build"]
        )
        result = classify_egress_spec_summary(summary)
        self.assertEqual(result.classification, CLASS_FUNCTIONAL)
        self.assertIn("未执行", result.reason)

    def test_signal_or_timeout_on_the_go_test_unit_is_functional(self) -> None:
        for extra in ({"signal": 9}, {"timed_out": True}):
            with self.subTest(extra=extra):
                summary = self.write_summary(
                    [self.unit("egress-spec-go-test", passed=False, log=self.frozen_log(), **extra)]
                )
                self.assertEqual(classify_egress_spec_summary(summary).classification, CLASS_FUNCTIONAL)

    def test_real_v0217_summary_shape_with_diagnostic_rerun_is_pending(self) -> None:
        # 试验区真实形状：49 个单元 48 个通过，唯一失败的是 egress-spec-go-test，另有一条诊断重跑记录。
        units = [self.unit(f"egress-spec-check-{index}", passed=True) for index in range(48)]
        units.append(self.unit("egress-spec-go-test", passed=False, log=self.frozen_log()))
        summary = self.write_summary(
            units, status="failed", failed_units=["egress-spec:egress-spec-go-test"], units_not_run=[],
            diagnostic=[{"unit_id": "egress-spec:egress-spec-go-test", "kind": "diagnostic", "passed": False}],
        )
        self.assertEqual(classify_egress_spec_summary(summary).classification, CLASS_FROZEN_PENDING)


class RecomputeAndEvidenceAttributionTest(unittest.TestCase):
    """B1 统一归因与完整留证测试：只读冻结边复算、截断、缺证、错绑、混合失败与额外 8 包。"""

    def setUp(self) -> None:
        import subprocess
        from tools.upstream_merge.canonical import sha256_bytes

        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.repo = Path(tmp.name) / "repo"
        self.repo.mkdir()
        subprocess.run(["git", "init", "-q", "-b", "main"], cwd=self.repo, check=True)
        self.target = self.repo / "README_CN.md"
        self.prior_content = b"prior readme\n"
        self.prior_sha = sha256_bytes(self.prior_content)
        self.drifted_content = b"drifted readme\n"
        self.drifted_sha = sha256_bytes(self.drifted_content)
        self.target.write_bytes(self.drifted_content)
        maint = self.repo / "docs" / "egress" / "maintenance"
        maint.mkdir(parents=True)
        receipt = {
            "schema_version": "official-egress-upstream-source-transition/v3",
            "entries": [
                {
                    "path": "README_CN.md",
                    "from_sha256": "0" * 64,
                    "to_sha256": self.prior_sha,
                    "reason": "登记 README_CN.md 冻结摘要",
                }
            ],
        }
        (maint / "synthetic-source-transition.json").write_text(json.dumps(receipt), encoding="utf-8")

    def test_recompute_succeeds_for_exact_registered_ordinary_drift(self) -> None:
        text = go_failure(
            "internal/officialegress",
            "TestUpstreamV023SourceTransitionIsFrozen",
            "upstream_v023_source_transition_test.go",
            f"上游 v0.2.3 源码 transition 当前摘要不一致：README_CN.md got={self.drifted_sha} want={self.prior_sha}",
            263,
        )
        result = classify_go_test_output(
            text,
            repository_root=self.repo,
            evidence={
                "truncated": False,
                "underlying_exit_code": 1,
                "commit": "a" * 40,
                "expected_commit": "a" * 40,
                "tree": "b" * 40,
                "expected_tree": "b" * 40,
            },
        )
        self.assertEqual(result.classification, CLASS_FROZEN_PENDING, result.reason)
        self.assertEqual(len(result.recomputed_paths), 1)
        item = result.recomputed_paths[0]
        self.assertEqual(item["path"], "README_CN.md")
        self.assertEqual(item["current_sha256"], self.drifted_sha)
        self.assertIn(self.prior_sha, item["registered_prior_sha256s"])
        self.assertEqual(item["source_receipts"], ["docs/egress/maintenance/synthetic-source-transition.json"])

    def test_recompute_blocks_when_file_has_not_drifted_from_registered_digest(self) -> None:
        # 候选摘要仍在冻结台账登记集合中 -> 失败不是普通文件漂移（疑似提交错绑或结构错误）-> 必须阻断。
        self.target.write_bytes(self.prior_content)
        text = go_failure(
            "internal/officialegress",
            "TestUpstreamV023SourceTransitionIsFrozen",
            "upstream_v023_source_transition_test.go",
            "上游 v0.2.3 源码 transition 当前摘要不一致：README_CN.md",
            263,
        )
        result = classify_go_test_output(text, repository_root=self.repo)
        self.assertEqual(result.classification, CLASS_FUNCTIONAL)
        self.assertIn("已在冻结台账登记集合中", result.reason)

    def test_recompute_blocks_unregistered_path_or_mismatched_got_sha(self) -> None:
        unreg = go_failure(
            "internal/officialegress",
            "TestUpstreamV023SourceTransitionIsFrozen",
            "upstream_v023_source_transition_test.go",
            "上游 v0.2.3 源码 transition 当前摘要不一致：unknown.go",
            263,
        )
        self.assertEqual(classify_go_test_output(unreg, repository_root=self.repo).classification, CLASS_FUNCTIONAL)
        bad_got = go_failure(
            "internal/officialegress",
            "TestUpstreamV023SourceTransitionIsFrozen",
            "upstream_v023_source_transition_test.go",
            f"上游 v0.2.3 源码 transition 当前摘要不一致：README_CN.md got={'f'*64} want={self.prior_sha}",
            263,
        )
        res = classify_go_test_output(bad_got, repository_root=self.repo)
        self.assertEqual(res.classification, CLASS_FUNCTIONAL)
        self.assertIn("与候选实际摘要", res.reason)

    def test_truncated_wrong_commit_and_mixed_exit_code_are_blocked(self) -> None:
        text = frozen_block()
        for label, evidence, reason in (
            ("截断", {"truncated": True, "underlying_exit_code": 1}, "截断"),
            ("提交错绑", {"commit": "a" * 40, "expected_commit": "b" * 40}, "提交绑定不一致"),
            ("树错绑", {"tree": "a" * 40, "expected_tree": "b" * 40}, "树绑定不一致"),
            ("退出码矛盾", {"underlying_exit_code": 0}, "底层真实退出码异常"),
        ):
            with self.subTest(label=label):
                res = classify_go_test_output(text, repository_root=self.repo, evidence=evidence)
                self.assertEqual(res.classification, CLASS_FUNCTIONAL)
                self.assertIn(reason, res.reason)

    def test_egress_spec_sidecar_verification_and_tampering_detection(self) -> None:
        from tools.upstream_merge.canonical import sha256_bytes

        out_path = self.repo / "egress.stdout.log"
        err_path = self.repo / "egress.stderr.log"
        log_text = frozen_block()
        out_path.write_text(log_text, encoding="utf-8")
        err_path.write_text("", encoding="utf-8")
        sidecar_path = self.repo / "egress.sidecar.json"
        sidecar = {
            "exit_code": 1,
            "truncated": False,
            "commit": "c" * 40,
            "tree": "d" * 40,
            "stdout": {"path": str(out_path), "sha256": sha256_bytes(log_text.encode("utf-8")), "bytes": len(log_text.encode("utf-8"))},
            "stderr": {"path": str(err_path), "sha256": sha256_bytes(b""), "bytes": 0},
        }
        sidecar_path.write_text(json.dumps(sidecar), encoding="utf-8")
        summary_path = self.repo / "summary.json"
        summary_path.write_text(
            json.dumps({
                "units": [
                    {
                        "unit_id": "egress-spec:egress-spec-go-test",
                        "passed": False,
                        "exit_code": 2,
                        "log": str(out_path),
                        "sidecar": {"path": str(sidecar_path)},
                    }
                ],
                "units_not_run": [],
                "diagnostic": [],
            }),
            encoding="utf-8",
        )
        ok_res = classify_egress_spec_summary(
            summary_path, repository_root=self.repo, expected_commit="c" * 40, expected_tree="d" * 40
        )
        self.assertEqual(ok_res.classification, CLASS_FROZEN_PENDING, ok_res.reason)
        # 篡改 stdout 导致摘要不匹配 -> 必须阻断
        out_path.write_text(log_text + "tampered\n", encoding="utf-8")
        bad_res = classify_egress_spec_summary(
            summary_path, repository_root=self.repo, expected_commit="c" * 40, expected_tree="d" * 40
        )
        self.assertEqual(bad_res.classification, CLASS_FUNCTIONAL)
        self.assertIn("摘要不一致", bad_res.reason)

    def test_dotfile_v4_downstream_and_compatibility_v2_recompute_and_reject_non_drift(self) -> None:
        from tools.upstream_merge.canonical import sha256_bytes

        # 追加 .gitignore 与两条后端文件到合成冻结台账，验证 B1 联调缺口全闭合。
        gitignore = self.repo / ".gitignore"
        gi_prior = b"*.tmp\n"
        gi_prior_sha = sha256_bytes(gi_prior)
        gi_drifted = b"*.tmp\n.env\n"
        gi_drifted_sha = sha256_bytes(gi_drifted)
        gitignore.write_bytes(gi_drifted)

        compat_file = self.repo / "backend/internal/service/compat_sample_test.go"
        compat_file.parent.mkdir(parents=True, exist_ok=True)
        compat_prior_sha = sha256_bytes(b"package service // old\n")
        compat_drifted = b"package service // new\n"
        compat_drifted_sha = sha256_bytes(compat_drifted)
        compat_file.write_bytes(compat_drifted)

        maint = self.repo / "docs" / "egress" / "maintenance"
        receipt_path = maint / "synthetic-source-transition.json"
        doc = json.loads(receipt_path.read_text(encoding="utf-8"))
        doc["entries"].extend([
            {"path": ".gitignore", "from_sha256": "0" * 64, "to_sha256": gi_prior_sha, "reason": "登记 .gitignore"},
            {
                "path": "backend/internal/service/compat_sample_test.go",
                "from_sha256": "0" * 64,
                "to_sha256": compat_prior_sha,
                "reason": "登记 compat_sample_test.go",
            },
        ])
        receipt_path.write_text(json.dumps(doc), encoding="utf-8")

        # 1. .gitignore 漂移 -> 精确提取路径并复算为 pending
        gi_out = go_failure(
            "internal/officialegress",
            "TestUpstreamV023SourceTransitionIsFrozen",
            "upstream_v023_source_transition_test.go",
            f"上游 v0.2.3 源码 transition 当前摘要不一致：.gitignore got={gi_drifted_sha} want={gi_prior_sha}",
            263,
        )
        gi_res = classify_go_test_output(gi_out, repository_root=self.repo)
        self.assertEqual(gi_res.classification, CLASS_FROZEN_PENDING, gi_res.reason)
        self.assertEqual(gi_res.recomputed_paths[0]["path"], ".gitignore")

        # 2. 两包 v4 下层摘要漂移（纯漂移，非提交绑定不一致）-> 复算为 pending
        for pkg in ("internal/officialegress", "internal/service"):
            v4_out = go_failure(
                pkg,
                "TestUpstreamMergeFrameworkV4SuccessorIsFrozen",
                "upstream_merge_framework_v4_successor_test.go",
                "上游合并框架 v0.2.3 successor 通用 transition 当前摘要漂移：上游 v0.2.3 源码 transition 当前摘要不一致：.gitignore",
                232,
            )
            v4_res = classify_go_test_output(v4_out, repository_root=self.repo)
            self.assertEqual(v4_res.classification, CLASS_FROZEN_PENDING, v4_res.reason)
            self.assertEqual(v4_res.recomputed_paths[0]["path"], ".gitignore")

        # 3. compatibility v2 源码漂移 -> 复算为 pending
        compat_out = go_failure(
            "internal/service",
            "TestCompatibilityCodeRetirementClosureIsComplete",
            "compatibility_code_retirement_closure_test.go",
            f"多 Persona 控制层 v2 测试源码漂移：path=backend/internal/service/compat_sample_test.go got={compat_drifted_sha} want={compat_prior_sha}",
            491,
        )
        compat_res = classify_go_test_output(compat_out, repository_root=self.repo)
        self.assertEqual(compat_res.classification, CLASS_FROZEN_PENDING, compat_res.reason)
        self.assertEqual(compat_res.recomputed_paths[0]["path"], "backend/internal/service/compat_sample_test.go")

        # 4. 反例：v4 真实提交绑定不一致、下层读取/解析失败、变异失败、未登记路径仍 100% 判 functional
        for label, pkg, file_name, message in (
            ("v4提交绑定错", "internal/officialegress", "upstream_merge_framework_v4_successor_test.go", "上游合并框架 v0.2.3 successor 通用 transition 提交绑定不一致"),
            ("v4下层解析错", "internal/service", "upstream_merge_framework_v4_successor_test.go", "上游合并框架 v0.2.3 successor 通用 transition 读取或解析失败：unexpected EOF"),
            ("v4变异测试失败", "internal/officialegress", "upstream_merge_framework_v4_successor_test.go", "期望命中精确的提交绑定不一致错误，实际=<nil>"),
            ("未登记点文件", "internal/officialegress", "upstream_v023_source_transition_test.go", "上游 v0.2.3 源码 transition 当前摘要不一致：.env.local"),
        ):
            with self.subTest(label=label):
                out = go_failure(pkg, "TestNegativeCase", file_name, message, 200)
                self.assertEqual(classify_go_test_output(out, repository_root=self.repo).classification, CLASS_FUNCTIONAL)

    def test_egress_spec_summary_blocks_when_required_extra_command_package_is_missing(self) -> None:
        # B1 反例：开启 require_extra_packages_passed=True 时，若额外 8 个命令包缺少任意 1 包必须阻断（functional）。
        log_path = self.repo / "egress-missing-extra.log"
        # 仅含 internal/officialegress 冻结失败，缺少 8 个 cmd/egress* 包的 ok 行
        log_path.write_text(frozen_block("internal/officialegress"), encoding="utf-8")
        summary_path = self.repo / "summary-missing-extra.json"
        summary_path.write_text(
            json.dumps({
                "units": [
                    {
                        "unit_id": "egress-spec:egress-spec-go-test",
                        "passed": False,
                        "exit_code": 2,
                        "log": str(log_path),
                    }
                ],
                "units_not_run": [],
                "diagnostic": [],
            }),
            encoding="utf-8",
        )
        res = classify_egress_spec_summary(
            summary_path,
            repository_root=self.repo,
            require_extra_packages_passed=True,
        )
        self.assertEqual(res.classification, CLASS_FUNCTIONAL)
        self.assertIn("额外必需命令包未独立通过", res.reason)


if __name__ == "__main__":
    unittest.main()
