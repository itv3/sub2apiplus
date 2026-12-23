package officialegress

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const upstreamMergeFrameworkV4SuccessorPath = "docs/egress/maintenance/upstream-v0.2.3-framework-v3-successor.json"

type upstreamMergeFrameworkV4Predecessor struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type upstreamMergeFrameworkV4SourceTransition struct {
	Path          string `json:"path"`
	SHA256        string `json:"sha256"`
	BaseCommit    string `json:"base_commit"`
	CurrentCommit string `json:"current_commit"`
}

type upstreamMergeFrameworkV4Receipt struct {
	SchemaVersion        string                                   `json:"schema_version"`
	IssuedAtUTC          string                                   `json:"issued_at_utc"`
	BaseCommit           string                                   `json:"base_commit"`
	TargetUpstreamTag    string                                   `json:"target_upstream_tag"`
	TargetUpstreamCommit string                                   `json:"target_upstream_commit"`
	Scope                string                                   `json:"scope"`
	Predecessor          upstreamMergeFrameworkV4Predecessor      `json:"predecessor"`
	SourceTransition     upstreamMergeFrameworkV4SourceTransition `json:"source_transition"`
	Transitions          []upstreamMergeFrameworkV3Transition     `json:"transitions"`
	Verification         []string                                 `json:"verification"`
	Safety               upstreamMergeFrameworkV3Safety           `json:"safety"`
	Result               string                                   `json:"result"`
	IdentitySHA256       string                                   `json:"identity_sha256"`
}

var (
	upstreamMergeFrameworkV4Once    sync.Once
	upstreamMergeFrameworkV4Cached  upstreamMergeFrameworkV4Receipt
	upstreamMergeFrameworkV4LoadErr error
)

func loadUpstreamMergeFrameworkV4Successor() (upstreamMergeFrameworkV4Receipt, error) {
	upstreamMergeFrameworkV4Once.Do(func() {
		upstreamMergeFrameworkV4Cached, upstreamMergeFrameworkV4LoadErr =
			readUpstreamMergeFrameworkV4Successor()
	})
	return upstreamMergeFrameworkV4Cached, upstreamMergeFrameworkV4LoadErr
}

// parseUpstreamMergeFrameworkV4Successor 仅读取并校验收据 JSON 语法与自摘要，不校验当前工作树源码摘要。
func parseUpstreamMergeFrameworkV4Successor() (upstreamMergeFrameworkV4Receipt, error) {
	var receipt upstreamMergeFrameworkV4Receipt
	raw, err := os.ReadFile(filepath.Join("../../..", filepath.FromSlash(upstreamMergeFrameworkV4SuccessorPath)))
	if err != nil {
		return receipt, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		return receipt, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return receipt, errors.New("上游合并框架 v0.2.3 successor 尾部存在额外 JSON")
	}
	var identityDocument map[string]any
	if err := json.Unmarshal(raw, &identityDocument); err != nil {
		return receipt, err
	}
	delete(identityDocument, "identity_sha256")
	canonical, err := json.Marshal(identityDocument)
	if err != nil || upstreamMergeFrameworkV3Digest(canonical) != receipt.IdentitySHA256 {
		return receipt, errors.New("上游合并框架 v0.2.3 successor 自摘要不一致")
	}
	return receipt, nil
}

func readUpstreamMergeFrameworkV4Successor() (upstreamMergeFrameworkV4Receipt, error) {
	receipt, err := parseUpstreamMergeFrameworkV4Successor()
	if err != nil {
		return receipt, err
	}
	if err := validateUpstreamMergeFrameworkV4Successor(receipt); err != nil {
		return receipt, err
	}
	return receipt, nil
}

// validateUpstreamMergeFrameworkV4SuccessorStructure 校验顶层事实、前序与通用 transition 静态绑定、
// 下层通用 transition 文件读取／解析／结构及真实提交号绑定、条目静态闭集与路径排序。
// 明确分离“下层文件读取错／JSON 解析错”、“真实提交号绑定不一致”与“工作树当前源码摘要漂移”三类错误。
func validateUpstreamMergeFrameworkV4SuccessorStructure(receipt upstreamMergeFrameworkV4Receipt) error {
	return validateUpstreamMergeFrameworkV4SuccessorStructureFromRoot("../../..", receipt)
}

func validateUpstreamMergeFrameworkV4SuccessorStructureFromRoot(
	repoRoot string,
	receipt upstreamMergeFrameworkV4Receipt,
) error {
	if receipt.SchemaVersion != "official-egress-upstream-v0.2.3-framework-v3-successor/v1" ||
		receipt.IssuedAtUTC != "2026-09-09T10:30:00Z" ||
		receipt.BaseCommit != "681909c2e1bddcbf2a3700c7713e03647507fe26" ||
		receipt.TargetUpstreamTag != "v0.2.3" ||
		receipt.TargetUpstreamCommit != "8fa67d477d6651a744754392a8982ea589c26ae6" ||
		receipt.Scope != "upstream-v0.2.3-framework-v3-successor" ||
		receipt.Result != "passed_local_evidence_successor" ||
		len(receipt.Transitions) != 9 ||
		!slices.Equal(receipt.Verification, []string{
			"go test ./internal/service -count=1",
			"go test ./internal/officialegress/... -count=1",
			"make test-upstream-merge-tools",
			"make check-egress-spec",
		}) || receipt.Safety.LiveAccountUsed || receipt.Safety.ProductionConfigChanged ||
		receipt.Safety.OfficialEgressProfileChanged || receipt.Safety.WireOrPersonaSelectionChanged {
		return errors.New("上游合并框架 v0.2.3 successor 顶层事实非法")
	}
	if receipt.Predecessor.Path != upstreamMergeFrameworkV3SuccessorPath ||
		receipt.Predecessor.SHA256 != "ce48d7b4d6c0adcca18948a55683dcd177dca9be854d588d38da6a2bdde43403" {
		return errors.New("上游合并框架 v0.2.3 successor 前序非法")
	}
	predecessorRaw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(receipt.Predecessor.Path)))
	if err != nil || upstreamMergeFrameworkV3Digest(predecessorRaw) != receipt.Predecessor.SHA256 {
		return errors.New("上游合并框架 v0.2.3 successor 前序摘要不一致")
	}
	if receipt.SourceTransition.Path != upstreamV023SourceTransitionPath ||
		!receiptSHA256(receipt.SourceTransition.SHA256) ||
		receipt.SourceTransition.BaseCommit != receipt.BaseCommit ||
		!upstreamV023GitObject(receipt.SourceTransition.CurrentCommit) {
		return errors.New("上游合并框架 v0.2.3 successor 通用 transition 绑定非法")
	}
	sourceRaw, err := os.ReadFile(filepath.Join(
		repoRoot, filepath.FromSlash(receipt.SourceTransition.Path),
	))
	if err != nil || upstreamMergeFrameworkV3Digest(sourceRaw) != receipt.SourceTransition.SHA256 {
		return errors.New("上游合并框架 v0.2.3 successor 通用 transition 摘要不一致")
	}
	sourceReceipt, err := parseUpstreamV023SourceTransitionFromRoot(repoRoot)
	if err != nil {
		return fmt.Errorf("上游合并框架 v0.2.3 successor 通用 transition 读取或解析失败：%w", err)
	}
	if err := validateUpstreamV023SourceTransitionStructure(sourceReceipt); err != nil {
		return fmt.Errorf("上游合并框架 v0.2.3 successor 通用 transition 结构校验失败：%w", err)
	}
	if sourceReceipt.BaseCommit != receipt.SourceTransition.BaseCommit ||
		sourceReceipt.CurrentCommit != receipt.SourceTransition.CurrentCommit {
		return errors.New("上游合并框架 v0.2.3 successor 通用 transition 提交绑定不一致")
	}
	expectedFrom := map[string]string{
		"backend/internal/handler/openai_gateway_handler.go":                                 "7052b4455af267b889b9eb4deeb97d856697f3db61e97e6a2a5a636a89221168",
		"backend/internal/officialegress/upstream_v023_scanner_successor_transition_test.go": "7c68256f32a4468c85748b78bdeb5f8f9e11d4ec127064fcdc71935396c59261",
		"backend/internal/service/gateway_context_management_test.go":                        "a15304642a243ef16f2d91870c6a9d9d1b089481d62c5c697986d82ac9706f41",
		"backend/internal/service/gateway_forward_as_chat_completions.go":                    "ce75d3720da98bde94c17ccba387b5b0ca9c4c8a25a492e1afc5248f2a6b5fc7",
		"backend/internal/service/gateway_forward_as_responses.go":                           "2657c0f62fc269ddb604738ca17d43b0dbe6f38828747b8351f1a840d03473ac",
		"backend/internal/service/official_egress_openai_ws_test.go":                         "4fac8d6e1adb48b20f914690ea12377c3704d9db61cea368d942b13f6d28906f",
		"backend/internal/service/openai_ws_pool.go":                                         "fa1d3b3f437ee3b387117982bee04b9c91762a925f427c5230cc28ba5b8b947d",
		"backend/internal/service/upstream_v023_scanner_successor_transition_test.go":        "52e28ddc1cfc79e25809407cb9905ba810b0c1a6c97247e7beb27cdb7b2bb010",
		"docs/egress/maintenance/codex-cli-0151-worktree-successor.json":                     "49ca837b912bfbe33c2631a6bc0b6bbfe6dba1d3ad37efbc835bb45d043045be",
	}
	expectedSources := []string{
		"docs/egress/maintenance/upstream-merge-framework-v3-source-transition.json",
		"docs/egress/maintenance/upstream-v0.2.3-egress-merge-ledger.json",
	}
	successorSources := map[string][]string{
		"backend/internal/officialegress/upstream_v023_scanner_successor_transition_test.go": {
			"docs/egress/maintenance/upstream-merge-framework-v3-source-transition.json",
			"docs/egress/maintenance/upstream-v0.2.3-source-transition.json",
		},
		"backend/internal/service/upstream_v023_scanner_successor_transition_test.go": {
			"docs/egress/maintenance/upstream-merge-framework-v3-source-transition.json",
			"docs/egress/maintenance/upstream-v0.2.3-source-transition.json",
		},
		"docs/egress/maintenance/codex-cli-0151-worktree-successor.json": {
			"docs/egress/maintenance/upstream-v0.2.3-scanner-successor-source-transition.json",
			"docs/egress/maintenance/upstream-v0.2.3-source-transition.json",
		},
	}
	paths := make([]string, 0, len(receipt.Transitions))
	for _, transition := range receipt.Transitions {
		from, ok := expectedFrom[transition.Path]
		sources := expectedSources
		if successorSource, found := successorSources[transition.Path]; found {
			sources = successorSource
		}
		if !ok || !slices.Equal(transition.PredecessorSHA256s, []string{from}) ||
			!receiptSHA256(transition.ToSHA256) || transition.ToSHA256 == from ||
			!slices.Equal(transition.SourceReceipts, sources) ||
			strings.TrimSpace(transition.Reason) == "" {
			return errors.New("上游合并框架 v0.2.3 successor 条目非法")
		}
		paths = append(paths, transition.Path)
	}
	if !slices.IsSorted(paths) || len(paths) != len(slices.Compact(append([]string(nil), paths...))) {
		return errors.New("上游合并框架 v0.2.3 successor 路径未严格排序")
	}
	return nil
}

// validateUpstreamMergeFrameworkV4SuccessorCurrentDigests 分别核对 v4 自身登记的 9 条路径当前摘要，
// 以及下层 v0.2.3 通用 transition 的工作树当前摘要；不再把下层摘要漂移混报为“提交绑定不一致”。
func validateUpstreamMergeFrameworkV4SuccessorCurrentDigests(receipt upstreamMergeFrameworkV4Receipt) error {
	return validateUpstreamMergeFrameworkV4SuccessorCurrentDigestsFromRoot("../../..", receipt)
}

func validateUpstreamMergeFrameworkV4SuccessorCurrentDigestsFromRoot(
	repoRoot string,
	receipt upstreamMergeFrameworkV4Receipt,
) error {
	for _, transition := range receipt.Transitions {
		current, readErr := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(transition.Path)))
		if readErr != nil || (upstreamMergeFrameworkV3Digest(current) != transition.ToSHA256 &&
			!auditedSourceSuccessorReaches(
				transition.Path, transition.ToSHA256, upstreamMergeFrameworkV3Digest(current),
			)) {
			return errors.New("上游合并框架 v0.2.3 successor 当前摘要不一致：" + transition.Path)
		}
	}
	sourceReceipt, err := parseUpstreamV023SourceTransitionFromRoot(repoRoot)
	if err != nil {
		return fmt.Errorf("上游合并框架 v0.2.3 successor 通用 transition 读取或解析失败：%w", err)
	}
	if err := validateUpstreamV023SourceTransitionCurrentDigestsFromRoot(repoRoot, sourceReceipt); err != nil {
		return fmt.Errorf("上游合并框架 v0.2.3 successor 通用 transition 当前摘要漂移：%w", err)
	}
	return nil
}

func validateUpstreamMergeFrameworkV4Successor(receipt upstreamMergeFrameworkV4Receipt) error {
	if err := validateUpstreamMergeFrameworkV4SuccessorStructure(receipt); err != nil {
		return err
	}
	return validateUpstreamMergeFrameworkV4SuccessorCurrentDigests(receipt)
}

func upstreamMergeFrameworkV4SuccessorSupersedes(path, priorDigest, currentDigest string) bool {
	if !receiptSHA256(priorDigest) || !receiptSHA256(currentDigest) || priorDigest == currentDigest {
		return false
	}
	if auditedSourceSuccessorReaches(path, priorDigest, currentDigest) {
		return true
	}
	receipt, err := loadUpstreamMergeFrameworkV4Successor()
	if err != nil {
		return false
	}
	for _, transition := range receipt.Transitions {
		if transition.Path == path && transition.ToSHA256 == currentDigest &&
			slices.Contains(transition.PredecessorSHA256s, priorDigest) {
			return true
		}
	}
	return false
}

func TestUpstreamMergeFrameworkV4SuccessorIsFrozen(t *testing.T) {
	receipt, err := parseUpstreamMergeFrameworkV4Successor()
	if err != nil {
		t.Fatal(err)
	}
	// 拆分结构／提交号绑定校验与工作树当前摘要校验，三类错误严格隔离。
	t.Run("StructureAndBinding", func(t *testing.T) {
		if err := validateUpstreamMergeFrameworkV4SuccessorStructure(receipt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("CurrentDigests", func(t *testing.T) {
		if err := validateUpstreamMergeFrameworkV4SuccessorCurrentDigests(receipt); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUpstreamMergeFrameworkV4SuccessorRejectsMutation(t *testing.T) {
	// 从纯收据解析基线出发，不依赖工作树当前源码摘要，确保普通文件漂移时变异测试独立实跑。
	receipt, err := parseUpstreamMergeFrameworkV4Successor()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateUpstreamMergeFrameworkV4SuccessorStructure(receipt); err != nil {
		t.Fatalf("未变异的 v4 successor 收据结构校验意外失败（errNil=%v）", err == nil)
	}

	// 1. 真实提交号绑定不一致必须命中独立报错，且不混入下层文件读取错或当前摘要漂移。
	t.Run("CommitBindingMismatch", func(t *testing.T) {
		mutated := receipt
		mutated.SourceTransition.CurrentCommit = strings.Repeat("a", 40)
		err := validateUpstreamMergeFrameworkV4SuccessorStructure(mutated)
		if err == nil || err.Error() != "上游合并框架 v0.2.3 successor 通用 transition 提交绑定不一致" {
			t.Fatalf("期望命中精确的提交绑定不一致拒绝原因（errNil=%v）", err == nil)
		}
	})

	// 2. 下层通用 transition 文件读取／解析错误必须命中独立的读取或解析失败错误，不能误报为“提交绑定不一致”。
	t.Run("DownstreamParseErrorSeparatedFromCommitBinding", func(t *testing.T) {
		fakeRoot := t.TempDir()
		predTarget := filepath.Join(fakeRoot, filepath.FromSlash(receipt.Predecessor.Path))
		if err := os.MkdirAll(filepath.Dir(predTarget), 0o755); err != nil {
			t.Fatal(err)
		}
		predRaw, err := os.ReadFile(filepath.Join("../../..", filepath.FromSlash(receipt.Predecessor.Path)))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(predTarget, predRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		brokenJSON := []byte("{broken-json")
		srcTarget := filepath.Join(fakeRoot, filepath.FromSlash(receipt.SourceTransition.Path))
		if err := os.MkdirAll(filepath.Dir(srcTarget), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcTarget, brokenJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		mutated := receipt
		mutated.SourceTransition.SHA256 = upstreamMergeFrameworkV3Digest(brokenJSON)
		err = validateUpstreamMergeFrameworkV4SuccessorStructureFromRoot(fakeRoot, mutated)
		if err == nil || !strings.Contains(err.Error(), "上游合并框架 v0.2.3 successor 通用 transition 读取或解析失败：") ||
			strings.Contains(err.Error(), "提交绑定不一致") {
			t.Fatalf("期望命中下层读取或解析失败错误而非提交绑定不一致（errNil=%v）", err == nil)
		}
	})

	// 3. 下层通用 transition 普通源码摘要漂移必须归入 CurrentDigests 独立报错，既不误报提交错绑，也不阻塞结构／变异断言。
	t.Run("DownstreamDigestDriftSeparatedFromCommitBinding", func(t *testing.T) {
		fakeRoot := t.TempDir()
		// 拷贝前序与下层通用 transition 原件，并准备 v4 自身 9 条路径为合成匹配文件，唯独让下层通用 transition 指向的路径缺失／漂移。
		for _, rel := range []string{receipt.Predecessor.Path, receipt.SourceTransition.Path} {
			target := filepath.Join(fakeRoot, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join("../../..", filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3Transition(nil), receipt.Transitions...)
		for idx, tr := range mutated.Transitions {
			target := filepath.Join(fakeRoot, filepath.FromSlash(tr.Path))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			content := []byte("synthetic-v4-file-" + tr.Path)
			if err := os.WriteFile(target, content, 0o600); err != nil {
				t.Fatal(err)
			}
			mutated.Transitions[idx].ToSHA256 = upstreamMergeFrameworkV3Digest(content)
		}

		if err := validateUpstreamMergeFrameworkV4SuccessorStructureFromRoot(fakeRoot, receipt); err != nil {
			t.Fatalf("仅存在下层工作树普通源码摘要漂移时，结构与提交绑定校验应仍通过（errNil=%v）", err == nil)
		}
		driftErr := validateUpstreamMergeFrameworkV4SuccessorCurrentDigestsFromRoot(fakeRoot, mutated)
		if driftErr == nil || !strings.Contains(driftErr.Error(), "上游合并框架 v0.2.3 successor 通用 transition 当前摘要漂移：") {
			t.Fatalf("期望命中下层当前摘要漂移拒绝原因（errNil=%v）", driftErr == nil)
		}
		if strings.Contains(driftErr.Error(), "提交绑定不一致") {
			t.Fatalf("下层当前摘要漂移不得误报为提交绑定不一致")
		}

		// 同时验证 v4 自身条目 ToSHA256 被篡改时精确命中该条目当前摘要校验失败。
		targetPath := mutated.Transitions[0].Path
		mutated.Transitions[0].ToSHA256 = strings.Repeat("0", 64)
		tamperErr := validateUpstreamMergeFrameworkV4SuccessorCurrentDigestsFromRoot(fakeRoot, mutated)
		wantErr := "上游合并框架 v0.2.3 successor 当前摘要不一致" + "：" + targetPath
		if tamperErr == nil || tamperErr.Error() != wantErr {
			t.Fatalf("期望精确命中被篡改 v4 条目的摘要校验失败（target=%q errNil=%v）", targetPath, tamperErr == nil)
		}
	})

	// 4. 结构变异：v4 条目 ToSHA256 等于前序摘要必须精确命中条目非法。
	t.Run("EntryToEqualsPredecessor", func(t *testing.T) {
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3Transition(nil), receipt.Transitions...)
		mutated.Transitions[0].ToSHA256 = mutated.Transitions[0].PredecessorSHA256s[0]
		err := validateUpstreamMergeFrameworkV4SuccessorStructure(mutated)
		if err == nil || err.Error() != "上游合并框架 v0.2.3 successor 条目非法" {
			t.Fatalf("期望命中精确条目非法拒绝原因（errNil=%v）", err == nil)
		}
	})
}
