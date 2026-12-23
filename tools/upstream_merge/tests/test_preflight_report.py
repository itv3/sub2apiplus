"""预检报告前五项的纯函数测试，试扫描树的离线 go mod tidy（-X ours 拼出的 go.mod 不一致）回归，
以及预检公共离线 env（GONOPROXY=none、GOVCS=*:off 等，挡住命中 GOPRIVATE 的模块绕过 GOPROXY 直连）的断言。"""

from __future__ import annotations

import hashlib
import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from tools.upstream_merge import workflow
from tools.upstream_merge.canonical import bind_identity
from tools.upstream_merge.errors import UpstreamMergeError
from tools.upstream_merge.freeze import FREEZE_REGISTRY_RELATIVE, FREEZE_REGISTRY_SCHEMA, MAINTENANCE_ROOT
from tools.upstream_merge.preflight_report import (
    GO_MOD_TIDY_FAILED_HINT,
    OFFICIAL_EGRESS_ROOT,
    REQUEST_TEMPLATE_RELATIVE,
    candidate_sink_diff,
    conflict_closure,
    freeze_coverage,
    load_request_template,
    parse_scanner_check_output,
    scanner_coverage,
    template_validity,
    tool_bundle_disturbance,
)
from tools.upstream_merge.tests.test_covered_tags import CoveredTagsFixture
from tools.upstream_merge.tests.test_workflow import SyntheticRepository, run
from tools.upstream_merge.workflow import (
    SCAN_ONLY_RULES_RELATIVE,
    SCANNER_SOURCE_RELATIVE,
    SCANNER_SUCCESSOR_RELATIVE,
    _preflight_upstream_sink_scan,
    _scanner_algorithm_digest,
    _write_scan_only_rules,
)

SOURCE_ROOT = Path(__file__).resolve().parents[3]


def sha256_text(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def write_json(path: Path, document: dict) -> str:
    path.parent.mkdir(parents=True, exist_ok=True)
    raw = json.dumps(document, ensure_ascii=False, indent=2) + "\n"
    path.write_text(raw, encoding="utf-8")
    return hashlib.sha256(raw.encode("utf-8")).hexdigest()


class TemplateValidityTest(unittest.TestCase):
    """在临时目录里合成 release catalog，验证模板比对与 catalog 绑定检查。"""

    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name) / "repo"
        self.root.mkdir()
        shutil.copy2(SOURCE_ROOT / REQUEST_TEMPLATE_RELATIVE, self._ensure(self.root / REQUEST_TEMPLATE_RELATIVE))
        self.template = load_request_template(self.root)
        egress = self.root / OFFICIAL_EGRESS_ROOT
        # Claude：production_active 指向 release，release.profile 指向 profile 文件。
        profile_relative = "catalogdata/claude/profiles/9.9.9/profile.json"
        profile_sha = write_json(egress / profile_relative, {"profile": "claude"})
        rollback_relative = f"{MAINTENANCE_ROOT}/claude-rollback-receipt.json"
        rollback_sha = write_json(self.root / rollback_relative, {"receipt": "rollback"})
        write_json(
            egress / "catalogdata/claude/release-catalog.json",
            {
                "releases": [{"version": "9.9.9", "release_sha256": "r" * 64, "profile": {"path": profile_relative, "sha256": profile_sha}}],
                "selectors": {
                    "production_active": {"kind": "release", "release_sha256": "r" * 64},
                    "production_rollback": {"kind": "operational-deployment", "deployment": {"receipt": {"path": rollback_relative, "sha256": rollback_sha}}},
                },
            },
        )
        # Codex：runtime release catalog 绑定 snapshot catalog，snapshot 指向 profile 文件。
        active_file = "profiles/1.2.3/active.json"
        rollback_file = "profiles/1.2.2/rollback.json"
        active_sha = write_json(egress / "catalogdata/runtime" / active_file, {"profile": "codex-active"})
        rollback_sha_codex = write_json(egress / "catalogdata/runtime" / rollback_file, {"profile": "codex-rollback"})
        catalog_relative = "catalogdata/runtime/snapshot-catalogs/catalog.json"
        catalog_sha = write_json(
            egress / catalog_relative,
            {"snapshots": [
                {"version": "1.2.3", "digest": active_sha, "file": active_file},
                {"version": "1.2.2", "digest": "x" * 64, "blob_sha256": rollback_sha_codex, "file": rollback_file},
            ]},
        )
        write_json(egress / "catalogdata/runtime/release-catalog.json", {"snapshot_catalog": {"path": catalog_relative, "sha256": catalog_sha}})
        self.request = json.loads(json.dumps(self.template["request"]))
        clients = self.request["official_clients"]
        clients["claude"]["target_version"] = "9.9.9"
        clients["claude"]["active_path"] = str(egress / profile_relative)
        clients["claude"]["rollback_path"] = str(self.root / rollback_relative)
        clients["codex"]["target_version"] = "1.2.3"
        clients["codex"]["active_path"] = str(egress / "catalogdata/runtime" / active_file)
        clients["codex"]["rollback_path"] = str(egress / "catalogdata/runtime" / rollback_file)
        # request-render 把只读源码根渲染成主仓库路径（UM-18），源码树只在主仓库存在。
        self.source_tree = self.root / "local-analysis/sources/codex-cli-0.166.0"
        self.source_tree.mkdir(parents=True)
        for gate in self.request["gates"]:
            gate["argv"] = [item.replace("{source_repository}", str(self.root)) for item in gate["argv"]]

    @staticmethod
    def _ensure(path: Path) -> Path:
        path.parent.mkdir(parents=True, exist_ok=True)
        return path

    def test_request_generated_from_template_passes(self) -> None:
        report = template_validity(self.root, self.request, self.template)
        self.assertEqual(report["findings"], [])
        self.assertEqual(report["status"], "passed")
        self.assertEqual(report["execution_group_count"], 3)
        self.assertEqual(report["gate_count"], 12)

    def test_rendered_repository_placeholder_matches(self) -> None:
        for gate in self.request["gates"]:
            gate["argv"] = [item.replace("{repository}", str(self.root)) for item in gate["argv"]]
        self.assertEqual(template_validity(self.root, self.request, self.template)["status"], "passed")

    def test_stale_template_and_catalog_drift_are_reported(self) -> None:
        self.request["gates"][0]["argv"] = ["go", "test", "./..."]
        self.request["gates"][8]["mode"] = "receipt_replay"
        self.request["gates"][8]["execution_group"] = None
        self.request["official_clients"]["claude"]["target_version"] = "9.9.8"
        self.request["official_clients"]["codex"]["active_path"] = str(self.root / "missing.json")
        self.request["official_clients"]["codex"]["persona"]["provider"] = "someone-else"
        findings = template_validity(self.root, self.request, self.template)["findings"]
        joined = "\n".join(findings)
        self.assertIn("argv 与模板不一致", joined)
        self.assertIn("receipt_replay", joined)
        self.assertIn("执行组数量", joined)
        self.assertIn("Claude target_version", joined)
        self.assertIn("Codex active profile 不在当前 snapshot catalog", joined)
        self.assertIn("codex persona 与模板不一致", joined)

    def test_source_root_must_be_rendered_into_main_repository(self) -> None:
        """v0.2.13 合并的缺陷：源码根写成执行期的 {repository} 会被渲染到候选工作树，每个问题只报一次。"""

        def findings_for(value: str) -> list[str]:
            request = json.loads(json.dumps(self.request))
            for gate in request["gates"]:
                gate["argv"] = [
                    value if item.startswith("CODEX_SPEC_SOURCE_ROOT=") else item for item in gate["argv"]
                ]
            report = template_validity(self.root, request, self.template)
            self.assertEqual(report["status"], "failed")
            return report["findings"]

        unrendered = findings_for("CODEX_SPEC_SOURCE_ROOT={source_repository}/local-analysis/sources/codex-cli-0.166.0")
        self.assertEqual(sum("{source_repository} 未渲染" in item for item in unrendered), 1)
        worktree = findings_for("CODEX_SPEC_SOURCE_ROOT={repository}/local-analysis/sources/codex-cli-0.166.0")
        self.assertEqual(sum("执行时的 {repository}" in item for item in worktree), 1)
        self.source_tree.rmdir()
        missing = template_validity(self.root, self.request, self.template)["findings"]
        self.assertEqual(sum("源码根不存在" in item for item in missing), 1)

    def test_missing_template_fails_closed(self) -> None:
        (self.root / REQUEST_TEMPLATE_RELATIVE).unlink()
        with self.assertRaises(UpstreamMergeError):
            load_request_template(self.root)


class RepositoryReportTest(unittest.TestCase):
    """用合成双分支仓库验证闭集受扰与冻结覆盖。"""

    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.synthetic = SyntheticRepository(Path(self.temporary.name), conflict=False)
        self.addCleanup(self.synthetic.cleanup_worktree)
        self.root = self.synthetic.root

    def _upstream_commit(self, mutate) -> str:
        run(self.root, "git", "checkout", "-q", "upstream")
        mutate()
        run(self.root, "git", "add", "--all")
        run(self.root, "git", "commit", "-q", "-m", "upstream change")
        commit = run(self.root, "git", "rev-parse", "HEAD")
        run(self.root, "git", "checkout", "-q", "main")
        return commit

    def test_tool_bundle_disturbance_lists_upstream_touched_bundle_files(self) -> None:
        clean = tool_bundle_disturbance(self.root, self.synthetic.base, self.synthetic.upstream)
        self.assertEqual(clean["status"], "clean")
        self.assertEqual(clean["changed_bundle_paths"], [])
        upstream = self._upstream_commit(lambda: (self.root / "Makefile").write_text("all:\n\ttrue\n", encoding="utf-8"))
        disturbed = tool_bundle_disturbance(self.root, self.synthetic.base, upstream)
        self.assertEqual(disturbed["status"], "disturbed")
        self.assertEqual(disturbed["changed_bundle_paths"], ["Makefile"])

    def test_freeze_coverage_reports_hits_conflicts_and_rule_matches(self) -> None:
        maintenance = self.root / MAINTENANCE_ROOT
        frozen_digest = sha256_text("fork\n")
        write_json(
            maintenance / "example-successor.json",
            {"schema_version": "official-egress-example-successor/v1", "transitions": [
                {"path": "fork.txt", "predecessor_sha256s": ["0" * 64], "to_sha256": frozen_digest, "reason": "登记 fork.txt"},
                {"path": "backend/cmd/egressscan/main.go", "predecessor_sha256s": ["1" * 64], "to_sha256": sha256_text("package main\nfunc main() {}\n"), "reason": "登记扫描器"},
            ]},
        )
        write_json(
            self.root / FREEZE_REGISTRY_RELATIVE,
            bind_identity({
                "schema_version": FREEZE_REGISTRY_SCHEMA,
                "issued_at_utc": "2026-09-10T12:00:00Z",
                "scope": "freeze-registry",
                "rules": [{
                    "id": "scanner",
                    "description": "扫描器算法",
                    "match": {"prefixes": ["backend/cmd/egressscan/"], "exclude_suffixes": ["_test.go"]},
                    "action": {"kind": "single_hop_file", "file": "docs/x.json", "instruction": "改写 to"},
                    "verification": ["make scan"],
                }],
            }),
        )
        run(self.root, "git", "add", "--all")
        run(self.root, "git", "commit", "-q", "-m", "register frozen paths")
        base = run(self.root, "git", "rev-parse", "HEAD")
        upstream = self._upstream_commit(lambda: (
            (self.root / "fork.txt").write_text("fork changed by upstream\n", encoding="utf-8"),
            (self.root / "backend/cmd/egressscan/main.go").write_text("package main\nfunc main() { println() }\n", encoding="utf-8"),
            (self.root / "free.txt").write_text("free\n", encoding="utf-8"),
        ))
        report = freeze_coverage(self.root, base, upstream, conflict_paths=["fork.txt"])
        self.assertEqual(report["status"], "computed")
        self.assertEqual(report["frozen_hit_paths"], ["backend/cmd/egressscan/main.go", "fork.txt"])
        self.assertEqual(report["conflicting_frozen_paths"], ["fork.txt"])
        self.assertEqual(report["registry_rule_hits"], {"scanner": ["backend/cmd/egressscan/main.go"]})
        self.assertEqual(report["frozen_path_count"], 2)
        self.assertGreaterEqual(report["upstream_changed_path_count"], 3)

    def test_freeze_coverage_requires_registry(self) -> None:
        (self.root / MAINTENANCE_ROOT).mkdir(parents=True, exist_ok=True)
        with self.assertRaises(UpstreamMergeError):
            freeze_coverage(self.root, self.synthetic.base, self.synthetic.upstream, conflict_paths=[])


DRIFT_OUTPUT = """❌ 发送面相对基线发生漂移：
  [新增] example.com/svc.*S.NewName@backend/svc/a.go#facade_http_upstream_do#1  (example.com/x.Do @ backend/svc/a.go:12)
  [新增] example.com/typesafe.Evaluate@backend/pkg/typesafe/client.go#net_http_client_do#1  (net/http.(*Client).Do @ backend/pkg/typesafe/client.go:40)
  [变更] example.com/svc.*S.Keep@backend/svc/b.go#net_http_client_do#1  persona: "out-of-scope" → "codex-cli"
  [消失] example.com/svc.*S.OldName@backend/svc/a.go#facade_http_upstream_do#1  (example.com/x.Do)
  [变更] [基线元数据] packages_loaded: "900" → "912"
"""
SCAN_FAILED_STDERR = """扫描失败：2 条 sink 未匹配任何分类规则：
  - example.com/repo.*R.QueryEligibility@backend/repo/r.go#reqv3_get#1  ((*req.Request).Get @ backend/repo/r.go:30)
  - example.com/repo.*R.SendInvite@backend/repo/r.go#reqv3_post#1  ((*req.Request).Post @ backend/repo/r.go:44)

新增发送点必须在 cmd/egressscan/classify.go 显式登记。

1 条分类结果不完整：
  - example.com/svc.*Q.QueryUsage@backend/svc/q.go#reqv3_get#1：endpoint_evidence 非法: ""
"""


class PureReportTest(unittest.TestCase):
    def test_candidate_sink_diff_diffs_sink_ids(self) -> None:
        fork = {"sinks": [{"scan_candidate_id": "a", "file": "x.go", "sink_kind": "http"}, {"scan_candidate_id": "b"}]}
        candidate = {"sinks": [{"scan_candidate_id": "b"}, {"scan_candidate_id": "c", "file": "new.go", "func": "Do", "sink_kind": "ws", "protocol": "wss", "sink_type": "terminal", "package": "p"}]}
        report = candidate_sink_diff(fork, candidate)
        self.assertEqual(report["status"], "computed")
        self.assertEqual(report["added_sink_count"], 1)
        self.assertEqual(report["removed_sink_count"], 1)
        self.assertEqual(report["added_sinks"][0]["scan_candidate_id"], "c")
        self.assertEqual(report["added_sinks"][0]["sink_kind"], "ws")
        self.assertEqual(report["removed_sinks"][0]["scan_candidate_id"], "a")
        self.assertEqual(candidate_sink_diff(None, candidate, deferred_reason="冲突")["status"], "deferred")
        self.assertEqual(candidate_sink_diff(None, candidate)["status"], "failed")

    def test_parse_scanner_check_output_drift(self) -> None:
        parsed = parse_scanner_check_output(DRIFT_OUTPUT, "", 1)
        self.assertEqual(parsed["outcome"], "drift")
        self.assertEqual(
            [item["scan_candidate_id"] for item in parsed["added"]],
            [
                "example.com/svc.*S.NewName@backend/svc/a.go#facade_http_upstream_do#1",
                "example.com/typesafe.Evaluate@backend/pkg/typesafe/client.go#net_http_client_do#1",
            ],
        )
        self.assertEqual(len(parsed["changed"]), 1)
        self.assertEqual(len(parsed["removed"]), 1)
        self.assertEqual(parsed["unclassified"], [])
        # 基线元数据变化单独归类，不当成发送点。
        self.assertEqual(len(parsed["metadata_changes"]), 1)
        metadata_only = parse_scanner_check_output("  [变更] [基线元数据] packages_loaded: \"1\" → \"2\"\n", "", 1)
        self.assertEqual((metadata_only["outcome"], metadata_only["changed"]), ("drift", []))
        self.assertEqual(scanner_coverage(metadata_only, {})["status"], "passed")

    def test_parse_scanner_check_output_scan_failure(self) -> None:
        parsed = parse_scanner_check_output("", SCAN_FAILED_STDERR, 1)
        self.assertEqual(parsed["outcome"], "scan_failed")
        self.assertEqual(
            [item["scan_candidate_id"] for item in parsed["unclassified"]],
            [
                "example.com/repo.*R.QueryEligibility@backend/repo/r.go#reqv3_get#1",
                "example.com/repo.*R.SendInvite@backend/repo/r.go#reqv3_post#1",
            ],
        )
        self.assertEqual(
            [item["scan_candidate_id"] for item in parsed["classification_problems"]],
            ["example.com/svc.*Q.QueryUsage@backend/svc/q.go#reqv3_get#1"],
        )
        self.assertEqual(parse_scanner_check_output("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0\n", "", 0)["outcome"], "passed")
        broken = parse_scanner_check_output("", "验证 bootstrap inventory lock 失败：摘要不符\n", 1)
        self.assertEqual(broken["outcome"], "error")
        self.assertIn("inventory lock", broken["error"])

    def test_scanner_coverage_blocks_unregistered_additions(self) -> None:
        candidate_merge = {"status": "deferred", "reason": "冲突"}
        drift = scanner_coverage(parse_scanner_check_output(DRIFT_OUTPUT, "", 1), candidate_merge)
        self.assertEqual(drift["status"], "blocked")
        self.assertEqual(drift["unregistered_added_count"], 2)
        self.assertIn("reviewedPostBootstrapSinkAdditions", drift["registration_hint"])
        self.assertEqual(
            drift["rename_candidates"],
            [
                {
                    "before": "example.com/svc.*S.OldName@backend/svc/a.go#facade_http_upstream_do#1",
                    "after": "example.com/svc.*S.NewName@backend/svc/a.go#facade_http_upstream_do#1",
                }
            ],
        )
        self.assertEqual(drift["candidate_merge"], candidate_merge)
        failed = scanner_coverage(parse_scanner_check_output("", SCAN_FAILED_STDERR, 1), candidate_merge)
        self.assertEqual((failed["status"], failed["unregistered_added_count"]), ("failed", 2))

    def test_scanner_coverage_never_passes_without_a_verdict(self) -> None:
        # 只有"分类不完整"、没有未分类项时，扫描器不会进入基线比较，看不到[新增]，不能判为通过。
        only_problems = (
            "扫描失败：\n1 条分类结果不完整：\n"
            '  - example.com/svc.*Q.QueryUsage@backend/svc/q.go#reqv3_get#1：endpoint_evidence 非法: ""\n'
        )
        parsed = parse_scanner_check_output("", only_problems, 1)
        self.assertEqual((parsed["outcome"], parsed["unclassified"]), ("scan_failed", []))
        self.assertEqual(scanner_coverage(parsed, {})["status"], "failed")
        self.assertEqual(scanner_coverage(parse_scanner_check_output("", "make: *** No rule\n", 2), {})["status"], "failed")
        self.assertEqual(scanner_coverage(None, {})["status"], "failed")
        self.assertEqual(scanner_coverage(parse_scanner_check_output("ok\n", "", 0), {})["status"], "failed")

    def test_conflict_closure(self) -> None:
        self.assertEqual(
            conflict_closure(["b.txt", "a.txt"], 7),
            {"conflict_count": 2, "conflict_paths": ["b.txt", "a.txt"], "upstream_changed_path_count": 7},
        )

    def test_scanner_coverage_always_carries_go_mod_tidy(self) -> None:
        """go_mod_tidy 键始终存在：试扫描没有结果、或扫描结果里没有该键时为 None，有则原样带出。"""

        self.assertIsNone(scanner_coverage(None, {})["go_mod_tidy"])
        self.assertIsNone(scanner_coverage(parse_scanner_check_output("ok\n", "", 0), {})["go_mod_tidy"])
        tidy = {"status": "passed", "argv": ["go", "mod", "tidy"], "exit_code": 0, "changed": True}
        for output, exit_code in (("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0\n", 0), (DRIFT_OUTPUT, 1)):
            parsed = parse_scanner_check_output(output, "", exit_code)
            parsed["go_mod_tidy"] = tidy
            self.assertEqual(scanner_coverage(parsed, {})["go_mod_tidy"], tidy)

    def test_failed_tidy_only_explains_inconclusive_scans(self) -> None:
        """整理失败：扫描得出结论时只记录、不改状态不加 error；扫描因此没有结论时，error 前面加整理失败的说明。"""

        failed = {
            "status": "failed",
            "argv": ["go", "mod", "tidy"],
            "exit_code": 1,
            "changed": False,
            "error": "go: example.com/newdep@v0.3.0: module lookup disabled by GOPROXY=off",
        }
        drift = parse_scanner_check_output(DRIFT_OUTPUT, "", 1)
        drift["go_mod_tidy"] = failed
        coverage = scanner_coverage(drift, {})
        self.assertEqual(coverage["status"], "blocked")
        self.assertNotIn("error", coverage)
        self.assertEqual(coverage["go_mod_tidy"], failed)
        passed = parse_scanner_check_output("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0\n", "", 0)
        passed["go_mod_tidy"] = failed
        coverage = scanner_coverage(passed, {})
        self.assertEqual(coverage["status"], "passed")
        self.assertNotIn("error", coverage)

        scan_error = "go: updates to go.mod needed; to update it:\n\tgo mod tidy"
        broken = parse_scanner_check_output("", scan_error + "\n", 1)
        self.assertEqual((broken["outcome"], broken["error"]), ("error", scan_error))
        broken["go_mod_tidy"] = failed
        coverage = scanner_coverage(broken, {})
        self.assertEqual(coverage["status"], "failed")
        self.assertEqual(
            coverage["error"],
            f"{GO_MOD_TIDY_FAILED_HINT}（go mod tidy 退出码 1）。扫描器输出：{scan_error}",
        )
        self.assertIn("go mod download", coverage["error"])
        # 连 go 都没能启动（exit_code 为空）时换一种说法。
        unstarted = parse_scanner_check_output("", scan_error + "\n", 1)
        unstarted["go_mod_tidy"] = {**failed, "exit_code": None, "error": "无法执行 go mod tidy：找不到 go"}
        self.assertIn("go mod tidy 未能执行", scanner_coverage(unstarted, {})["error"])
        # 整理通过或被跳过时，error 保持扫描器原文，不加说明。
        for status in ("passed", "skipped"):
            unchanged = parse_scanner_check_output("", scan_error + "\n", 1)
            unchanged["go_mod_tidy"] = {**failed, "status": status}
            self.assertEqual(scanner_coverage(unchanged, {})["error"], scan_error)
        plain = parse_scanner_check_output("", scan_error + "\n", 1)
        self.assertEqual(scanner_coverage(plain, {})["error"], scan_error)


# 假扫描器：backend/*.go 首行 "// SINK <ID>" 视为一个发送点，registered.txt 逐行列出已登记的 ID。
# 带 "// UNCLASSIFIED" 标记且试扫描临时分类里没有它的 ID 时，按扫描器格式在基线比较前失败；
# 其余输出格式与 egressscan -mode check 的漂移段一致，未登记即 "[新增]" 并以非零退出。
FAKE_SCANNER = """#!/bin/sh
rules=backend/cmd/egressscan/zz_preflight_scan_only_rules.go
missing=""
for f in backend/*.go; do
  id=$(sed -n 's|^// SINK ||p' "$f")
  [ -z "$id" ] && continue
  if grep -q '^// UNCLASSIFIED' "$f"; then
    if [ ! -f "$rules" ] || ! grep -qF "\\"$id\\"" "$rules"; then
      missing="$missing $id"
    fi
  fi
done
if [ -n "$missing" ]; then
  echo "扫描失败：$(echo $missing | wc -w | tr -d ' ') 条 sink 未匹配任何分类规则：" >&2
  for id in $missing; do echo "  - $id  (fake.Get @ backend:1)" >&2; done
  exit 1
fi
status=0
for f in backend/*.go; do
  id=$(sed -n 's|^// SINK ||p' "$f")
  [ -z "$id" ] && continue
  if ! grep -qxF "$id" registered.txt; then
    [ $status -eq 0 ] && echo "❌ 发送面相对基线发生漂移："
    echo "  [新增] $id  (fake.Do @ $f:1)"
    status=1
  fi
done
[ $status -eq 0 ] && echo "✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0"
exit $status
"""
FAKE_MAKEFILE = "egress-scanner-check:\n\t@sh scan.sh\n"
FORK_SINK = "fork.Base@backend/base.go#net_http_client_do#1"
UPSTREAM_SINK = "upstream.New@backend/new.go#net_http_client_do#1"


class UpstreamSinkScanTest(unittest.TestCase):
    """UM-13：-X ours 试扫描树在有冲突时仍能列出上游新增、尚未预先登记的发送点。"""

    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name) / "repo"
        self.root.mkdir()
        run(self.root, "git", "init", "-q", "-b", "main")
        run(self.root, "git", "config", "user.name", "Preflight Test")
        run(self.root, "git", "config", "user.email", "preflight@example.invalid")
        run(self.root, "git", "config", "commit.gpgsign", "false")
        files = {
            "Makefile": FAKE_MAKEFILE,
            "scan.sh": FAKE_SCANNER,
            "registered.txt": FORK_SINK + "\n",
            "backend/base.go": f"// SINK {FORK_SINK}\npackage base\n",
            f"{SCANNER_SOURCE_RELATIVE}/main.go": "package main\n",
            SCANNER_SUCCESSOR_RELATIVE: json.dumps({"schema_version": "x/v1", "from_sha256": "1" * 64, "to_sha256": "2" * 64}) + "\n",
            "conflict.txt": "base\n",
            "shared.txt": "base\n",
        }
        for relative, content in files.items():
            path = self.root / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content, encoding="utf-8")
        run(self.root, "git", "add", "--all")
        run(self.root, "git", "commit", "-q", "-m", "base")
        # 上游：与 fork 冲突的内容改动、修改 fork 已删除的文件，并新增一个发送点文件。
        run(self.root, "git", "checkout", "-q", "-b", "upstream")
        (self.root / "conflict.txt").write_text("upstream\n", encoding="utf-8")
        (self.root / "shared.txt").write_text("upstream change\n", encoding="utf-8")
        (self.root / "backend/new.go").write_text(f"// SINK {UPSTREAM_SINK}\npackage new\n", encoding="utf-8")
        run(self.root, "git", "add", "--all")
        run(self.root, "git", "commit", "-q", "-m", "upstream")
        self.upstream = run(self.root, "git", "rev-parse", "HEAD")
        # fork：同一行改成不同内容，并删除上游还在修改的文件。
        run(self.root, "git", "checkout", "-q", "main")
        (self.root / "conflict.txt").write_text("fork\n", encoding="utf-8")
        run(self.root, "git", "rm", "-q", "shared.txt")
        run(self.root, "git", "commit", "-q", "-am", "fork")

    def scan(self) -> dict:
        fork_head = run(self.root, "git", "rev-parse", "HEAD")
        work = Path(self.temporary.name) / f"work-{fork_head[:8]}"
        work.mkdir()
        return _preflight_upstream_sink_scan(self.root, fork_head, self.upstream, work, dict(os.environ))

    def test_lists_unregistered_upstream_sink_despite_conflicts(self) -> None:
        # 常规试合并在这里会因冲突停下（旧实现只标 deferred）；试扫描树照常得出结论。
        conflicted = subprocess.run(
            ["git", "merge-tree", "--write-tree", "main", self.upstream],
            cwd=self.root,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(conflicted.returncode, 0)
        parsed = self.scan()
        self.assertEqual(parsed["outcome"], "drift")
        self.assertEqual([item["scan_candidate_id"] for item in parsed["added"]], [UPSTREAM_SINK])
        # conflict.txt 由 -X ours 取 fork 侧；shared.txt 的修改／删除冲突按 fork 侧（已删除）处理。
        self.assertEqual(parsed["unresolved_conflict_count"], 1)
        coverage = scanner_coverage(parsed, {"status": "deferred"})
        self.assertEqual((coverage["status"], coverage["unregistered_added_count"]), ("blocked", 1))
        # 这个仓库没有 backend/go.mod：离线 go mod tidy 被跳过（也就不会去找本机的 go），并如实记入报告。
        skipped = {
            "status": "skipped",
            "argv": ["go", "mod", "tidy"],
            "exit_code": None,
            "changed": False,
            "reason": "试扫描树不含 backend/go.mod",
        }
        self.assertEqual(parsed["go_mod_tidy"], skipped)
        self.assertEqual(coverage["go_mod_tidy"], skipped)
        # 试扫描不改主仓库：工作树干净、临时 worktree 已移除。
        self.assertEqual(run(self.root, "git", "status", "--porcelain", "--untracked-files=all"), "")
        self.assertEqual(len(run(self.root, "git", "worktree", "list").splitlines()), 1)

    def test_registered_upstream_sink_passes(self) -> None:
        # 按报告在主干预先登记后重跑：不再阻断。
        with (self.root / "registered.txt").open("a", encoding="utf-8") as handle:
            handle.write(UPSTREAM_SINK + "\n")
        run(self.root, "git", "commit", "-q", "-am", "预先登记上游新增发送点")
        parsed = self.scan()
        self.assertEqual(parsed["outcome"], "passed")
        self.assertEqual(scanner_coverage(parsed, {"status": "deferred"})["status"], "passed")

    def test_unclassified_upstream_sink_is_listed_in_one_pass(self) -> None:
        # 上游再新增一个缺分类规则的发送点：第一轮在基线比较前失败，第二轮补临时分类后一次列全。
        referral = "upstream.Referral@backend/referral.go#reqv3_get#1"
        run(self.root, "git", "checkout", "-q", "upstream")
        (self.root / "backend/referral.go").write_text(
            f"// SINK {referral}\n// UNCLASSIFIED\npackage referral\n", encoding="utf-8"
        )
        run(self.root, "git", "add", "--all")
        run(self.root, "git", "commit", "-q", "-m", "upstream referral")
        self.upstream = run(self.root, "git", "rev-parse", "HEAD")
        run(self.root, "git", "checkout", "-q", "main")
        parsed = self.scan()
        self.assertEqual(parsed["temporarily_classified"], [referral])
        self.assertEqual([item["scan_candidate_id"] for item in parsed["unclassified"]], [referral])
        self.assertEqual(sorted(item["scan_candidate_id"] for item in parsed["added"]), sorted([referral, UPSTREAM_SINK]))
        coverage = scanner_coverage(parsed, {})
        self.assertEqual((coverage["status"], coverage["unregistered_added_count"]), ("blocked", 2))
        flags = {item["scan_candidate_id"]: item["missing_classification"] for item in coverage["unregistered_added_sinks"]}
        self.assertEqual(flags, {referral: True, UPSTREAM_SINK: False})
        self.assertEqual(run(self.root, "git", "status", "--porcelain", "--untracked-files=all"), "")

    def test_scan_only_rules_follow_scanner_digest(self) -> None:
        tree = Path(self.temporary.name) / "scan-tree"
        (tree / SCANNER_SOURCE_RELATIVE).mkdir(parents=True)
        (tree / SCANNER_SOURCE_RELATIVE / "main.go").write_text("package main\n", encoding="utf-8")
        (tree / SCANNER_SOURCE_RELATIVE / "main_test.go").write_text("package main\n", encoding="utf-8")
        successor = tree / SCANNER_SUCCESSOR_RELATIVE
        successor.parent.mkdir(parents=True)
        successor.write_text(json.dumps({"from_sha256": "1" * 64, "to_sha256": "2" * 64, "reason": "x"}), encoding="utf-8")
        identifier = "example.com/repo.*R.QueryEligibility@backend/repo/r.go#reqv3_get#1"
        _write_scan_only_rules(tree, [identifier])
        rules = (tree / SCAN_ONLY_RULES_RELATIVE).read_text(encoding="utf-8")
        self.assertIn(f"candidateExact: {json.dumps(identifier)}", rules)
        self.assertIn('persona: "out-of-scope"', rules)
        document = json.loads(successor.read_text(encoding="utf-8"))
        self.assertEqual(document["from_sha256"], "1" * 64)
        self.assertEqual(document["to_sha256"], _scanner_algorithm_digest(tree / SCANNER_SOURCE_RELATIVE))
        # 测试文件不计入扫描器算法摘要，与 egressscan 的 scannerAlgorithmDigest 一致。
        before = _scanner_algorithm_digest(tree / SCANNER_SOURCE_RELATIVE)
        (tree / SCANNER_SOURCE_RELATIVE / "other_test.go").write_text("package main\n", encoding="utf-8")
        self.assertEqual(before, _scanner_algorithm_digest(tree / SCANNER_SOURCE_RELATIVE))
        # 没有后继文件时从 bootstrap lock 取前序摘要。
        successor.unlink()
        lock = tree / "docs/egress/maintenance/bootstrap-inventory-lock.json"
        lock.write_text(json.dumps({"scanner_algorithm_sha256": "3" * 64}), encoding="utf-8")
        _write_scan_only_rules(tree, [identifier])
        created = json.loads(successor.read_text(encoding="utf-8"))
        self.assertEqual(created["from_sha256"], "3" * 64)
        self.assertEqual(created["schema_version"], "official-egress-scanner-algorithm-successor/v1")

    def test_missing_scanner_target_is_not_a_pass(self) -> None:
        (self.root / "Makefile").write_text("other:\n\t@true\n", encoding="utf-8")
        run(self.root, "git", "commit", "-q", "-am", "去掉扫描目标")
        parsed = self.scan()
        self.assertEqual(parsed["outcome"], "error")
        self.assertEqual(scanner_coverage(parsed, {})["status"], "failed")


# 假 go（POSIX sh）：只认 "mod tidy"，其余参数一律失败。每次调用把现场追加到 $FAKE_GO_LOG，并把当时看到的
# go.mod 存到 $FAKE_GO_SEEN；必须在 GOPROXY=off、GOSUMDB=off、GONOPROXY=none、GOVCS=*:off 下运行，否则视为
# 可能联网（GONOPROXY 不是 none 时，命中 GOPRIVATE 的私有模块会绕过 GOPROXY=off 直连）、非零退出。
# $FAKE_GO_MODE：ok（默认）给 go.mod 写入“已整理”标记并写出 go.sum；fail 模拟离线缺依赖；noop 什么也不改。
FAKE_GO = """#!/bin/sh
if [ "$1 $2" != "mod tidy" ]; then
  echo "fake go: 不支持的参数: $*" >&2
  exit 2
fi
echo "cwd=$(pwd) GOPROXY=$GOPROXY GOSUMDB=$GOSUMDB GONOPROXY=$GONOPROXY GOVCS=$GOVCS" >> "$FAKE_GO_LOG"
cp go.mod "$FAKE_GO_SEEN"
if [ "$GOPROXY" != "off" ] || [ "$GOSUMDB" != "off" ] || [ "$GONOPROXY" != "none" ] || [ "$GOVCS" != "*:off" ]; then
  echo "fake go: go mod tidy 必须离线运行（GOPROXY=off、GOSUMDB=off、GONOPROXY=none、GOVCS=*:off）" >&2
  exit 3
fi
case "$FAKE_GO_MODE" in
  fail)
    echo "go: example.com/newdep@v0.3.0: module lookup disabled by GOPROXY=off" >&2
    exit 1
    ;;
  noop)
    exit 0
    ;;
esac
grep -q '^// tidied$' go.mod || echo '// tidied' >> go.mod
echo 'example.com/newdep v0.3.0 h1:fake' > go.sum
exit 0
"""
# 带 go.mod 一致性检查的假扫描器：backend/go.mod 没有“已整理”标记时，按真实 go 工具链的措辞报
# "go: updates to go.mod needed" 并失败，复现 -X ours 拼出的 go.mod 让 make egress-scanner-check 得不出结论。
GO_MOD_CHECK = """if ! grep -q '^// tidied$' backend/go.mod; then
  echo "go: updates to go.mod needed; to update it:" >&2
  printf '\\tgo mod tidy\\n' >&2
  exit 1
fi
"""
FAKE_SCANNER_WITH_GO_MOD = FAKE_SCANNER.replace("#!/bin/sh\n", "#!/bin/sh\n" + GO_MOD_CHECK, 1)
GO_MOD_BASE = """module example.com/fake

go 1.27.0

require (
\texample.com/dep v1.0.0
\texample.com/other v1.0.0
)

replace example.com/other => ../other
"""


class UpstreamSinkScanGoModTidyTest(unittest.TestCase):
    """v0.2.17 合并预检的缺陷：-X ours 试扫描树的 backend/go.mod 被拼得不一致，扫描器得不出结论。

    fork 与上游都改了 go.mod 里同一行依赖版本（冲突块，-X ours 取 fork 侧），上游另在文件末尾新增一条
    依赖（非冲突区，带入上游改动）——拼出的 go.mod 既不是 fork 的也不是上游的。扫描前必须离线 go mod tidy。
    """

    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        base_dir = Path(self.temporary.name)
        self.root = base_dir / "repo"
        self.root.mkdir()
        # 假 go 放在仓库之外的 bin 目录，由 scan() 前置到传给被测函数的 PATH 里。
        bin_dir = base_dir / "bin"
        bin_dir.mkdir()
        (bin_dir / "go").write_text(FAKE_GO, encoding="utf-8")
        (bin_dir / "go").chmod(0o755)
        self.bin_dir = bin_dir
        self.go_log = base_dir / "go.log"
        self.go_seen = base_dir / "go-seen.mod"
        run(self.root, "git", "init", "-q", "-b", "main")
        run(self.root, "git", "config", "user.name", "Preflight Test")
        run(self.root, "git", "config", "user.email", "preflight@example.invalid")
        run(self.root, "git", "config", "commit.gpgsign", "false")
        files = {
            "Makefile": FAKE_MAKEFILE,
            "scan.sh": FAKE_SCANNER_WITH_GO_MOD,
            "registered.txt": FORK_SINK + "\n",
            "backend/base.go": f"// SINK {FORK_SINK}\npackage base\n",
            "backend/go.mod": GO_MOD_BASE,
            f"{SCANNER_SOURCE_RELATIVE}/main.go": "package main\n",
            SCANNER_SUCCESSOR_RELATIVE: json.dumps({"schema_version": "x/v1", "from_sha256": "1" * 64, "to_sha256": "2" * 64}) + "\n",
        }
        for relative, content in files.items():
            path = self.root / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content, encoding="utf-8")
        run(self.root, "git", "add", "--all")
        run(self.root, "git", "commit", "-q", "-m", "base")
        # 上游：依赖改到 v1.2.0（与 fork 冲突）、文件末尾新增一条依赖（无冲突），并新增一个发送点。
        run(self.root, "git", "checkout", "-q", "-b", "upstream")
        upstream_mod = GO_MOD_BASE.replace("example.com/dep v1.0.0", "example.com/dep v1.2.0")
        (self.root / "backend/go.mod").write_text(upstream_mod + "\nrequire example.com/newdep v0.3.0\n", encoding="utf-8")
        (self.root / "backend/new.go").write_text(f"// SINK {UPSTREAM_SINK}\npackage new\n", encoding="utf-8")
        run(self.root, "git", "add", "--all")
        run(self.root, "git", "commit", "-q", "-m", "upstream")
        self.upstream = run(self.root, "git", "rev-parse", "HEAD")
        # fork：同一行依赖改到 v1.1.0。
        run(self.root, "git", "checkout", "-q", "main")
        (self.root / "backend/go.mod").write_text(
            GO_MOD_BASE.replace("example.com/dep v1.0.0", "example.com/dep v1.1.0"), encoding="utf-8"
        )
        run(self.root, "git", "commit", "-q", "-am", "fork")

    def scan(self, *, mode: str = "ok") -> dict:
        fork_head = run(self.root, "git", "rev-parse", "HEAD")
        work = Path(tempfile.mkdtemp(prefix="work-", dir=self.temporary.name))
        env = {
            **os.environ,
            "PATH": f"{self.bin_dir}{os.pathsep}{os.environ.get('PATH', '')}",
            "FAKE_GO_MODE": mode,
            "FAKE_GO_LOG": str(self.go_log),
            "FAKE_GO_SEEN": str(self.go_seen),
            # 故意给出“联网”的代理与校验库：被测代码必须自己把 go mod tidy 钉成离线。
            "GOPROXY": "https://proxy.example.invalid",
            "GOSUMDB": "sum.example.invalid",
            # 再故意给出会让 go 绕过 GOPROXY 直连的私有模块设置（GOPRIVATE、GONOPROXY 都命中 example.invalid），
            # 以及放开的 VCS：同样必须被强制覆盖（实测 GOVCS=*:off 单独挡不住，要靠 GONOPROXY=none 断根）。
            "GOPRIVATE": "example.invalid",
            "GONOPROXY": "example.invalid",
            "GOVCS": "*:all",
        }
        self.caller_env = env
        return _preflight_upstream_sink_scan(self.root, fork_head, self.upstream, work, env)

    def assert_main_repository_untouched(self) -> None:
        self.assertEqual(run(self.root, "git", "status", "--porcelain", "--untracked-files=all"), "")
        self.assertEqual(len(run(self.root, "git", "worktree", "list").splitlines()), 1)

    def test_tidy_repairs_the_merged_go_mod_before_the_first_scan(self) -> None:
        parsed = self.scan()
        self.assertEqual(
            parsed["go_mod_tidy"],
            {"status": "passed", "argv": ["go", "mod", "tidy"], "exit_code": 0, "changed": True},
        )
        # 整理之后扫描得出结论，列出上游新增、尚未登记的发送点。
        self.assertEqual(parsed["outcome"], "drift")
        self.assertEqual([item["scan_candidate_id"] for item in parsed["added"]], [UPSTREAM_SINK])
        # 只整理一次，在试扫描树的 backend 目录，且无视调用方传入的联网设置、强制离线：代理与校验库关掉，
        # 命中 GOPRIVATE 的私有模块也不许绕过代理直连（GONOPROXY=none），VCS 一律禁用（GOVCS=*:off）。
        calls = self.go_log.read_text(encoding="utf-8").splitlines()
        self.assertEqual(len(calls), 1)
        self.assertRegex(
            calls[0],
            r"^cwd=\S*/upstream-sink-scan/backend GOPROXY=off GOSUMDB=off GONOPROXY=none GOVCS=\*:off$",
        )
        # 强制离线只作用于 go mod tidy 自己的 env 副本，不改调用方传入的 env（随后的扫描仍用调用方的 env）。
        self.assertEqual(self.caller_env["GOPROXY"], "https://proxy.example.invalid")
        self.assertEqual(self.caller_env["GONOPROXY"], "example.invalid")
        self.assertEqual(self.caller_env["GOVCS"], "*:all")
        # 整理时看到的是拼合后的 go.mod：冲突块取 fork 侧（v1.1.0），非冲突区带入上游新增的依赖。
        seen = self.go_seen.read_text(encoding="utf-8")
        self.assertIn("example.com/dep v1.1.0", seen)
        self.assertIn("require example.com/newdep v0.3.0", seen)
        self.assertNotIn("v1.2.0", seen)
        self.assertNotIn("// tidied", seen)
        coverage = scanner_coverage(parsed, {"status": "deferred"})
        self.assertEqual((coverage["status"], coverage["unregistered_added_count"]), ("blocked", 1))
        self.assertEqual(coverage["go_mod_tidy"], parsed["go_mod_tidy"])
        self.assertNotIn("error", coverage)
        self.assert_main_repository_untouched()

    def test_without_tidy_the_scan_has_no_verdict(self) -> None:
        """修复前的行为：不整理 go.mod，同一棵试扫描树上扫描器得不出结论（outcome=error）。"""

        skipped = {"status": "skipped", "argv": ["go", "mod", "tidy"], "exit_code": None, "changed": False, "reason": "测试关闭"}
        with mock.patch.object(workflow, "_preflight_go_mod_tidy", return_value=skipped):
            parsed = self.scan()
        self.assertEqual(parsed["outcome"], "error")
        self.assertIn("go: updates to go.mod needed", parsed["error"])
        self.assertEqual(scanner_coverage(parsed, {})["status"], "failed")
        self.assertFalse(self.go_log.exists())

    def test_tidy_failure_is_recorded_and_explains_the_scan_error(self) -> None:
        parsed = self.scan(mode="fail")
        tidy = parsed["go_mod_tidy"]
        self.assertEqual((tidy["status"], tidy["exit_code"], tidy["changed"]), ("failed", 1, False))
        self.assertEqual(tidy["argv"], ["go", "mod", "tidy"])
        self.assertIn("module lookup disabled by GOPROXY=off", tidy["error"])
        # 整理失败不抛异常、不中断：扫描照常进行，只是因 go.mod 没整理而得不出结论。
        self.assertEqual(parsed["outcome"], "error")
        self.assertIn("go: updates to go.mod needed", parsed["error"])
        coverage = scanner_coverage(parsed, {})
        self.assertEqual(coverage["status"], "failed")
        self.assertEqual(coverage["go_mod_tidy"], tidy)
        self.assertTrue(coverage["error"].startswith(GO_MOD_TIDY_FAILED_HINT), coverage["error"])
        self.assertIn("go mod download", coverage["error"])
        self.assertIn("go: updates to go.mod needed", coverage["error"])
        self.assert_main_repository_untouched()

    def test_tidy_failure_with_conclusive_scan_is_only_recorded(self) -> None:
        # fork 的 go.mod 本来就带“已整理”标记：扫描不依赖 go mod tidy，整理失败只记录，不影响结论。
        marked = "// tidied\n" + (self.root / "backend/go.mod").read_text(encoding="utf-8")
        (self.root / "backend/go.mod").write_text(marked, encoding="utf-8")
        run(self.root, "git", "commit", "-q", "-am", "fork 的 go.mod 已整理")
        parsed = self.scan(mode="fail")
        self.assertEqual(parsed["go_mod_tidy"]["status"], "failed")
        self.assertEqual(parsed["outcome"], "drift")
        coverage = scanner_coverage(parsed, {})
        self.assertEqual((coverage["status"], coverage["unregistered_added_count"]), ("blocked", 1))
        self.assertNotIn("error", coverage)
        self.assertEqual(coverage["go_mod_tidy"]["status"], "failed")
        # 登记上游新增发送点后重跑：扫描通过，整理失败仍只是记录。
        with (self.root / "registered.txt").open("a", encoding="utf-8") as handle:
            handle.write(UPSTREAM_SINK + "\n")
        run(self.root, "git", "commit", "-q", "-am", "预先登记上游新增发送点")
        parsed = self.scan(mode="fail")
        self.assertEqual(parsed["outcome"], "passed")
        coverage = scanner_coverage(parsed, {})
        self.assertEqual(coverage["status"], "passed")
        self.assertEqual(coverage["go_mod_tidy"]["status"], "failed")
        self.assertNotIn("error", coverage)
        self.assert_main_repository_untouched()

    def test_tidy_that_changes_nothing_is_reported_and_adds_no_hint(self) -> None:
        parsed = self.scan(mode="noop")
        self.assertEqual(
            parsed["go_mod_tidy"],
            {"status": "passed", "argv": ["go", "mod", "tidy"], "exit_code": 0, "changed": False},
        )
        # go.mod 没有被整理，扫描仍得不出结论；但整理本身成功，不能把根因说成整理失败。
        self.assertEqual(parsed["outcome"], "error")
        coverage = scanner_coverage(parsed, {})
        self.assertEqual(coverage["status"], "failed")
        self.assertNotIn("go mod tidy 失败", coverage["error"])
        self.assertEqual(coverage["error"], parsed["error"])

    def test_missing_go_binary_is_recorded_instead_of_raised(self) -> None:
        real_run_process = workflow.run_process

        def run_process_without_go(argv, **kwargs):
            if argv[0] == "go":
                raise FileNotFoundError(2, "No such file or directory", "go")
            return real_run_process(argv, **kwargs)

        with mock.patch.object(workflow, "run_process", side_effect=run_process_without_go):
            parsed = self.scan()
        tidy = parsed["go_mod_tidy"]
        self.assertEqual((tidy["status"], tidy["exit_code"], tidy["changed"]), ("failed", None, False))
        self.assertIn("无法执行 go mod tidy", tidy["error"])
        self.assertEqual(parsed["outcome"], "error")
        self.assertIn("go mod tidy 未能执行", scanner_coverage(parsed, {})["error"])
        self.assert_main_repository_untouched()


# 预检里 go 命令共用的离线环境强制值。原因与实测见 workflow._preflight_go_mod_tidy 的 docstring：命中 GOPRIVATE／
# GONOPROXY 的私有模块会绕过 GOPROXY=off 直连，靠 GONOPROXY=none（必须非空，空串会回落到 go env -w 配置）断根；
# GOVCS=*:off 对未知域名在 go-import 元数据探测之后才生效，单独挡不住，只作兜底。
FORCED_GO_OFFLINE_ENV = {"GOPROXY": "off", "GOSUMDB": "off", "GONOPROXY": "none", "GOVCS": "*:off"}
# 故意让进程环境带上会破坏离线保证的值：联网的代理与校验库、命中私有模块的 GOPRIVATE／GONOPROXY、放开的 GOVCS、
# 允许自动下载工具链的 GOTOOLCHAIN。预检公共 env 必须把它们强制覆盖。
HOSTILE_PROCESS_ENV = {
    "GOPROXY": "https://proxy.example.invalid",
    "GOSUMDB": "sum.example.invalid",
    "GOPRIVATE": "example.invalid",
    "GONOPROXY": "example.invalid",
    "GOVCS": "*:all",
    "GOTOOLCHAIN": "auto",
}


class PreflightGoOfflineEnvTest(unittest.TestCase):
    """用 mock 的 run_process 捕获 env：go mod tidy 与 _preflight_check 默认 env 都强制 go 命令离线。"""

    def test_go_mod_tidy_forces_offline_env_on_a_copy_of_the_callers_env(self) -> None:
        finished = subprocess.CompletedProcess([], 0, "", "")
        with tempfile.TemporaryDirectory() as directory:
            scan_tree = Path(directory)
            (scan_tree / "backend").mkdir()
            (scan_tree / "backend/go.mod").write_text("module example.com/fake\n\ngo 1.27.0\n", encoding="utf-8")
            caller_env = {"PATH": os.environ.get("PATH", ""), "GOFLAGS": "-mod=mod", **HOSTILE_PROCESS_ENV}
            before = dict(caller_env)
            with mock.patch.object(workflow, "run_process", return_value=finished) as run_process:
                result = workflow._preflight_go_mod_tidy(scan_tree, caller_env)
        self.assertEqual(result["status"], "passed")
        env = run_process.call_args.kwargs["env"]
        # 四个变量全部被强制成离线值，无论调用方传了什么。
        self.assertEqual({name: env[name] for name in FORCED_GO_OFFLINE_ENV}, FORCED_GO_OFFLINE_ENV)
        # 其余变量原样带上（包括调用方的 GOPRIVATE：不删用户的变量，靠 GONOPROXY=none 压过它）。
        self.assertEqual((env["GOPRIVATE"], env["GOFLAGS"]), ("example.invalid", "-mod=mod"))
        # 只作用于自己的副本，不改调用方传入的 env。
        self.assertEqual(caller_env, before)

    def test_preflight_check_default_env_is_offline_even_if_process_env_is_not(self) -> None:
        finished = subprocess.CompletedProcess([], 0, "ok\n", "")
        with tempfile.TemporaryDirectory() as directory, mock.patch.dict(os.environ, HOSTILE_PROCESS_ENV), mock.patch.object(
            workflow, "run_process", return_value=finished
        ) as run_process:
            result = workflow._preflight_check("go-build", ["go", "build", "./..."], Path(directory))
        self.assertEqual(result["status"], "passed")
        env = run_process.call_args.kwargs["env"]
        self.assertEqual({name: env[name] for name in FORCED_GO_OFFLINE_ENV}, FORCED_GO_OFFLINE_ENV)
        self.assertEqual((env["GOTOOLCHAIN"], env["GIT_TERMINAL_PROMPT"]), ("local", "0"))
        self.assertEqual(env["PYTHONDONTWRITEBYTECODE"], "1")
        self.assertEqual(env["GOPRIVATE"], "example.invalid")


class RunPreflightOfflineEnvTest(CoveredTagsFixture):
    """经 run_preflight 端到端：offline_env 强制离线，并原样交给所有会跑 go 的预检环节。"""

    def test_every_go_consumer_receives_the_forced_offline_env(self) -> None:
        request = {
            "plan_id": "preflight-offline-env",
            "repository": {"managed_ref": "refs/heads/main"},
            "upstream": self.upstream(tag="v1.0.1"),
            "gates": [],
        }
        request_path = self.root.parent / "request.json"
        request_path.write_text(json.dumps(request) + "\n", encoding="utf-8")
        captured: dict[str, dict[str, str]] = {}

        def spy_sink_scan(_root, _fork_head, _upstream_commit, _temporary_root, env):
            captured["sink_scan"] = env
            raise UpstreamMergeError("测试仓库不包含扫描器")

        def spy_secret_scan(_root, fork_head, _gates, _temporary_root, env):
            captured["secret_scan"] = env
            return {
                "status": "passed",
                "method": "测试替身",
                "gate_id": "10-secret-scan",
                "source_commit": fork_head,
                "exit_code": 0,
            }

        def spy_snapshot(*_args, **kwargs):
            captured.setdefault("snapshot", kwargs["env"])
            raise UpstreamMergeError("测试仓库不包含扫描器")

        with mock.patch.dict(os.environ, HOSTILE_PROCESS_ENV), mock.patch.object(
            workflow, "load_request", return_value=request
        ), mock.patch.object(workflow, "_preflight_upstream_sink_scan", side_effect=spy_sink_scan), mock.patch.object(
            workflow, "_preflight_secret_scan", side_effect=spy_secret_scan
        ), mock.patch.object(workflow, "run_egress_snapshot", side_effect=spy_snapshot), mock.patch.object(
            workflow, "tool_bundle_disturbance", return_value={"status": "passed", "changed_paths": []}
        ):
            workflow.run_preflight(request_path, self.root)
        self.assertEqual(set(captured), {"sink_scan", "secret_scan", "snapshot"})
        for consumer, env in captured.items():
            with self.subTest(consumer=consumer):
                self.assertEqual({name: env[name] for name in FORCED_GO_OFFLINE_ENV}, FORCED_GO_OFFLINE_ENV)
                self.assertEqual((env["GOTOOLCHAIN"], env["GIT_TERMINAL_PROMPT"]), ("local", "0"))
                self.assertEqual(env["PYTHONDONTWRITEBYTECODE"], "1")
                # 进程环境里的 GOPRIVATE 原样保留：靠强制 GONOPROXY=none 压过它，不去删用户的变量。
                self.assertEqual(env["GOPRIVATE"], "example.invalid")
        # 三个环节拿到的是同一份 offline_env，不是各自拼的。
        self.assertIs(captured["secret_scan"], captured["sink_scan"])
        self.assertIs(captured["snapshot"], captured["sink_scan"])


class DefaultDiagnosticHardeningTest(unittest.TestCase):
    """C1 默认诊断防假绿与受限伴生错误归并测试。"""

    def test_three_false_green_negatives_and_two_stale_cases_are_blocked(self) -> None:
        # 反例 1：仅有 syntax_fallback_files，在默认诊断中必须阻断（failed），不得降级 passed。
        only_fallback = parse_scanner_check_output(
            '❌ 发送面相对基线发生漂移：\n  [变更] [基线元数据] syntax_fallback_files: "" → "darwin/arm64:backend/a.go"\n',
            "",
            1,
        )
        cov = scanner_coverage(only_fallback, {})
        self.assertEqual(cov["status"], "failed")
        self.assertIn("syntax_fallback_files", cov["error"])

        # 反例 2：元数据漂移混入未知错误，必须判 error/failed。
        mixed_unknown = parse_scanner_check_output(
            '  [变更] [基线元数据] packages_loaded: "900" → "912"\n',
            "unexpected fatal panic inside analyzer\n",
            1,
        )
        self.assertEqual(mixed_unknown["outcome"], "error")
        self.assertEqual(scanner_coverage(mixed_unknown, {})["status"], "failed")

        # 反例 3：退出 0 且成功行夹带未识别错误，必须判 error/failed。
        zero_with_extra = parse_scanner_check_output(
            "✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0\n",
            "WARNING: hidden failure line\n",
            0,
        )
        self.assertEqual(zero_with_extra["outcome"], "error")
        self.assertEqual(scanner_coverage(zero_with_extra, {})["status"], "failed")

        # 反例 4：仅报部分组缺失，必须阻断（failed）。
        partial_group = parse_scanner_check_output(
            "❌ 发送面相对基线发生漂移：\n"
            "  [变更] upstream-v0232-additions 上游新增发送点只出现 3/5 条：合并前必须全部缺失、合并后必须全部出现\n",
            "",
            1,
        )
        cov_partial = scanner_coverage(partial_group, {})
        self.assertEqual(cov_partial["status"], "failed")
        self.assertIn("部分组", cov_partial["error"])

        # 反例 5：仅报陈旧基础设施豁免，必须阻断（failed）。
        stale_ex = parse_scanner_check_output(
            "❌ 发送面相对基线发生漂移：\n"
            "  [变更] github.com/Wei-Shaw/sub2api/internal/service.*ContentModerationService.moderationHTTPClient@backend/internal/service/content_moderation.go#factory_httpclient_pool#1  post-bootstrap 基础设施豁免已陈旧\n",
            "",
            1,
        )
        cov_stale = scanner_coverage(stale_ex, {})
        self.assertEqual(cov_stale["status"], "failed")
        self.assertIn("陈旧基础设施豁免", cov_stale["error"])

    def test_restricted_companion_empty_endpoint_collapse_and_trial_attribution(self) -> None:
        from tools.upstream_merge.preflight_report import trial_scanner_coverage

        cid = "github.com/Wei-Shaw/sub2api/internal/repository.*upstreamRequestGzipTransport.RoundTrip@backend/internal/repository/http_upstream_gzip_request.go#roundtripper_roundtrip#1"
        mod_cid = "github.com/Wei-Shaw/sub2api/internal/service.*ContentModerationService.moderationHTTPClient@backend/internal/service/content_moderation.go#factory_httpclient_pool#1"
        first_stderr = (
            "扫描失败：1 条 sink 未匹配任何分类规则：\n"
            f"  - {cid}  ((net/http.RoundTripper).RoundTrip @ backend/internal/repository/http_upstream_gzip_request.go:32)\n\n"
            "1 条分类结果不完整：\n"
            f'  - {cid}：endpoint_evidence 非法: ""\n'
        )
        first = parse_scanner_check_output("", first_stderr, 2)
        second_stdout = (
            "❌ 发送面相对基线发生漂移：\n"
            f"  [新增] {cid}  (RoundTrip)\n"
            f"  [变更] {mod_cid}  post-bootstrap 基础设施豁免已陈旧\n"
            '  [变更] [基线元数据] syntax_fallback_files: "" → "darwin/arm64:backend/a.go"\n'
        )
        second = parse_scanner_check_output(second_stdout, "", 1)
        second["unclassified"] = first["unclassified"]
        second["before_temporary_classification"] = first
        second["temporarily_classified"] = [cid]
        second["unresolved_conflict_count"] = 3

        # 1. 首轮精确未分类 ID 的伴生空 endpoint_evidence 在次轮消失后被归并到 collapsed_companion_problems，
        # 不再阻塞在 classification_problems；但未分类本身仍保留在 unregistered_added_sinks，
        # 且默认拼树的 syntax_fallback 与陈旧豁免仍使默认诊断为 failed。
        diag = scanner_coverage(second, {"status": "not_run"})
        self.assertEqual(diag["classification_problems"], [])
        self.assertEqual(len(diag["collapsed_companion_problems"]), 1)
        self.assertEqual(diag["status"], "failed")
        self.assertEqual(len(diag["unclassified_sinks"]), 1)

        # 2. 同轮 F/C 原始快照均无类型回退，且 mod_cid 在 F 和 C 中均保留、cid 不在 C 中 -> 定型树干净通过且附逐项归因证明。
        clean_trial = parse_scanner_check_output("✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=0，1A 基础设施=0\n", "", 0)
        mod_rec = {"scan_candidate_id": mod_cid, "persona": "out-of-scope", "line_hint": 10}
        fork_snap = {"sinks": [mod_rec], "syntax_fallback_files": []}
        trial_snap = {"sinks": [{**mod_rec, "line_hint": 15}], "syntax_fallback_files": []}
        cov = trial_scanner_coverage(
            diag,
            {"commit": "a" * 40, "tree": "b" * 40},
            clean_trial,
            None,
            candidate_merge={"status": "computed"},
            fork_snapshot=fork_snap,
            trial_snapshot=trial_snap,
        )
        self.assertEqual(cov["status"], "passed", cov.get("error"))
        self.assertEqual(cov["default_diagnostic_attribution"]["status"], "attributed_to_default_merge_only")
        kinds = {item["kind"] for item in cov["default_diagnostic_attribution"]["proofs"]}
        self.assertEqual(kinds, {"default_only_stale_exemption", "default_only_syntax_fallback"})

        # 3. 若 F/C 快照中 mod_cid 并未保留，无法证明属默认拼树特有 -> 必须继续阻断。
        cov_missing = trial_scanner_coverage(
            diag,
            {"commit": "a" * 40, "tree": "b" * 40},
            clean_trial,
            None,
            candidate_merge={"status": "computed"},
            fork_snapshot=fork_snap,
            trial_snapshot={"sinks": [], "syntax_fallback_files": []},
        )
        self.assertEqual(cov_missing["status"], "failed")
        self.assertIn("陈旧豁免无法由同轮 F/C 快照证明保留", cov_missing["error"])

        # 4. 非精确未分类 ID 引起的分类问题（真实冲突）绝不被归并。
        real_conflict_first = parse_scanner_check_output(
            "",
            "扫描失败：1 条 sink 未匹配任何分类规则：\n"
            f"  - {cid}  (RoundTrip)\n"
            "1 条分类结果不完整：\n"
            '  - another.RealConflict@backend/x.go#do#1：endpoint_evidence 非法: ""\n',
            2,
        )
        second_with_real = {**second, "before_temporary_classification": real_conflict_first}
        diag_real = scanner_coverage(second_with_real, {"status": "not_run"})
        self.assertEqual(len(diag_real["classification_problems"]), 1)
        cov_real = trial_scanner_coverage(
            diag_real,
            {"commit": "a" * 40, "tree": "b" * 40},
            clean_trial,
            None,
            fork_snapshot=fork_snap,
            trial_snapshot=trial_snap,
        )
        self.assertEqual(cov_real["status"], "failed")

    def test_real_egressscan_drift_and_unclassified_boilerplate_lines(self) -> None:
        # C1 回归：完整复现 backend/cmd/egressscan/main.go:878-879 与 classify.go:904 固定说明行，
        # 验证不被误判为 outcome="error"，且混入任意未知错误行仍立即判 error 阻断。
        real_drift_stdout = (
            "❌ 发送面相对基线发生漂移：\n"
            "  [新增] github.com/Wei-Shaw/sub2api/internal/pkg/websearch.*ExaProvider.Search"
            "@backend/internal/pkg/websearch/exa.go#net_http_client_do#1  ((*net/http.Client).Do @ backend/internal/pkg/websearch/exa.go:60)\n"
            "  [消失] github.com/Wei-Shaw/sub2api/internal/service.*UpstreamBillingProbeService.probeLoadedAccount"
            "@backend/internal/service/upstream_billing_probe.go#facade_http_upstream_do_tls#1  ((github.com/Wei-Shaw/sub2api/internal/service.HTTPUpstream).DoWithTLS)\n"
            "\n"
            "bootstrap_commit 之后新增的裸 sink 禁止进入 legacy，必须立即失败。\n"
            "仅 pre-bootstrap 遗漏可进入受审补录清单，并须通过 replay 证明其在锚点提交中已存在。\n"
        )
        real_drift_stderr = "exit status 1\nmake: *** [egress-scanner-check] Error 1\n"
        parsed_drift = parse_scanner_check_output(real_drift_stdout, real_drift_stderr, 2)
        self.assertEqual(parsed_drift["outcome"], "drift", parsed_drift)
        self.assertEqual(parsed_drift["unrecognized_lines"], [])
        self.assertEqual(len(parsed_drift["added"]), 1)
        self.assertEqual(len(parsed_drift["removed"]), 1)

        # 混入未知错误行必须判 error 阻断
        drift_with_unknown = parse_scanner_check_output(
            real_drift_stdout,
            "扫描失败：加载构建上下文 darwin/arm64: missing go.sum entry\n" + real_drift_stderr,
            2,
        )
        self.assertEqual(drift_with_unknown["outcome"], "error")
        self.assertIn("加载构建上下文", drift_with_unknown["error"])

        real_unclassified_stderr = (
            "扫描失败：1 条 sink 未匹配任何分类规则：\n"
            "  - github.com/Wei-Shaw/sub2api/internal/pkg/websearch.*ExaProvider.Search"
            "@backend/internal/pkg/websearch/exa.go#net_http_client_do#1  ((*net/http.Client).Do @ backend/internal/pkg/websearch/exa.go:60)\n"
            "\n"
            "新增发送点必须在 cmd/egressscan/classify.go 显式登记。\n"
            "in-scope 必须用 funcExact 精确到函数：多平台共用文件里，文件级通配会产生错误绑定。\n"
            "exit status 1\n"
            "make: *** [egress-scanner-check] Error 1\n"
        )
        parsed_unclassified = parse_scanner_check_output("", real_unclassified_stderr, 2)
        self.assertEqual(parsed_unclassified["outcome"], "scan_failed", parsed_unclassified)
        self.assertEqual(parsed_unclassified["unrecognized_lines"], [])
        self.assertEqual(len(parsed_unclassified["unclassified"]), 1)

        # 未分类失败中混入未知错误行必须判 error 阻断
        unclassified_with_unknown = parse_scanner_check_output(
            "",
            real_unclassified_stderr + "unexpected panic or compiler failure\n",
            2,
        )
        self.assertEqual(unclassified_with_unknown["outcome"], "error")
        self.assertIn("unexpected panic", unclassified_with_unknown["error"])


if __name__ == "__main__":
    unittest.main()
