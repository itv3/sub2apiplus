package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const upstreamV023ScannerSuccessorTransitionServicePath = "docs/egress/maintenance/upstream-v0.2.3-scanner-successor-source-transition.json"

type upstreamV023ScannerSuccessorPredecessorService struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type upstreamV023ScannerSuccessorTransitionService struct {
	Path       string `json:"path"`
	FromSHA256 string `json:"from_sha256"`
	ToSHA256   string `json:"to_sha256"`
	Reason     string `json:"reason"`
}

type upstreamV023ScannerSuccessorAdditionService struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Reason string `json:"reason"`
}

type upstreamV023ScannerSuccessorSafetyService struct {
	ScannerAlgorithmChanged   bool `json:"scanner_algorithm_changed"`
	BootstrapInventoryChanged bool `json:"bootstrap_inventory_changed"`
	LiveAccountUsed           bool `json:"live_account_used"`
	DeploymentPerformed       bool `json:"deployment_performed"`
}

type upstreamV023ScannerSuccessorReceiptService struct {
	SchemaVersion        string                                          `json:"schema_version"`
	IssuedAtUTC          string                                          `json:"issued_at_utc"`
	BaseCommit           string                                          `json:"base_commit"`
	Scope                string                                          `json:"scope"`
	TargetUpstreamTag    string                                          `json:"target_upstream_tag"`
	TargetUpstreamCommit string                                          `json:"target_upstream_commit"`
	Predecessor          upstreamV023ScannerSuccessorPredecessorService  `json:"predecessor"`
	Transitions          []upstreamV023ScannerSuccessorTransitionService `json:"transitions"`
	Additions            []upstreamV023ScannerSuccessorAdditionService   `json:"additions"`
	Verification         []string                                        `json:"verification"`
	Safety               upstreamV023ScannerSuccessorSafetyService       `json:"safety"`
	Result               string                                          `json:"result"`
	IdentitySHA256       string                                          `json:"identity_sha256"`
}

var (
	upstreamV023ScannerSuccessorServiceOnce    sync.Once
	upstreamV023ScannerSuccessorServiceCached  upstreamV023ScannerSuccessorReceiptService
	upstreamV023ScannerSuccessorServiceLoadErr error
)

func loadUpstreamV023ScannerSuccessorTransitionService() (upstreamV023ScannerSuccessorReceiptService, error) {
	upstreamV023ScannerSuccessorServiceOnce.Do(func() {
		upstreamV023ScannerSuccessorServiceCached,
			upstreamV023ScannerSuccessorServiceLoadErr = readUpstreamV023ScannerSuccessorTransitionService()
	})
	return upstreamV023ScannerSuccessorServiceCached, upstreamV023ScannerSuccessorServiceLoadErr
}

// parseUpstreamV023ScannerSuccessorTransitionService 仅读取并校验收据 JSON 语法与自摘要，不校验当前工作树源码摘要。
func parseUpstreamV023ScannerSuccessorTransitionService() (upstreamV023ScannerSuccessorReceiptService, error) {
	var receipt upstreamV023ScannerSuccessorReceiptService
	raw, err := os.ReadFile(filepath.Join("../../..", filepath.FromSlash(upstreamV023ScannerSuccessorTransitionServicePath)))
	if err != nil {
		return receipt, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		return receipt, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return receipt, errors.New("上游 v0.2.3 scanner successor transition 尾部存在额外 JSON")
	}
	var identityDocument map[string]any
	if err := json.Unmarshal(raw, &identityDocument); err != nil {
		return receipt, err
	}
	delete(identityDocument, "identity_sha256")
	canonical, err := json.Marshal(identityDocument)
	if err != nil {
		return receipt, err
	}
	canonical = append(canonical, '\n')
	if upstreamMergeFrameworkServiceDigest(canonical) != receipt.IdentitySHA256 {
		return receipt, errors.New("上游 v0.2.3 scanner successor transition 自摘要不一致")
	}
	return receipt, nil
}

func readUpstreamV023ScannerSuccessorTransitionService() (upstreamV023ScannerSuccessorReceiptService, error) {
	receipt, err := parseUpstreamV023ScannerSuccessorTransitionService()
	if err != nil {
		return receipt, err
	}
	if err := validateUpstreamV023ScannerSuccessorTransitionService(receipt); err != nil {
		return receipt, err
	}
	return receipt, nil
}

// validateUpstreamV023ScannerSuccessorTransitionServiceStructure 校验顶层事实、前序收据摘要、验证集、安全边界与条目静态闭集，
// 不核对工作树中 transitions／additions 指向文件的当前摘要。
func validateUpstreamV023ScannerSuccessorTransitionServiceStructure(receipt upstreamV023ScannerSuccessorReceiptService) error {
	if receipt.SchemaVersion != "official-egress-upstream-v0.2.3-scanner-successor-source-transition/v1" ||
		receipt.IssuedAtUTC != "2026-09-09T00:00:00Z" ||
		receipt.BaseCommit != "5dc9788bddef63cb9ef40dba67d8b0888d4d0f251" ||
		receipt.Scope != "upstream-v0.2.3-scanner-classification-successor" ||
		receipt.TargetUpstreamTag != "v0.2.3" ||
		receipt.TargetUpstreamCommit != "8fa67d477d6651a744754392a8982ea589c26ae6" ||
		receipt.Result != "passed_local_scanner_successor" {
		return errors.New("上游 v0.2.3 scanner successor transition 顶层事实非法")
	}
	if receipt.Predecessor.Kind != "codex_cli_0151_worktree_successor" ||
		receipt.Predecessor.Path != "docs/egress/maintenance/codex-cli-0151-worktree-successor.json" ||
		receipt.Predecessor.SHA256 != "49ca837b912bfbe33c2631a6bc0b6bbfe6dba1d3ad37efbc835bb45d043045be" {
		return errors.New("上游 v0.2.3 scanner successor transition 前序非法")
	}
	predecessorRaw, err := os.ReadFile(filepath.Join("../../..", filepath.FromSlash(receipt.Predecessor.Path)))
	predecessorDigest := upstreamMergeFrameworkServiceDigest(predecessorRaw)
	if err != nil || (predecessorDigest != receipt.Predecessor.SHA256 &&
		!upstreamMergeFrameworkV4SuccessorSupersedesService(
			receipt.Predecessor.Path, receipt.Predecessor.SHA256, predecessorDigest,
		)) {
		return errors.New("上游 v0.2.3 scanner successor transition 前序摘要不一致")
	}
	if !slices.Equal(receipt.Verification, []string{
		"go test ./cmd/egressscan -count=1",
		"go test ./internal/officialegress ./internal/service -run 'TestUpstreamV023ScannerSuccessor|TestUpstreamV0180' -count=1",
		"EGRESS_SEAL_BASE_REF=5dc9788bddef63cb9ef40dba67d8b0888d4d0f251 make check-egress-spec-ci",
	}) {
		return errors.New("上游 v0.2.3 scanner successor transition 验证集合非法")
	}
	if !receipt.Safety.ScannerAlgorithmChanged || !receipt.Safety.BootstrapInventoryChanged ||
		receipt.Safety.LiveAccountUsed || receipt.Safety.DeploymentPerformed {
		return errors.New("上游 v0.2.3 scanner successor transition 安全边界非法")
	}
	expectedFrom := map[string]string{
		"backend/cmd/egressscan/classify.go":                                          "1ed55101182ad64efaed965794a982ac4dad1a62fcde58260f02969d6d830378",
		"backend/cmd/egressscan/lifecycle_test.go":                                    "f0f4b3e03341e2b949b91a5722f8b0951ddd055906a63f8fbc015f6c2e02532b",
		"backend/internal/officialegress/source_transition_digest_acceptance_test.go": "1c2f952bd7ed834b0ffc49826a9ac29e399c945d4eace07dc59d76c05327ce5d",
		"backend/internal/service/source_transition_digest_acceptance_test.go":        "e0d8c11109d5ca90fae5161224cec5c5204c0821e3150547ae054b41dad550dd",
		"docs/egress/maintenance/bootstrap-inventory-lock.json":                       "d94bfe584b1cfb61bb852c7c6de9dbc3298084c0a95e329c960b0ee12fc0f0a2",
	}
	paths := make([]string, 0, len(receipt.Transitions))
	for _, transition := range receipt.Transitions {
		if expectedFrom[transition.Path] != transition.FromSHA256 ||
			!validOpenAIReplayOOMRepairServiceSHA(transition.ToSHA256) || transition.FromSHA256 == transition.ToSHA256 ||
			strings.TrimSpace(transition.Reason) == "" {
			return errors.New("上游 v0.2.3 scanner successor transition 条目非法")
		}
		paths = append(paths, transition.Path)
	}
	expectedAdditions := map[string]struct{}{
		"backend/cmd/egressscan/classify_upstream_v023_test.go":                              {},
		"backend/internal/officialegress/upstream_v023_scanner_successor_transition_test.go": {},
		"backend/internal/service/upstream_v023_scanner_successor_transition_test.go":        {},
	}
	additionPaths := make([]string, 0, len(receipt.Additions))
	for _, addition := range receipt.Additions {
		if _, ok := expectedAdditions[addition.Path]; !ok || !validOpenAIReplayOOMRepairServiceSHA(addition.SHA256) ||
			strings.TrimSpace(addition.Reason) == "" {
			return errors.New("上游 v0.2.3 scanner successor addition 条目非法")
		}
		additionPaths = append(additionPaths, addition.Path)
	}
	if len(receipt.Transitions) != len(expectedFrom) || len(receipt.Additions) != len(expectedAdditions) ||
		!slices.IsSorted(paths) || len(paths) != len(slices.Compact(append([]string(nil), paths...))) ||
		!slices.IsSorted(additionPaths) || len(additionPaths) != len(slices.Compact(append([]string(nil), additionPaths...))) {
		return errors.New("上游 v0.2.3 scanner successor 路径闭集非法")
	}
	return nil
}

// validateUpstreamV023ScannerSuccessorTransitionServiceCurrentDigests 校验工作树内所有登记 transitions／additions 的当前摘要。
func validateUpstreamV023ScannerSuccessorTransitionServiceCurrentDigests(receipt upstreamV023ScannerSuccessorReceiptService) error {
	return validateUpstreamV023ScannerSuccessorTransitionServiceCurrentDigestsFromRoot("../../..", receipt)
}

func validateUpstreamV023ScannerSuccessorTransitionServiceCurrentDigestsFromRoot(
	repoRoot string,
	receipt upstreamV023ScannerSuccessorReceiptService,
) error {
	for _, transition := range receipt.Transitions {
		current, readErr := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(transition.Path)))
		if readErr != nil || (upstreamMergeFrameworkServiceDigest(current) != transition.ToSHA256 &&
			!upstreamMergeFrameworkV3SuccessorSupersedesService(
				transition.Path, transition.ToSHA256, upstreamMergeFrameworkServiceDigest(current),
			) && !auditedSourceSuccessorReachesService(
			transition.Path, transition.ToSHA256, upstreamMergeFrameworkServiceDigest(current),
		)) {
			return errors.New("上游 v0.2.3 scanner successor transition 当前摘要不一致：" + transition.Path)
		}
	}
	for _, addition := range receipt.Additions {
		current, readErr := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(addition.Path)))
		if readErr != nil || (upstreamMergeFrameworkServiceDigest(current) != addition.SHA256 &&
			!upstreamMergeFrameworkV3SuccessorSupersedesService(
				addition.Path, addition.SHA256, upstreamMergeFrameworkServiceDigest(current),
			)) {
			return errors.New("上游 v0.2.3 scanner successor addition 当前摘要不一致：" + addition.Path)
		}
	}
	return nil
}

func validateUpstreamV023ScannerSuccessorTransitionService(receipt upstreamV023ScannerSuccessorReceiptService) error {
	if err := validateUpstreamV023ScannerSuccessorTransitionServiceStructure(receipt); err != nil {
		return err
	}
	return validateUpstreamV023ScannerSuccessorTransitionServiceCurrentDigests(receipt)
}

func upstreamV023ScannerSuccessorTransitionSupersedesService(path, priorDigest, currentDigest string) bool {
	receipt, err := loadUpstreamV023ScannerSuccessorTransitionService()
	if err != nil {
		return false
	}
	for _, transition := range receipt.Transitions {
		if transition.Path == path && transition.FromSHA256 == priorDigest && transition.ToSHA256 == currentDigest {
			return true
		}
	}
	for _, addition := range receipt.Additions {
		if addition.Path == path && addition.SHA256 == priorDigest && addition.SHA256 == currentDigest {
			return true
		}
	}
	return false
}

func TestUpstreamV023ScannerSuccessorTransitionServiceIsFrozen(t *testing.T) {
	receipt, err := parseUpstreamV023ScannerSuccessorTransitionService()
	if err != nil {
		t.Fatal(err)
	}
	// 拆分结构校验与工作树当前摘要校验，避免普通文件漂移遮蔽结构或安全边界错误。
	t.Run("Structure", func(t *testing.T) {
		if err := validateUpstreamV023ScannerSuccessorTransitionServiceStructure(receipt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("CurrentDigests", func(t *testing.T) {
		if err := validateUpstreamV023ScannerSuccessorTransitionServiceCurrentDigests(receipt); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUpstreamV023ScannerSuccessorTransitionServiceRejectsMutation(t *testing.T) {
	// 从纯解析基线出发，不依赖工作树当前源码摘要，确保普通摘要漂移时变异测试独立实跑并命中精确拒绝原因。
	receipt, err := parseUpstreamV023ScannerSuccessorTransitionService()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateUpstreamV023ScannerSuccessorTransitionServiceStructure(receipt); err != nil {
		t.Fatalf("未变异的 scanner successor 收据结构校验意外失败（errNil=%v）", err == nil)
	}

	t.Run("SafetyRelaxed", func(t *testing.T) {
		mutated := receipt
		mutated.Safety.LiveAccountUsed = true
		err := validateUpstreamV023ScannerSuccessorTransitionServiceStructure(mutated)
		if err == nil || err.Error() != "上游 v0.2.3 scanner successor transition 安全边界非法" {
			t.Fatalf("期望精确命中安全边界非法拒绝原因（errNil=%v）", err == nil)
		}
	})

	t.Run("TransitionToEqualsFrom", func(t *testing.T) {
		mutated := receipt
		mutated.Transitions = append([]upstreamV023ScannerSuccessorTransitionService(nil), receipt.Transitions...)
		mutated.Transitions[0].ToSHA256 = mutated.Transitions[0].FromSHA256
		err := validateUpstreamV023ScannerSuccessorTransitionServiceStructure(mutated)
		if err == nil || err.Error() != "上游 v0.2.3 scanner successor transition 条目非法" {
			t.Fatalf("期望精确命中条目非法拒绝原因（errNil=%v）", err == nil)
		}
	})

	t.Run("TamperedToSHA256", func(t *testing.T) {
		fakeRoot := t.TempDir()
		mutated := receipt
		mutated.Transitions = append([]upstreamV023ScannerSuccessorTransitionService(nil), receipt.Transitions...)
		mutated.Additions = append([]upstreamV023ScannerSuccessorAdditionService(nil), receipt.Additions...)
		for idx, tr := range mutated.Transitions {
			target := filepath.Join(fakeRoot, filepath.FromSlash(tr.Path))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			content := []byte("synthetic-scanner-service-transition-" + tr.Path)
			if err := os.WriteFile(target, content, 0o600); err != nil {
				t.Fatal(err)
			}
			mutated.Transitions[idx].ToSHA256 = upstreamMergeFrameworkServiceDigest(content)
		}
		for idx, ad := range mutated.Additions {
			target := filepath.Join(fakeRoot, filepath.FromSlash(ad.Path))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			content := []byte("synthetic-scanner-service-addition-" + ad.Path)
			if err := os.WriteFile(target, content, 0o600); err != nil {
				t.Fatal(err)
			}
			mutated.Additions[idx].SHA256 = upstreamMergeFrameworkServiceDigest(content)
		}
		targetPath := mutated.Transitions[0].Path
		mutated.Transitions[0].ToSHA256 = strings.Repeat("0", 64)
		err := validateUpstreamV023ScannerSuccessorTransitionServiceCurrentDigestsFromRoot(fakeRoot, mutated)
		wantErr := "上游 v0.2.3 scanner successor transition 当前摘要不一致" + "：" + targetPath
		if err == nil || err.Error() != wantErr {
			t.Fatalf("期望精确命中被篡改 transition 的摘要校验失败（target=%q errNil=%v）", targetPath, err == nil)
		}
	})

	t.Run("DriftDoesNotMaskStructureMutation", func(t *testing.T) {
		fakeRoot := t.TempDir()
		targetPath := receipt.Transitions[0].Path
		wantDriftErr := "上游 v0.2.3 scanner successor transition 当前摘要不一致" + "：" + targetPath
		driftErr := validateUpstreamV023ScannerSuccessorTransitionServiceCurrentDigestsFromRoot(fakeRoot, receipt)
		if driftErr == nil || driftErr.Error() != wantDriftErr {
			t.Fatalf("期望临时目录独立命中目标条目的摘要校验失败（target=%q errNil=%v）", targetPath, driftErr == nil)
		}
		mutated := receipt
		mutated.Additions = mutated.Additions[1:]
		structErr := validateUpstreamV023ScannerSuccessorTransitionServiceStructure(mutated)
		if structErr == nil || structErr.Error() != "上游 v0.2.3 scanner successor 路径闭集非法" {
			t.Fatalf("期望在摘要漂移同时独立命中路径闭集非法拒绝原因（errNil=%v）", structErr == nil)
		}
	})
}
