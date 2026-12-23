"""预检定型树的真实双父、字节边界与扫描报告测试；不连网。"""

from __future__ import annotations

import json
import subprocess
from pathlib import Path
from unittest import mock

from tools.upstream_merge import workflow
from tools.upstream_merge.errors import UpstreamMergeError
from tools.upstream_merge.preflight_report import parse_scanner_check_output, scanner_coverage, trial_scanner_coverage
from tools.upstream_merge.tests.test_covered_tags import CoveredTagsFixture, git


class TrialPreflightTest(CoveredTagsFixture):
    def setUp(self) -> None:
        super().setUp()
        self.work = self.root.parent / "work"
        self.work.mkdir()
        self.write("tools/upstream_merge/check.py", "# 受管工具\n")
        for name in ("tools/check_ledger_completeness.py", "tools/upstream_merge_plan.schema.json",
                     "tools/upstream_merge_request.schema.json", "tools/upstream_merge_artifacts.schema.json"):
            self.write(name, "受管文件\n")
        self.write("protected.txt", "必须原样保留\n")
        # 使用真实 Make 命令。夹具只用文件有无模拟扫描输出，不把它当作 Go 发送面的验证。
        self.write("Makefile", '''egress-scanner-check:
\t@if test -e added-sink; then printf '  [新增] synthetic@backend/demo.go#test#1\\n'; exit 1; fi
\t@printf '✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0\\n'
''')
        git(self.root, "add", ".")
        git(self.root, "commit", "-qm", "准备受保护对象和工具")
        self.fork = git(self.root, "rev-parse", "HEAD")
        self.upstream_commit = self.tags["v1.0.1"]
        git(self.root, "checkout", "-q", "--detach", self.upstream_commit)
        self.write("added-sink", "synthetic\n")
        git(self.root, "add", ".")
        git(self.root, "commit", "-qm", "上游新增发送点")
        self.upstream_commit = git(self.root, "rev-parse", "HEAD")
        git(self.root, "tag", "-f", "v1.0.1", self.upstream_commit)
        self.tags["v1.0.1"] = self.upstream_commit
        git(self.root, "checkout", "-q", "main")

    def write(self, path: str, text: str) -> None:
        file = self.root / path
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(text, encoding="utf-8")

    def merge_tree(self, *, keep_sink: bool, replacement: str | None = None) -> str:
        git(self.root, "checkout", "-q", "--detach", self.fork)
        git(self.root, "merge", "--no-commit", "--no-ff", self.upstream_commit)
        if not keep_sink:
            (self.root / "added-sink").unlink()
            git(self.root, "add", "-u", "--", "added-sink")
        if replacement:
            self.write(replacement, "不应进入定型复扫的变化\n")
            git(self.root, "add", replacement)
        git(self.root, "commit", "-qm", "定型试验树")
        commit = git(self.root, "rev-parse", "HEAD")
        git(self.root, "checkout", "-q", "main")
        return commit

    def scan(self, commit: str):
        return workflow._preflight_trial_sink_scan(
            self.root.resolve(), self.fork, self.upstream_commit, commit, ["protected.txt"], self.work, {},
        )

    def test_actual_tree_omitting_call_only_clears_its_own_findings(self) -> None:
        baseline = workflow._preflight_upstream_sink_scan(
            self.root.resolve(), self.fork, self.upstream_commit, self.work, {},
        )
        raw = scanner_coverage(baseline, {"status": "deferred"})
        self.assertEqual(raw["status"], "blocked")
        for keep in (False, True):
            with self.subTest(keep=keep):
                commit = self.merge_tree(keep_sink=keep)
                binding, scan = self.scan(commit)
                report = trial_scanner_coverage(raw, binding, scan, None)
                self.assertEqual(report["status"], "blocked" if keep else "passed")
                self.assertEqual(report["upstream_diagnostic"]["unregistered_added_count"], 1)
                self.assertEqual(report["unregistered_added_count"], int(keep))
                self.assertEqual(report["trial"], {"commit": commit, "tree": git(self.root, "rev-parse", f"{commit}^{{tree}}")})
                self.assertEqual(git(self.root, "status", "--porcelain"), "")
                self.assertEqual(git(self.root, "worktree", "list", "--porcelain").count("worktree "), 1)

    def test_rejects_plain_tree_wrong_parent_order_and_byte_drift(self) -> None:
        tree = git(self.root, "rev-parse", "HEAD^{tree}")
        reversed_parents = git(self.root, "commit-tree", tree, "-p", self.upstream_commit, "-p", self.fork, "-m", "错序")
        for obj, reason in ((tree, "必须是提交"), (self.fork, "两个父提交"), (reversed_parents, "两个父提交"),
                            (self.merge_tree(keep_sink=False, replacement="protected.txt"), "受保护路径"),
                            (self.merge_tree(keep_sink=False, replacement="tools/upstream_merge/check.py"), "工具")):
            with self.subTest(obj=obj), self.assertRaisesRegex(UpstreamMergeError, reason):
                self.scan(obj)
        self.assertEqual(git(self.root, "worktree", "list", "--porcelain").count("worktree "), 1)

    def test_scan_error_classification_and_fallback_remain_blocking(self) -> None:
        filtered = parse_scanner_check_output("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0", "", 0)
        cases = (
            ("", "make 无法运行", False),
            ("  [变更] [基线元数据] syntax_fallback_files: \"\" → \"linux:demo.go\"", "", False),
            ("", "1 条分类结果不完整：\n  - synthetic：字段错误", False),
            ("", "1 条 sink 未匹配任何分类规则：\n  - synthetic", False),
            ("", "make 无法运行", True),
        )
        for stdout, stderr, original_fails in cases:
            with self.subTest(stdout=stdout, stderr=stderr, original_fails=original_fails):
                scan = parse_scanner_check_output(stdout, stderr, 1)
                raw = scanner_coverage(scan if original_fails else filtered, {})
                report = trial_scanner_coverage(raw, {"commit": "a", "tree": "b"}, filtered if original_fails else scan, None)
                self.assertIn(report["status"], {"blocked", "failed"})

    def test_dirty_mainline_cannot_supply_same_modified_tool(self) -> None:
        changed = "tools/upstream_merge/check.py"
        trial = self.merge_tree(keep_sink=False, replacement=changed)
        self.write(changed, "不应进入定型复扫的变化\n")
        with mock.patch.object(workflow, "_preflight_scanner_check") as scan:
            with self.assertRaisesRegex(UpstreamMergeError, "工具"):
                self.scan(trial)
            scan.assert_not_called()

    def test_empty_or_contradictory_success_record_is_not_a_verdict(self) -> None:
        marker = "✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0"
        for output, code in (("", 0), (marker + "\n  [新增] synthetic", 0), (marker, 1)):
            with self.subTest(output=output, code=code):
                parsed = parse_scanner_check_output(output, "", code)
                self.assertEqual(parsed["outcome"], "error")

    def test_existing_group_cannot_disappear_from_clean_scan(self) -> None:
        trial_commit = self.merge_tree(keep_sink=False)
        trial_tree = git(self.root, "rev-parse", f"{trial_commit}^{{tree}}")
        fork_tree = git(self.root, "rev-parse", "HEAD^{tree}")
        common = {"build_contexts": ["linux/amd64"], "scan_pattern": "./..."}
        stay = {"scan_candidate_id": "retained", "line_hint": 7, "enforcement_state": "legacy_observe"}
        removed = {"scan_candidate_id": "previously-present", "line_hint": 2}
        before = {**common, "source_commit": self.fork, "source_tree": fork_tree,
                  "sink_count": 2, "sinks": [stay, removed]}
        shifted = {**stay, "line_hint": 8}
        after = {**common, "source_commit": trial_commit, "source_tree": trial_tree,
                 "sink_count": 1, "sinks": [shifted]}
        binding = {"commit": trial_commit, "tree": trial_tree}
        no_removal = {**after, "sink_count": 2, "sinks": [shifted, removed]}
        self.assertIsNone(workflow._verify_trial_sink_snapshots(self.root, self.fork, binding, before, no_removal))
        changed = {**no_removal, "sinks": [{**shifted, "enforcement_state": "not_applicable"}, removed]}
        error = workflow._verify_trial_sink_snapshots(self.root, self.fork, binding, before, changed)
        self.assertIn("变更=retained", error or "")
        error = workflow._verify_trial_sink_snapshots(self.root, self.fork, binding, before, after)
        self.assertIn("消失=previously-present", error or "")
        self.assertNotIn("变更=retained", error or "")
        scan = parse_scanner_check_output("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0", "", 0)
        report = trial_scanner_coverage(scanner_coverage(scan, {}), binding, scan, error)
        self.assertEqual(report["status"], "failed")
        self.assertEqual(report["trial"], binding)

    def test_clean_auto_merge_does_not_replace_resolved_trial_in_checks(self) -> None:
        self.write("backend/go.mod", "module synthetic\n")
        git(self.root, "add", ".")
        git(self.root, "commit", "-qm", "准备构建检查")
        self.fork = git(self.root, "rev-parse", "HEAD")
        commit = self.merge_tree(keep_sink=False)
        request_path = self.root.parent / "request.json"
        request = {"plan_id": "定型预检", "repository": {"managed_ref": "refs/heads/main"},
                   "upstream": self.upstream("v1.0.1"), "protected_repository_paths": ["protected.txt"]}
        request_path.write_text(json.dumps(request), encoding="utf-8")
        seen: list[str] = []
        remove_existing = False

        def snapshot(root: Path, output: Path, **kwargs) -> None:
            head = git(root, "rev-parse", "HEAD")
            seen.append(head)
            self.assertFalse((root / "added-sink").exists())
            sinks = [{"scan_candidate_id": "retained"}]
            if remove_existing and head == self.fork:
                sinks.append({"scan_candidate_id": "previously-present"})
            output.write_text(json.dumps({
                "source_commit": head, "source_tree": git(root, "rev-parse", "HEAD^{tree}"),
                "scan_pattern": "./...", "build_contexts": ["linux/amd64"],
                "sink_count": len(sinks), "sinks": sinks,
            }), encoding="utf-8")

        with mock.patch.object(workflow, "load_request", return_value=request), mock.patch.object(
            workflow, "load_request_template", return_value={},
        ), mock.patch.object(workflow, "template_validity", return_value={"status": "passed"}), mock.patch.object(
            workflow, "ci_job_coverage", return_value={"status": "passed"},
        ), mock.patch.object(workflow, "_preflight_secret_scan", return_value={"status": "passed"}), mock.patch.object(
            workflow, "_preflight_freeze_coverage", return_value={"status": "computed"},
        ), mock.patch.object(workflow, "_preflight_go_mod_tidy", return_value={"status": "passed"}), mock.patch.object(
            workflow, "run_egress_snapshot", side_effect=snapshot,
        ), mock.patch.object(workflow, "_preflight_check", return_value={"status": "passed"}) as checks, mock.patch.object(
            workflow, "verify_trial_retirements", wraps=lambda *a, **kw: None
        ) as vtr:
            result = workflow.run_preflight(request_path, self.root, trial_commit=commit)
            # B2：resolved-trial 下 go-build / go-vet 照常实跑，official-egress-tests 委托给同 C/T 快线。
            self.assertEqual(checks.call_count, 2)
            delegated = next(item for item in result["checks"] if item.get("id") == "official-egress-tests")
            self.assertEqual(delegated["status"], "delegated")
            self.assertEqual(delegated["delegated_to"], "egress-spec:egress-spec-go-test")
            self.assertEqual(delegated["commit"], commit)
            self.assertEqual(seen, [self.fork, commit])
            # 恢复真实 verify_trial_retirements（但关闭本轮 5 新硬表，仅验证旧点消失被拦）
            from tools.upstream_merge import trial_retirements as tr_mod
            vtr.side_effect = lambda root, fs, ts, b, a, ck, **kw: tr_mod.verify_trial_retirements(
                root, fs, ts, b, a, ck, enforce_expected_delta=False
            )
            remove_existing = True
            missing = workflow.run_preflight(request_path, self.root, trial_commit=commit)
        self.assertEqual(result["result"], "ready", result["blockers"])
        self.assertEqual(result["merge_exit_code"], 0)
        coverage = result["report"]["scanner_coverage"]
        self.assertEqual(coverage["upstream_diagnostic"]["status"], "blocked")
        self.assertEqual(coverage["upstream_diagnostic"]["candidate_merge"]["status"], "not_run")
        self.assertEqual(coverage["candidate_merge"]["added_sink_count"], 0)
        self.assertTrue(all(call.args[2].parent.name == "resolved-trial" for call in checks.call_args_list))
        self.assertEqual(missing["result"], "blocked")
        self.assertIsNone(missing["scanner_snapshot"])
        scan = next(item for item in missing["checks"] if item["id"] == "egressscan")
        self.assertEqual(scan["status"], "failed")
        self.assertIn("消失=previously-present", scan["error"])
        self.assertEqual(missing["report"]["scanner_coverage"]["status"], "failed")

    def test_default_preflight_rejects_candidate_snapshot_without_sink_list(self) -> None:
        self.write("backend/go.mod", "module synthetic\n")
        git(self.root, "add", ".")
        git(self.root, "commit", "-qm", "准备构建检查")
        request_path = self.root.parent / "request.json"
        request = {"plan_id": "快照完整性", "repository": {"managed_ref": "refs/heads/main"},
                   "upstream": self.upstream("v1.0.1"), "protected_repository_paths": ["protected.txt"]}
        request_path.write_text(json.dumps(request), encoding="utf-8")

        defect = "candidate"

        def snapshot(root: Path, output: Path, **kwargs) -> None:
            is_fork = output.name == "fork-source-to-sink.json"
            value = {"source_commit": git(root, "rev-parse", "HEAD"),
                     "source_tree": git(root, "rev-parse", "HEAD^{tree}"),
                     "scan_pattern": "./...", "build_contexts": ["linux/amd64"], "sink_count": 1}
            if not ((defect == "fork" and is_fork) or (defect == "candidate" and not is_fork)):
                value["sinks"] = [{"scan_candidate_id": "retained"}]
            if defect == "matrix" and is_fork:
                value["build_contexts"].append("linux/arm64")
            output.write_text(json.dumps(value), encoding="utf-8")

        success = parse_scanner_check_output("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0", "", 0)
        with mock.patch.object(workflow, "load_request", return_value=request), mock.patch.object(
            workflow, "load_request_template", return_value={},
        ), mock.patch.object(workflow, "template_validity", return_value={"status": "passed"}), mock.patch.object(
            workflow, "ci_job_coverage", return_value={"status": "passed"},
        ), mock.patch.object(workflow, "_preflight_secret_scan", return_value={"status": "passed"}), mock.patch.object(
            workflow, "_preflight_freeze_coverage", return_value={"status": "computed"},
        ), mock.patch.object(workflow, "_preflight_upstream_sink_scan", return_value=success), mock.patch.object(
            workflow, "run_egress_snapshot", side_effect=snapshot,
        ), mock.patch.object(workflow, "_preflight_check", return_value={"status": "passed"}):
            for defect, reason in (("candidate", "缺少完整候选列表"), ("fork", "fork 快照无效"),
                                   ("matrix", "扫描范围或构建矩阵不一致")):
                with self.subTest(defect=defect):
                    result = workflow.run_preflight(request_path, self.root)
                    self.assertEqual(result["merge_exit_code"], 0)
                    self.assertEqual(result["result"], "blocked")
                    self.assertIsNone(result["scanner_snapshot"])
                    self.assertEqual(result["report"]["scanner_coverage"]["candidate_merge"]["status"], "failed")
                    scan = next(item for item in result["checks"] if item["id"] == "egressscan")
                    self.assertEqual(scan["status"], "failed")
                    self.assertTrue(any(reason in item for item in result["blockers"]))

    def test_report_continues_on_real_conflict_but_blocks_failed_scan(self) -> None:
        self.write("v1.0.1.txt", "fork 修改\n")
        git(self.root, "add", ".")
        git(self.root, "commit", "-qm", "产生可审计冲突")
        request = {"plan_id": "预检冲突", "repository": {"managed_ref": "refs/heads/main"}, "upstream": self.upstream("v1.0.1")}
        request_path = self.root.parent / "request.json"
        request_path.write_text(json.dumps(request), encoding="utf-8")
        with mock.patch.object(workflow, "load_request", return_value=request), mock.patch.object(
            workflow, "load_request_template", return_value={},
        ), mock.patch.object(workflow, "template_validity", return_value={"status": "passed"}), mock.patch.object(
            workflow, "ci_job_coverage", return_value={"status": "passed"},
        ), mock.patch.object(workflow, "_preflight_secret_scan", return_value={"status": "passed"}), mock.patch.object(
            workflow, "_preflight_freeze_coverage", return_value={"status": "computed"},
        ):
            result = workflow.run_preflight(request_path, self.root)
            success = parse_scanner_check_output("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0", "", 0)
            with mock.patch.object(workflow, "_preflight_upstream_sink_scan", return_value=success):
                incomplete = workflow.run_preflight(request_path, self.root)
        self.assertEqual(result["result"], "blocked")
        self.assertEqual(result["conflict_paths"], ["v1.0.1.txt"])
        self.assertTrue(any("须在 plan-create 前登记" in reason for reason in result["blockers"]))
        self.assertEqual(incomplete["result"], "blocked")
        self.assertEqual(len(incomplete["blockers"]), 1, incomplete["blockers"])
        self.assertIn("缺少完整候选扫描", incomplete["blockers"][0])

    def test_classification_conflict_survives_temporary_rules_and_clean_trial(self) -> None:
        first = parse_scanner_check_output("", "1 条分类结果不完整：\n  - old：字段错误", 1)
        success = parse_scanner_check_output("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0", "", 0)
        second = {**success, "before_temporary_classification": first}
        diagnostic = scanner_coverage(second, {"status": "not_run"})
        self.assertEqual(diagnostic["status"], "failed")
        self.assertEqual(diagnostic["classification_problems"], first["classification_problems"])
        report = trial_scanner_coverage(diagnostic, {"commit": "a", "tree": "b"}, success, None)
        self.assertEqual(report["status"], "failed")

    def test_preflight_persists_raw_snapshots_and_validates_against_artifacts_schema(self) -> None:
        # C2 + B2：预检输出落盘时，私有子目录保存 F/C 原始快照与扫描原始 stdout/stderr，
        # 且整份报告完整满足 tools/upstream_merge_artifacts.schema.json 约束。
        self.write("backend/go.mod", "module synthetic\n")
        git(self.root, "add", ".")
        git(self.root, "commit", "-qm", "准备原始快照与 schema 验证")
        self.fork = git(self.root, "rev-parse", "HEAD")
        commit = self.merge_tree(keep_sink=False)
        request_path = self.root.parent / "request-schema.json"
        request = {
            "plan_id": "schema-check-plan",
            "repository": {"managed_ref": "refs/heads/main"},
            "upstream": self.upstream("v1.0.1"),
            "protected_repository_paths": ["protected.txt"],
        }
        request_path.write_text(json.dumps(request), encoding="utf-8")
        output_path = self.root.parent / "preflight-out.json"

        def snapshot(root: Path, output: Path, **kwargs) -> None:
            head = git(root, "rev-parse", "HEAD")
            output.write_text(
                json.dumps({
                    "source_commit": head,
                    "source_tree": git(root, "rev-parse", "HEAD^{tree}"),
                    "scan_pattern": "./...",
                    "build_contexts": ["linux/amd64"],
                    "sink_count": 1,
                    "sinks": [{"scan_candidate_id": "retained"}],
                }),
                encoding="utf-8",
            )

        with mock.patch.object(workflow, "load_request", return_value=request), mock.patch.object(
            workflow, "load_request_template", return_value={}
        ), mock.patch.object(workflow, "template_validity", return_value={"status": "passed"}), mock.patch.object(
            workflow, "ci_job_coverage", return_value={"status": "passed"}
        ), mock.patch.object(workflow, "_preflight_secret_scan", return_value={"status": "passed"}), mock.patch.object(
            workflow, "_preflight_freeze_coverage", return_value={"status": "computed"}
        ), mock.patch.object(workflow, "_preflight_go_mod_tidy", return_value={"status": "passed"}), mock.patch.object(
            workflow, "run_egress_snapshot", side_effect=snapshot
        ), mock.patch.object(workflow, "_preflight_check", return_value={"id": "go-build", "status": "passed"}), mock.patch.object(
            workflow, "verify_trial_retirements", return_value=None
        ):
            result = workflow.run_preflight(request_path, self.root, output_path, trial_commit=commit)

        # 验证 C2 私有原始留证目录与 F/C 快照、扫描输出摘要
        raw_ev = result.get("raw_evidence")
        self.assertIsInstance(raw_ev, dict)
        for key in ("fork_snapshot", "candidate_snapshot", "trial_scan"):
            self.assertIn(key, raw_ev)
        self.assertTrue(Path(raw_ev["fork_snapshot"]["path"]).is_file())
        self.assertTrue(Path(raw_ev["candidate_snapshot"]["path"]).is_file())
        self.assertTrue(Path(raw_ev["trial_scan"]["stdout"]["path"]).is_file())
        self.assertEqual(len(raw_ev["fork_snapshot"]["sha256"]), 64)

        # 验证 B2 委托检查项的 Go 版本通过 go env GOVERSION 在 resolved-trial/backend 下采集，格式为 "goX.Y.Z"
        delegated_checks = [c for c in result["checks"] if c.get("id") == "official-egress-tests"]
        self.assertEqual(len(delegated_checks), 1)
        self.assertEqual(delegated_checks[0]["status"], "delegated")
        go_ver = delegated_checks[0]["constraints"]["toolchain"]["go"]
        if go_ver is not None:
            self.assertRegex(go_ver, r"^go\d+\.\d+")

        # 验证 _preflight_go_version 在传入目录执行 go env GOVERSION（与 toolchain.py 格式一致）
        recorded_call: dict[str, object] = {}

        def fake_run_process(argv, *, cwd, check=False, env=None):
            recorded_call["argv"] = tuple(argv)
            recorded_call["cwd"] = cwd
            recorded_call["env"] = dict(env or {})
            return subprocess.CompletedProcess(argv, 0, stdout="go1.27.5\n", stderr="")

        with mock.patch.object(workflow, "run_process", side_effect=fake_run_process):
            ver = workflow._preflight_go_version({"GOPROXY": "off"}, self.root / "backend")
        self.assertEqual(ver, "go1.27.5")
        self.assertEqual(recorded_call["argv"], ("go", "env", "GOVERSION"))
        self.assertEqual(recorded_call["cwd"], self.root / "backend")

        # 验证 B2 整份报告严格符合 tools/upstream_merge_artifacts.schema.json
        schema_path = Path(__file__).resolve().parents[3] / "tools/upstream_merge_artifacts.schema.json"
        schema = json.loads(schema_path.read_text(encoding="utf-8"))
        pf_def = schema["$defs"]["preflight"]
        self.assertIn("covered_tags", pf_def["required"])
        self.assertIn("covered_tags", pf_def["properties"])
        self.assertEqual(set(pf_def["required"]) - set(result.keys()), set())
        self.assertEqual(set(result.keys()) - set(pf_def["properties"].keys()), set())
        self.assertIn(result["result"], pf_def["properties"]["result"]["enum"])
        self.assertEqual(set(pf_def["properties"]["result"]["enum"]), {"ready", "blocked"})
        check_def = schema["$defs"]["preflightCheck"]
        self.assertIn("delegated", check_def["properties"]["status"]["enum"])
        for check in result["checks"]:
            self.assertIn(check["status"], check_def["properties"]["status"]["enum"])
            self.assertEqual(set(check.keys()) - set(check_def["properties"].keys()), set())
        # 同时核验 changeDecisionFile 含 mechanical 且 changeDecisionSurface 不含 mechanical
        self.assertIn("mechanical", schema["$defs"]["changeDecisionFile"]["properties"]["decision_source"]["enum"])
        self.assertNotIn("mechanical", schema["$defs"]["changeDecisionSurface"]["properties"]["decision_source"]["enum"])
