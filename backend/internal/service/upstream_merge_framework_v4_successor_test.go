package service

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

const upstreamMergeFrameworkV4SuccessorServicePath = "docs/egress/maintenance/upstream-v0.2.3-framework-v3-successor.json"

type upstreamMergeFrameworkV4ServicePredecessor struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type upstreamMergeFrameworkV4ServiceSourceTransition struct {
	Path          string `json:"path"`
	SHA256        string `json:"sha256"`
	BaseCommit    string `json:"base_commit"`
	CurrentCommit string `json:"current_commit"`
}

type upstreamMergeFrameworkV4ServiceReceipt struct {
	SchemaVersion        string                                          `json:"schema_version"`
	IssuedAtUTC          string                                          `json:"issued_at_utc"`
	BaseCommit           string                                          `json:"base_commit"`
	TargetUpstreamTag    string                                          `json:"target_upstream_tag"`
	TargetUpstreamCommit string                                          `json:"target_upstream_commit"`
	Scope                string                                          `json:"scope"`
	Predecessor          upstreamMergeFrameworkV4ServicePredecessor      `json:"predecessor"`
	SourceTransition     upstreamMergeFrameworkV4ServiceSourceTransition `json:"source_transition"`
	Transitions          []upstreamMergeFrameworkV3ServiceTransition     `json:"transitions"`
	Verification         []string                                        `json:"verification"`
	Safety               upstreamMergeFrameworkV3ServiceSafety           `json:"safety"`
	Result               string                                          `json:"result"`
	IdentitySHA256       string                                          `json:"identity_sha256"`
}

var (
	upstreamMergeFrameworkV4ServiceOnce    sync.Once
	upstreamMergeFrameworkV4ServiceCached  upstreamMergeFrameworkV4ServiceReceipt
	upstreamMergeFrameworkV4ServiceLoadErr error
)

func loadUpstreamMergeFrameworkV4SuccessorService() (upstreamMergeFrameworkV4ServiceReceipt, error) {
	upstreamMergeFrameworkV4ServiceOnce.Do(func() {
		upstreamMergeFrameworkV4ServiceCached, upstreamMergeFrameworkV4ServiceLoadErr =
			readUpstreamMergeFrameworkV4SuccessorService()
	})
	return upstreamMergeFrameworkV4ServiceCached, upstreamMergeFrameworkV4ServiceLoadErr
}

// parseUpstreamMergeFrameworkV4SuccessorService 仅读取并校验收据 JSON 语法与自摘要，不校验当前工作树源码摘要。
func parseUpstreamMergeFrameworkV4SuccessorService() (upstreamMergeFrameworkV4ServiceReceipt, error) {
	var receipt upstreamMergeFrameworkV4ServiceReceipt
	raw, err := os.ReadFile(filepath.Join("../../..", filepath.FromSlash(upstreamMergeFrameworkV4SuccessorServicePath)))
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
	if err != nil || upstreamMergeFrameworkV3ServiceDigest(canonical) != receipt.IdentitySHA256 {
		return receipt, errors.New("上游合并框架 v0.2.3 successor 自摘要不一致")
	}
	return receipt, nil
}

func readUpstreamMergeFrameworkV4SuccessorService() (upstreamMergeFrameworkV4ServiceReceipt, error) {
	receipt, err := parseUpstreamMergeFrameworkV4SuccessorService()
	if err != nil {
		return receipt, err
	}
	if err := validateUpstreamMergeFrameworkV4SuccessorService(receipt); err != nil {
		return receipt, err
	}
	return receipt, nil
}

// validateUpstreamMergeFrameworkV4SuccessorServiceStructure 校验顶层事实、前序与通用 transition 静态绑定、
// 下层通用 transition 文件读取／解析／结构及真实提交号绑定、条目静态闭集与路径排序。
// 明确分离“下层文件读取错／JSON 解析错”、“真实提交号绑定不一致”与“工作树当前源码摘要漂移”三类错误。
func validateUpstreamMergeFrameworkV4SuccessorServiceStructure(receipt upstreamMergeFrameworkV4ServiceReceipt) error {
	return validateUpstreamMergeFrameworkV4SuccessorServiceStructureFromRoot("../../..", receipt)
}

func validateUpstreamMergeFrameworkV4SuccessorServiceStructureFromRoot(
	repoRoot string,
	receipt upstreamMergeFrameworkV4ServiceReceipt,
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
	if receipt.Predecessor.Path != upstreamMergeFrameworkV3SuccessorServicePath ||
		receipt.Predecessor.SHA256 != "ce48d7b4d6c0adcca18948a55683dcd177dca9be854d588d38da6a2bdde43403" {
		return errors.New("上游合并框架 v0.2.3 successor 前序非法")
	}
	predecessorRaw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(receipt.Predecessor.Path)))
	if err != nil || upstreamMergeFrameworkV3ServiceDigest(predecessorRaw) != receipt.Predecessor.SHA256 {
		return errors.New("上游合并框架 v0.2.3 successor 前序摘要不一致")
	}
	if receipt.SourceTransition.Path != upstreamV023SourceTransitionServicePath ||
		!validOpenAIReplayOOMRepairServiceSHA(receipt.SourceTransition.SHA256) ||
		receipt.SourceTransition.BaseCommit != receipt.BaseCommit ||
		!upstreamV023GitObjectService(receipt.SourceTransition.CurrentCommit) {
		return errors.New("上游合并框架 v0.2.3 successor 通用 transition 绑定非法")
	}
	sourceRaw, err := os.ReadFile(filepath.Join(
		repoRoot, filepath.FromSlash(receipt.SourceTransition.Path),
	))
	if err != nil || upstreamMergeFrameworkV3ServiceDigest(sourceRaw) != receipt.SourceTransition.SHA256 {
		return errors.New("上游合并框架 v0.2.3 successor 通用 transition 摘要不一致")
	}
	sourceReceipt, err := parseUpstreamV023SourceTransitionServiceFromRoot(repoRoot)
	if err != nil {
		return fmt.Errorf("上游合并框架 v0.2.3 successor 通用 transition 读取或解析失败：%w", err)
	}
	if err := validateUpstreamV023SourceTransitionServiceStructure(sourceReceipt); err != nil {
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
			!validOpenAIReplayOOMRepairServiceSHA(transition.ToSHA256) || transition.ToSHA256 == from ||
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

// validateUpstreamMergeFrameworkV4SuccessorServiceCurrentDigests 分别核对 v4 自身登记的 9 条路径当前摘要，
// 以及下层 v0.2.3 通用 transition 的工作树当前摘要；不再把下层摘要漂移混报为“提交绑定不一致”。
func validateUpstreamMergeFrameworkV4SuccessorServiceCurrentDigests(receipt upstreamMergeFrameworkV4ServiceReceipt) error {
	return validateUpstreamMergeFrameworkV4SuccessorServiceCurrentDigestsFromRoot("../../..", receipt)
}

func validateUpstreamMergeFrameworkV4SuccessorServiceCurrentDigestsFromRoot(
	repoRoot string,
	receipt upstreamMergeFrameworkV4ServiceReceipt,
) error {
	for _, transition := range receipt.Transitions {
		current, readErr := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(transition.Path)))
		if readErr != nil || (upstreamMergeFrameworkV3ServiceDigest(current) != transition.ToSHA256 &&
			!auditedSourceSuccessorReachesService(
				transition.Path, transition.ToSHA256, upstreamMergeFrameworkV3ServiceDigest(current),
			)) {
			return errors.New("上游合并框架 v0.2.3 successor 当前摘要不一致：" + transition.Path)
		}
	}
	sourceReceipt, err := parseUpstreamV023SourceTransitionServiceFromRoot(repoRoot)
	if err != nil {
		return fmt.Errorf("上游合并框架 v0.2.3 successor 通用 transition 读取或解析失败：%w", err)
	}
	if err := validateUpstreamV023SourceTransitionServiceCurrentDigestsFromRoot(repoRoot, sourceReceipt); err != nil {
		return fmt.Errorf("上游合并框架 v0.2.3 successor 通用 transition 当前摘要漂移：%w", err)
	}
	return nil
}

func validateUpstreamMergeFrameworkV4SuccessorService(receipt upstreamMergeFrameworkV4ServiceReceipt) error {
	if err := validateUpstreamMergeFrameworkV4SuccessorServiceStructure(receipt); err != nil {
		return err
	}
	return validateUpstreamMergeFrameworkV4SuccessorServiceCurrentDigests(receipt)
}

func upstreamMergeFrameworkV4SuccessorSupersedesService(path, priorDigest, currentDigest string) bool {
	if !validOpenAIReplayOOMRepairServiceSHA(priorDigest) ||
		!validOpenAIReplayOOMRepairServiceSHA(currentDigest) || priorDigest == currentDigest {
		return false
	}
	if auditedSourceSuccessorReachesService(path, priorDigest, currentDigest) {
		return true
	}
	receipt, err := loadUpstreamMergeFrameworkV4SuccessorService()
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

func TestUpstreamMergeFrameworkV4SuccessorServiceIsFrozen(t *testing.T) {
	receipt, err := parseUpstreamMergeFrameworkV4SuccessorService()
	if err != nil {
		t.Fatal(err)
	}
	// 拆分结构／提交号绑定校验与工作树当前摘要校验，三类错误严格隔离。
	t.Run("StructureAndBinding", func(t *testing.T) {
		if err := validateUpstreamMergeFrameworkV4SuccessorServiceStructure(receipt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("CurrentDigests", func(t *testing.T) {
		if err := validateUpstreamMergeFrameworkV4SuccessorServiceCurrentDigests(receipt); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUpstreamMergeFrameworkV4SuccessorServiceRejectsMutation(t *testing.T) {
	// 从纯收据解析基线出发，不依赖工作树当前源码摘要，确保普通文件漂移时变异测试独立实跑。
	receipt, err := parseUpstreamMergeFrameworkV4SuccessorService()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateUpstreamMergeFrameworkV4SuccessorServiceStructure(receipt); err != nil {
		t.Fatalf("未变异的 v4 successor 收据结构校验意外失败（errNil=%v）", err == nil)
	}

	t.Run("CommitBindingMismatch", func(t *testing.T) {
		mutated := receipt
		mutated.SourceTransition.CurrentCommit = strings.Repeat("a", 40)
		err := validateUpstreamMergeFrameworkV4SuccessorServiceStructure(mutated)
		if err == nil || err.Error() != "上游合并框架 v0.2.3 successor 通用 transition 提交绑定不一致" {
			t.Fatalf("期望命中精确的提交绑定不一致拒绝原因（errNil=%v）", err == nil)
		}
	})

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
		mutated.SourceTransition.SHA256 = upstreamMergeFrameworkV3ServiceDigest(brokenJSON)
		err = validateUpstreamMergeFrameworkV4SuccessorServiceStructureFromRoot(fakeRoot, mutated)
		if err == nil || !strings.Contains(err.Error(), "上游合并框架 v0.2.3 successor 通用 transition 读取或解析失败：") ||
			strings.Contains(err.Error(), "提交绑定不一致") {
			t.Fatalf("期望命中下层读取或解析失败错误而非提交绑定不一致（errNil=%v）", err == nil)
		}
	})

	t.Run("DownstreamDigestDriftSeparatedFromCommitBinding", func(t *testing.T) {
		fakeRoot := t.TempDir()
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
		mutated.Transitions = append([]upstreamMergeFrameworkV3ServiceTransition(nil), receipt.Transitions...)
		for idx, tr := range mutated.Transitions {
			target := filepath.Join(fakeRoot, filepath.FromSlash(tr.Path))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			content := []byte("synthetic-v4-service-file-" + tr.Path)
			if err := os.WriteFile(target, content, 0o600); err != nil {
				t.Fatal(err)
			}
			mutated.Transitions[idx].ToSHA256 = upstreamMergeFrameworkV3ServiceDigest(content)
		}

		if err := validateUpstreamMergeFrameworkV4SuccessorServiceStructureFromRoot(fakeRoot, receipt); err != nil {
			t.Fatalf("仅存在下层工作树普通源码摘要漂移时，结构与提交绑定校验应仍通过（errNil=%v）", err == nil)
		}
		driftErr := validateUpstreamMergeFrameworkV4SuccessorServiceCurrentDigestsFromRoot(fakeRoot, mutated)
		if driftErr == nil || !strings.Contains(driftErr.Error(), "上游合并框架 v0.2.3 successor 通用 transition 当前摘要漂移：") {
			t.Fatalf("期望命中下层当前摘要漂移拒绝原因（errNil=%v）", driftErr == nil)
		}
		if strings.Contains(driftErr.Error(), "提交绑定不一致") {
			t.Fatalf("下层当前摘要漂移不得误报为提交绑定不一致")
		}

		targetPath := mutated.Transitions[0].Path
		mutated.Transitions[0].ToSHA256 = strings.Repeat("0", 64)
		tamperErr := validateUpstreamMergeFrameworkV4SuccessorServiceCurrentDigestsFromRoot(fakeRoot, mutated)
		wantErr := "上游合并框架 v0.2.3 successor 当前摘要不一致" + "：" + targetPath
		if tamperErr == nil || tamperErr.Error() != wantErr {
			t.Fatalf("期望精确命中被篡改 v4 条目的摘要校验失败（target=%q errNil=%v）", targetPath, tamperErr == nil)
		}
	})

	t.Run("EntryToEqualsPredecessor", func(t *testing.T) {
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3ServiceTransition(nil), receipt.Transitions...)
		mutated.Transitions[0].ToSHA256 = mutated.Transitions[0].PredecessorSHA256s[0]
		err := validateUpstreamMergeFrameworkV4SuccessorServiceStructure(mutated)
		if err == nil || err.Error() != "上游合并框架 v0.2.3 successor 条目非法" {
			t.Fatalf("期望命中精确条目非法拒绝原因（errNil=%v）", err == nil)
		}
	})
}
