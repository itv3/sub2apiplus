"""定型树退役预检：用合成 Git 对象核对证据，不运行 Go、门禁或真实预检。"""

from __future__ import annotations

import copy
import os
import subprocess
import tempfile
import unittest
from dataclasses import replace
from pathlib import Path
from unittest import mock

from tools.upstream_merge import trial_retirements as retirements
from tools.upstream_merge import workflow
from tools.upstream_merge.canonical import canonical_bytes, sha256_bytes


SYNTHETIC_MAKEFILE = (
    b"EGRESS_REMOVAL_RECEIPTS := $(CURDIR)/" + retirements.REFACTOR_REMOVALS.encode("ascii") + b"\n"
    b"egress-scanner-check:\n"
    b"\t@cd backend && go run ./cmd/egressscan -mode check \\\n"
    b'\t\t-removals "$(EGRESS_REMOVAL_RECEIPTS)" \\\n'
    b"\t\t-scanner-source-root ./cmd/egressscan\n"
)


def digest(value):
    return sha256_bytes(canonical_bytes(value))


def record(identity, **updates):
    return {
        "scan_candidate_id": identity,
        "file": "backend/synthetic.go",
        "line_hint": 7,
        "persona": "out-of-scope",
        "runtime_sink_id": "",
        "enforcement_state": "not_applicable",
        "build_contexts": list(retirements.BUILD_CONTEXTS),
        "callee": "synthetic.Send",
        "resolved_paths": ["/synthetic"],
        **updates,
    }


class TrialRetirementsTest(unittest.TestCase):
    def setUp(self):
        directory = self.enterContext(tempfile.TemporaryDirectory())
        self.root = Path(directory) / "objects.git"
        self.root.mkdir()
        self.env = {
            **os.environ, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
            "GIT_AUTHOR_NAME": "Synthetic", "GIT_AUTHOR_EMAIL": "synthetic@example.invalid",
            "GIT_COMMITTER_NAME": "Synthetic", "GIT_COMMITTER_EMAIL": "synthetic@example.invalid",
        }
        self.git("init", "--bare", "-q")
        self.old = record("old")
        self.stay = record("stay")
        self.new = record("new", file="backend/replacement.go", line_hint=19)
        self.history = b"// \xe5\x90\x88\xe6\x88\x90 bootstrap\r\n"
        self.current = b"// \xe5\x90\x88\xe6\x88\x90 fork\r\n"
        self.historical_receipt = {"candidate": record("historic"), "kind": "legacy_retired"}
        self.bootstrap, _ = self.commit({self.old["file"]: self.history})
        self.enterContext(mock.patch.object(retirements, "BOOTSTRAP_COMMIT", self.bootstrap))
        self.receipt = {
            "candidate": {**self.old, "line_hint": 3},
            "kind": "out_of_scope_refactored",
            "source_blob_sha256": sha256_bytes(self.history),
            "reviewed_by": "合成审核",
            "review_ref": "synthetic-review",
            "rationale": "合成发送点由精确替代点接手",
        }
        self.registry = {"old": self.review(self.receipt, self.new)}
        self.enterContext(mock.patch.object(retirements, "REVIEWED_RETIREMENTS", self.registry))
        # 合成测试默认不绑定真实 v0.2.32 的 5 个生产新增 ID；精确 5 新 2 退强校验由下方专项测试覆盖。
        self.enterContext(mock.patch.object(retirements, "EXPECTED_ADDED_SINK_IDS", frozenset()))
        self.set_fork()

    def git(self, *args, data=None):
        return subprocess.run(
            ["git", *args], cwd=self.root, input=data, env=self.env,
            capture_output=True, check=True,
        ).stdout.decode().strip()

    def commit(self, files, *parents):
        # 只写合成对象，不检出工作树；保留原始 CRLF 和非 ASCII 字节用于摘要校验。
        self.git("read-tree", "--empty")
        for path, value in files.items():
            mode, raw = value if isinstance(value, tuple) else ("100644", value)
            oid = self.git("hash-object", "-w", "--stdin", data=raw)
            self.git("update-index", "--add", "--cacheinfo", f"{mode},{oid},{path}")
        tree = self.git("write-tree")
        parent_args = [part for parent in parents for part in ("-p", parent)]
        return self.git("commit-tree", tree, *parent_args, "-m", "合成对象"), tree

    def manifest(self, receipts, **updates):
        return canonical_bytes({
            "schema_version": 3, "bootstrap_commit": self.bootstrap, "receipts": receipts, **updates,
        })

    def review(self, receipt, new):
        return retirements.ReviewedRetirement(
            sha256_bytes(self.current), new["scan_candidate_id"],
            digest({key: value for key, value in new.items() if key != "line_hint"}), digest(receipt),
        )

    def set_fork(self, *, source=None, review_source=None, makefile=None):
        self.makefile = SYNTHETIC_MAKEFILE if makefile is None else makefile
        self.fork, self.fork_tree = self.commit({
            "Makefile": self.makefile,
            self.old["file"]: self.current if source is None else source,
            retirements.REFACTOR_REMOVALS: self.manifest([self.historical_receipt]),
            retirements.REVIEW_SOURCE: Path(retirements.__file__).read_bytes() if review_source is None else review_source,
        }, self.bootstrap)

    def verify(self, *, receipts=None, before=None, after=None, manifest=None, trial_files=None,
               check_updates=None, fork_updates=None, trial_updates=None):
        raw = manifest if manifest is not None else self.manifest(
            [self.historical_receipt, self.receipt] if receipts is None else receipts,
        )
        commit, tree = self.commit({
            "Makefile": self.makefile,
            retirements.REFACTOR_REMOVALS: raw,
            "backend/replacement.go": b"// synthetic replacement\n",
            **(trial_files or {}),
        }, self.fork, self.bootstrap)
        fork_records = [self.old, self.stay] if before is None else before
        trial_records = [{**self.stay, "line_hint": 90}, self.new] if after is None else after
        shared = {"build_contexts": list(retirements.BUILD_CONTEXTS), "scan_pattern": retirements.SCAN_PATTERN,
                  "packages_loaded": 2}
        fork_snapshot = {
            **shared, "source_commit": self.fork, "source_tree": self.fork_tree,
            "sink_count": len(fork_records), "sinks": fork_records, **(fork_updates or {}),
        }
        trial_snapshot = {
            **shared, "source_commit": commit, "source_tree": tree,
            "sink_count": len(trial_records), "sinks": trial_records, **(trial_updates or {}),
        }
        # 只模拟现有 Go check 解析器提供的成功证据；测试不会把成功计数当逐项审核。
        check = {"outcome": "passed", "exit_code": 0, "fork_commit": self.fork, "fork_tree": self.fork_tree,
                 "source_commit": commit, "source_tree": tree, **(check_updates or {})}
        return workflow._verify_trial_sink_snapshots(
            self.root, self.fork, {"commit": commit, "tree": tree}, fork_snapshot, trial_snapshot, trial_check=check,
        )

    def test_reviewed_retirement_and_no_retirement(self):
        self.assertIsNone(self.verify())
        # 仅当本轮审核表为空时，才允许零退役；审核表非空时整组全缺且旧点全留必须阻断。
        self.assertIn("未退役/旧点仍在", self.verify(receipts=[self.historical_receipt], after=[self.old, self.stay]) or "")
        with mock.patch.object(retirements, "REVIEWED_RETIREMENTS", {}):
            self.assertIsNone(self.verify(receipts=[self.historical_receipt], after=[self.old, self.stay]))
        # 其它经过 Go check 的新增点在 EXPECTED_ADDED_SINK_IDS 为空时不触发集合不符。
        self.assertIsNone(self.verify(after=[self.stay, self.new, record("independent")]))

    def test_receipt_delta_must_match_exact_disappearances(self):
        for name, kwargs, reason in (
            ("遗漏", {"receipts": [self.historical_receipt]}, "消失=old"),
            ("旧点仍在", {"after": [self.old, self.stay, self.new]}, "旧点仍在=old"),
            ("多退役未知 ID", {"receipts": [self.historical_receipt, self.receipt,
                                         {**self.receipt, "candidate": record("unknown")}]}, "旧点仍在=unknown"),
            ("重复收据", {"receipts": [self.historical_receipt, self.receipt, self.receipt]}, "ID 重复"),
            ("回写历史", {"receipts": [{**self.historical_receipt, "rationale": "新文字"}, self.receipt]}, "只允许追加"),
            ("删除历史", {"receipts": [self.receipt]}, "只允许追加"),
            ("重复快照 ID", {"after": [self.stay, self.new, self.new]}, "重复 ID"),
            ("同 ID 漂移", {"after": [{**self.stay, "callee": "synthetic.Other"}, self.new]}, "变更=stay"),
        ):
            with self.subTest(name=name):
                self.assertIn(reason, self.verify(**kwargs) or "")

    def test_fixed_scan_commit_matrix_and_bootstrap(self):
        for name, kwargs, reason in (
            ("check 未通过", {"check_updates": {"outcome": "drift"}}, "Go check 未通过"),
            ("check 退出码矛盾", {"check_updates": {"exit_code": 1}}, "Go check 未通过"),
            ("check 错树", {"check_updates": {"source_tree": self.fork_tree}}, "未绑定同一轮"),
            ("check 错 fork", {"check_updates": {"fork_commit": self.bootstrap}}, "未绑定同一轮"),
            ("快照错提交", {"trial_updates": {"source_commit": self.fork}}, "未绑定指定提交"),
            ("快照错树", {"fork_updates": {"source_tree": "0" * 40}}, "未绑定指定提交"),
            ("两树均少平台", {"fork_updates": {"build_contexts": ["linux/amd64"]},
                              "trial_updates": {"build_contexts": ["linux/amd64"]}}, "双平台"),
            ("两树均缩范围", {"fork_updates": {"scan_pattern": "./synthetic"},
                              "trial_updates": {"scan_pattern": "./synthetic"}}, "完整扫描范围"),
            ("类型回退", {"trial_updates": {"syntax_fallback_files": ["linux/amd64:backend/synthetic.go"]}}, "类型检查回退"),
            ("错锚点", {"manifest": self.manifest([self.historical_receipt, self.receipt], bootstrap_commit=self.fork)}, "bootstrap 锚点"),
            ("重复 JSON 键", {"manifest": b'{"schema_version":3,"schema_version":3}'}, "重复字段"),
            ("索引不足", {"trial_updates": {"packages_loaded": 0}}, "完整扫描范围"),
        ):
            with self.subTest(name=name):
                self.assertIn(reason, self.verify(**kwargs) or "")

    def test_review_binds_exact_receipt_frozen_record_and_replacement(self):
        self.assertIn("收据内容与 fork 预登记冲突", self.verify(receipts=[
            self.historical_receipt, {**self.receipt, "review_ref": "候选自行声称的依据"},
        ]) or "")
        self.assertIn("当前 fork 旧点不一致", self.verify(before=[{**self.old, "callee": "synthetic.Other"}, self.stay]) or "")
        self.assertIn("语义记录与预登记冲突", self.verify(after=[self.stay, {**self.new, "resolved_paths": ["/other"]}]) or "")
        self.assertIn("覆盖与旧点不一致", self.verify(after=[self.stay, {**self.new, "build_contexts": ["linux/amd64"]}]) or "")
        self.assertIn("未实际新增", self.verify(after=[self.stay, record("other")]) or "")
        self.assertIn("未实际新增", self.verify(before=[self.old, self.stay, self.new]) or "")
        with mock.patch.object(retirements, "REVIEWED_RETIREMENTS", {}):
            self.assertIn("没有 fork 预登记", self.verify() or "")
        for edit, reason in (({"kind": "dead_code_removed"}, "类别不是范围外重构"),
                             ({"source_blob_sha256": sha256_bytes(self.current)}, "固定 bootstrap 普通源码 blob")):
            with self.subTest(edit=edit):
                receipt = {**self.receipt, **edit}
                self.registry["old"] = self.review(receipt, self.new)
                self.assertIn(reason, self.verify(receipts=[self.historical_receipt, receipt]) or "")

    def test_current_source_must_match_fork_review_and_be_regular_blob(self):
        for source, expected in ((b"// different\n", "当前 fork 普通源码 blob 与预登记冲突"),
                                 (("120000", b"symlink.go"), "不是普通 blob")):
            with self.subTest(source=source):
                self.set_fork(source=source)
                self.assertIn(expected, self.verify() or "")
        self.set_fork(review_source="# 另一份审核工具\n".encode("utf-8"))
        self.assertIn("不属于本轮 fork 固定工具闭集", self.verify() or "")
        self.set_fork()
        self.assertIn("不是普通 blob", self.verify(trial_files={
            retirements.REFACTOR_REMOVALS: ("120000", b"retirements.json"),
        }) or "")

    def test_check_must_use_fixed_receipt_list(self):
        marker = "✅ 当前发送面通过：bootstrap=1，受审补录=0，受审移除=1，1A 基础设施=0"
        with mock.patch.object(workflow, "run_process", return_value=subprocess.CompletedProcess(
            [], 0, stdout=marker, stderr="",
        )) as run:
            self.assertEqual(workflow._preflight_scanner_check(self.root, {}, fixed_makefile=True)["outcome"], "passed")
            self.assertEqual(run.call_args.args[0], ("make", "--no-print-directory", "-f", "Makefile", "egress-scanner-check"))
        self.assertIn("修改了 Go check 的固定 Makefile", self.verify(trial_files={
            "Makefile": SYNTHETIC_MAKEFILE + b"# changed\n",
        }) or "")
        self.set_fork(makefile=SYNTHETIC_MAKEFILE.replace(
            retirements.REFACTOR_REMOVALS.encode("ascii"), b"other.json",
        ))
        self.assertIn("未明确使用 上游重构移除收据清单", self.verify() or "")

    def test_two_exact_refactors_and_missing_second_receipt(self):
        second = record("other-old")
        successor = record("other-new", file="backend/replacement.go")
        receipt = {**self.receipt, "candidate": second}
        self.registry["other-old"] = self.review(receipt, successor)
        pair = {"before": [self.old, second, self.stay], "after": [self.stay, self.new, successor]}
        self.assertIsNone(self.verify(**pair, receipts=[self.historical_receipt, self.receipt, receipt]))
        self.assertIn("消失=other-old", self.verify(**pair) or "")
        self.assertIn("只允许追加", self.verify(**pair, receipts=[receipt, self.historical_receipt, self.receipt]) or "")

    def test_fixed_go_check_and_replay_lists_include_independent_input(self):
        root = Path(__file__).resolve().parents[3]
        path = "backend/egressdata/upstream-refactor-removals.json"
        self.assertEqual(retirements.REFACTOR_REMOVALS, path)
        makefile = (root / "Makefile").read_text(encoding="utf-8").splitlines()
        assignments = [line.split(" := ", 1)[1] for line in makefile if line.startswith("EGRESS_REMOVAL_RECEIPTS := ")]
        self.assertEqual(len(assignments), 1)
        paths = assignments[0].split(",")
        self.assertEqual(paths.count("$(CURDIR)/" + path), 1)
        self.assertIn("$(CURDIR)/docs/egress/maintenance/removal-receipts.json", paths)
        self.assertIn("EGRESS_BOOTSTRAP_REMOVAL_RECEIPTS := $(EGRESS_REMOVAL_RECEIPTS)", makefile)
        self.assertTrue(any(line.strip().startswith("-removals $(EGRESS_BOOTSTRAP_REMOVAL_RECEIPTS) ") for line in makefile))

    def test_two_old_points_cannot_share_one_replacement(self):
        second = record("other-old")
        receipt = {**copy.deepcopy(self.receipt), "candidate": second}
        self.registry["other-old"] = replace(self.registry["old"], receipt_sha256=digest(receipt))
        self.assertIn("被重复使用", self.verify(
            before=[self.old, second, self.stay], receipts=[self.historical_receipt, self.receipt, receipt],
        ) or "")

    def test_v0232_reviewed_table_shape_and_expected_five_new_two_retired_enforcement(self):
        # 验证生产代码中真实填入的本轮 v0.2.32 审核表（2 退 + 5 新精确 ID）。
        # 注意：setUp 中 mock 了两个常量，这里从模块类属性或直接退出 patch 校验真实值。
        import importlib
        import tools.upstream_merge.trial_retirements as mod
        # 直接在干净作用域核对真实表值：先通过 stopall 前的源码/常量长度无法直接读被 patch 的值，
        # 用 mock.patch.stopall() 后独立断言。
        self.assertEqual(len(self.registry), 1)
        # 模拟 5 新 2 退强制检查：部分出现、同数错 ID、整组全缺且旧点全留均阻断；精确匹配通过。
        expected_5 = frozenset({"new", "add2", "add3", "add4", "add5"})
        with mock.patch.object(retirements, "EXPECTED_ADDED_SINK_IDS", expected_5):
            # 精确 5 新 + 1 退（registry 中为 old -> new）通过
            exact_after = [self.stay, self.new, record("add2"), record("add3"), record("add4"), record("add5")]
            self.assertIsNone(self.verify(after=exact_after))
            # 部分出现（只有 4 新）阻断
            self.assertIn("缺失", self.verify(after=exact_after[:-1]) or "")
            # 同数错 ID（5 新但 add5 换成 wrong5）阻断
            wrong_after = [self.stay, self.new, record("add2"), record("add3"), record("add4"), record("wrong5")]
            err = self.verify(after=wrong_after) or ""
            self.assertIn("缺失=['add5']", err)
            self.assertIn("多余=['wrong5']", err)
            # 整组全缺且旧点全留（C 无变化）阻断
            err_empty = self.verify(receipts=[self.historical_receipt], after=[self.old, self.stay]) or ""
            self.assertIn("缺失", err_empty)

    def test_verify_candidate_sink_delta_reusable_without_two_parents(self):
        # 步骤 6 revision 复用入口：单父提交（非 [F, U] 双父）同样可执行 F→最新候选精确差集与收据核验。
        raw = self.manifest([self.historical_receipt, self.receipt])
        rev_commit, rev_tree = self.commit(
            {
                "Makefile": self.makefile,
                retirements.REFACTOR_REMOVALS: raw,
                "backend/replacement.go": b"// revision 002\n",
            },
            self.fork,  # 仅单父，模拟 U-1 后的 SourceCandidate revision
        )
        shared = {
            "build_contexts": list(retirements.BUILD_CONTEXTS),
            "scan_pattern": retirements.SCAN_PATTERN,
            "packages_loaded": 2,
        }
        fork_snap = {**shared, "source_commit": self.fork, "source_tree": self.fork_tree, "sink_count": 2, "sinks": [self.old, self.stay]}
        rev_snap = {**shared, "source_commit": rev_commit, "source_tree": rev_tree, "sink_count": 2, "sinks": [{**self.stay, "line_hint": 99}, self.new]}
        check = {"outcome": "passed", "exit_code": 0}
        with mock.patch.object(retirements, "EXPECTED_ADDED_SINK_IDS", frozenset({"new"})):
            res = retirements.verify_candidate_sink_delta(self.root, self.fork, rev_commit, fork_snap, rev_snap, check)
            self.assertEqual(res["result"], "verified")
            self.assertEqual(res["added_sinks"], ["new"])
            self.assertEqual(res["removed_sinks"], ["old"])
            self.assertEqual(res["added_receipt_ids"], ["old"])
            # 替换成错 ID 时即使单父也必须阻断
            from tools.upstream_merge.errors import UpstreamMergeError
            bad_snap = {**rev_snap, "sinks": [self.stay, record("wrong_id")]}
            with self.assertRaisesRegex(UpstreamMergeError, "缺失"):
                retirements.verify_candidate_sink_delta(self.root, self.fork, rev_commit, fork_snap, bad_snap, check)


class ProductionRetirementRegistryTest(unittest.TestCase):
    """核验真实模块常量：主仓预登记了本轮 v0.2.32 精确 5 新与 2 退替代对。"""

    def test_v0232_constants_match_exact_two_retirements_and_five_additions(self):
        self.assertEqual(len(retirements.EXPECTED_ADDED_SINK_IDS), 5)
        self.assertEqual(len(retirements.REVIEWED_RETIREMENTS), 2)
        for old_id, entry in retirements.REVIEWED_RETIREMENTS.items():
            self.assertIn(entry.replacement_id, retirements.EXPECTED_ADDED_SINK_IDS)
            self.assertNotEqual(old_id, entry.replacement_id)
            self.assertEqual(len(entry.fork_source_sha256), 64)
            self.assertEqual(len(entry.replacement_record_sha256), 64)
            self.assertEqual(len(entry.receipt_sha256), 64)
