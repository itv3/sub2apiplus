package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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

// service 包独立重放 v3 successor，避免 officialegress 包通过而 service 包漏检。
const upstreamMergeFrameworkV3SuccessorServicePath = "docs/egress/maintenance/upstream-merge-framework-v3-source-transition.json"

type upstreamMergeFrameworkV3ServiceTransition struct {
	Path               string   `json:"path"`
	PredecessorSHA256s []string `json:"predecessor_sha256s"`
	ToSHA256           string   `json:"to_sha256"`
	SourceReceipts     []string `json:"source_receipts"`
	Reason             string   `json:"reason"`
}

type upstreamMergeFrameworkV3ServiceSafety struct {
	LiveAccountUsed               bool `json:"live_account_used"`
	ProductionConfigChanged       bool `json:"production_config_changed"`
	OfficialEgressProfileChanged  bool `json:"official_egress_profile_changed"`
	WireOrPersonaSelectionChanged bool `json:"wire_or_persona_selection_changed"`
}

type upstreamMergeFrameworkV3ServiceReceipt struct {
	SchemaVersion     string                                      `json:"schema_version"`
	IssuedAtUTC       string                                      `json:"issued_at_utc"`
	BaseCommit        string                                      `json:"base_commit"`
	Scope             string                                      `json:"scope"`
	Purpose           string                                      `json:"purpose"`
	Transitions       []upstreamMergeFrameworkV3ServiceTransition `json:"transitions"`
	AllowedWireDeltas []string                                    `json:"allowed_wire_deltas"`
	Verification      []string                                    `json:"verification"`
	Safety            upstreamMergeFrameworkV3ServiceSafety       `json:"safety"`
	Result            string                                      `json:"result"`
	IdentitySHA256    string                                      `json:"identity_sha256"`
}

var (
	upstreamMergeFrameworkV3ServiceOnce    sync.Once
	upstreamMergeFrameworkV3ServiceCached  upstreamMergeFrameworkV3ServiceReceipt
	upstreamMergeFrameworkV3ServiceLoadErr error
)

func upstreamMergeFrameworkV3ServiceDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func loadUpstreamMergeFrameworkV3SuccessorService() (
	upstreamMergeFrameworkV3ServiceReceipt,
	error,
) {
	upstreamMergeFrameworkV3ServiceOnce.Do(func() {
		upstreamMergeFrameworkV3ServiceCached,
			upstreamMergeFrameworkV3ServiceLoadErr =
			readUpstreamMergeFrameworkV3SuccessorService()
	})
	return upstreamMergeFrameworkV3ServiceCached,
		upstreamMergeFrameworkV3ServiceLoadErr
}

// parseUpstreamMergeFrameworkV3SuccessorService 仅读取并校验收据 JSON 语法与自摘要，不校验当前工作树源码摘要。
func parseUpstreamMergeFrameworkV3SuccessorService() (
	upstreamMergeFrameworkV3ServiceReceipt,
	error,
) {
	var receipt upstreamMergeFrameworkV3ServiceReceipt
	raw, err := os.ReadFile(filepath.Join(
		"../../..", filepath.FromSlash(upstreamMergeFrameworkV3SuccessorServicePath),
	))
	if err != nil {
		return receipt, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		return receipt, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return receipt, errors.New("上游合并框架 v3 successor 尾部存在额外 JSON")
	}
	var identityDocument map[string]any
	if err := json.Unmarshal(raw, &identityDocument); err != nil {
		return receipt, err
	}
	delete(identityDocument, "identity_sha256")
	canonical, err := json.Marshal(identityDocument)
	if err != nil || upstreamMergeFrameworkV3ServiceDigest(canonical) != receipt.IdentitySHA256 {
		return receipt, errors.New("上游合并框架 v3 successor 自摘要不一致")
	}
	return receipt, nil
}

func readUpstreamMergeFrameworkV3SuccessorService() (
	upstreamMergeFrameworkV3ServiceReceipt,
	error,
) {
	receipt, err := parseUpstreamMergeFrameworkV3SuccessorService()
	if err != nil {
		return receipt, err
	}
	if err := validateUpstreamMergeFrameworkV3SuccessorService(receipt); err != nil {
		return receipt, err
	}
	return receipt, nil
}

// validateUpstreamMergeFrameworkV3SuccessorServiceStructure 校验收据顶层事实、条目结构、前序摘要、来源收据与路径排序，
// 不核对工作树内源码文件的当前摘要。
func validateUpstreamMergeFrameworkV3SuccessorServiceStructure(
	receipt upstreamMergeFrameworkV3ServiceReceipt,
) error {
	if receipt.SchemaVersion !=
		"official-egress-upstream-merge-framework-v3-source-transition/v1" ||
		receipt.IssuedAtUTC != "2026-09-09T06:00:00Z" ||
		receipt.BaseCommit != "236eb3d82f347effc4856d45940e7f9c071b7e0b" ||
		receipt.Scope != "upstream-merge-framework-historical-successor" ||
		receipt.Purpose != "historical_evidence_successor" ||
		receipt.Result != "passed_local_evidence_successor" ||
		len(receipt.Transitions) != 52 || len(receipt.AllowedWireDeltas) != 0 ||
		!slices.Equal(receipt.Verification, []string{
			"go test ./internal/service -count=1",
			"go test ./internal/officialegress/... -count=1",
			"make test-upstream-merge-tools",
			"make check-egress-spec",
		}) || receipt.Safety.LiveAccountUsed ||
		receipt.Safety.ProductionConfigChanged ||
		receipt.Safety.OfficialEgressProfileChanged ||
		receipt.Safety.WireOrPersonaSelectionChanged {
		return errors.New("上游合并框架 v3 successor 顶层事实非法")
	}
	paths := make([]string, 0, len(receipt.Transitions))
	for _, transition := range receipt.Transitions {
		if strings.TrimSpace(transition.Path) == "" ||
			filepath.IsAbs(filepath.FromSlash(transition.Path)) ||
			strings.HasPrefix(filepath.ToSlash(transition.Path), "../") ||
			strings.HasPrefix(filepath.ToSlash(transition.Path), "/") ||
			!validOpenAIReplayOOMRepairServiceSHA(transition.ToSHA256) ||
			len(transition.PredecessorSHA256s) == 0 ||
			!slices.IsSorted(transition.PredecessorSHA256s) ||
			len(transition.PredecessorSHA256s) != len(slices.Compact(
				append([]string(nil), transition.PredecessorSHA256s...),
			)) || strings.TrimSpace(transition.Reason) == "" ||
			len(transition.SourceReceipts) == 0 ||
			!slices.IsSorted(transition.SourceReceipts) ||
			len(transition.SourceReceipts) != len(slices.Compact(
				append([]string(nil), transition.SourceReceipts...),
			)) {
			return errors.New("上游合并框架 v3 successor 条目非法")
		}
		for _, predecessor := range transition.PredecessorSHA256s {
			if !validOpenAIReplayOOMRepairServiceSHA(predecessor) ||
				predecessor == transition.ToSHA256 {
				return errors.New("上游合并框架 v3 successor 前序摘要非法")
			}
		}
		for _, sourceReceipt := range transition.SourceReceipts {
			if filepath.IsAbs(filepath.FromSlash(sourceReceipt)) ||
				strings.HasPrefix(filepath.ToSlash(sourceReceipt), "../") ||
				strings.HasPrefix(filepath.ToSlash(sourceReceipt), "/") {
				return errors.New("上游合并框架 v3 successor 来源收据路径非法")
			}
			if _, err := os.Stat(filepath.Join(
				"../../..", filepath.FromSlash(sourceReceipt),
			)); err != nil {
				return errors.New("上游合并框架 v3 successor 来源收据不存在：" + sourceReceipt)
			}
		}
		paths = append(paths, transition.Path)
	}
	if !slices.IsSorted(paths) ||
		len(paths) != len(slices.Compact(append([]string(nil), paths...))) {
		return errors.New("上游合并框架 v3 successor 路径未严格排序")
	}
	return nil
}

// validateUpstreamMergeFrameworkV3SuccessorServiceCurrentDigests 校验工作树中所有登记路径的当前摘要及后继承接。
func validateUpstreamMergeFrameworkV3SuccessorServiceCurrentDigests(
	receipt upstreamMergeFrameworkV3ServiceReceipt,
) error {
	return validateUpstreamMergeFrameworkV3SuccessorServiceCurrentDigestsFromRoot("../../..", receipt)
}

func validateUpstreamMergeFrameworkV3SuccessorServiceCurrentDigestsFromRoot(
	repoRoot string,
	receipt upstreamMergeFrameworkV3ServiceReceipt,
) error {
	for _, transition := range receipt.Transitions {
		current, readErr := os.ReadFile(filepath.Join(
			repoRoot, filepath.FromSlash(transition.Path),
		))
		currentDigest := upstreamMergeFrameworkV3ServiceDigest(current)
		if readErr != nil || (currentDigest != transition.ToSHA256 &&
			!upstreamMergeFrameworkV4SuccessorSupersedesService(
				transition.Path, transition.ToSHA256, currentDigest,
			) && !upstreamV023SourceTransitionDirectSupersedesService(
			transition.Path, transition.ToSHA256, currentDigest,
		) && !auditedSourceSuccessorReachesService(
			transition.Path, transition.ToSHA256, currentDigest,
		)) {
			return errors.New("上游合并框架 v3 successor 当前摘要不一致：" + transition.Path)
		}
	}
	return nil
}

func validateUpstreamMergeFrameworkV3SuccessorService(
	receipt upstreamMergeFrameworkV3ServiceReceipt,
) error {
	if err := validateUpstreamMergeFrameworkV3SuccessorServiceStructure(receipt); err != nil {
		return err
	}
	return validateUpstreamMergeFrameworkV3SuccessorServiceCurrentDigests(receipt)
}

// service 包的摘要门禁只接受 v3 收据登记的精确边。
func upstreamMergeFrameworkV3SuccessorSupersedesService(
	path string,
	priorDigest string,
	currentDigest string,
) bool {
	if !validOpenAIReplayOOMRepairServiceSHA(priorDigest) ||
		!validOpenAIReplayOOMRepairServiceSHA(currentDigest) ||
		priorDigest == currentDigest {
		return false
	}
	if auditedSourceSuccessorReachesService(path, priorDigest, currentDigest) {
		return true
	}
	receipt, err := loadUpstreamMergeFrameworkV3SuccessorService()
	if err != nil {
		return false
	}
	for _, transition := range receipt.Transitions {
		if transition.Path == path && slices.Contains(transition.PredecessorSHA256s, priorDigest) {
			if transition.ToSHA256 == currentDigest ||
				upstreamMergeFrameworkV4SuccessorSupersedesService(
					path, transition.ToSHA256, currentDigest,
				) || upstreamV023SourceTransitionDirectSupersedesService(
				path, transition.ToSHA256, currentDigest,
			) {
				return true
			}
		}
	}
	return false
}

func TestUpstreamMergeFrameworkV3SuccessorServiceIsFrozen(t *testing.T) {
	receipt, err := parseUpstreamMergeFrameworkV3SuccessorService()
	if err != nil {
		t.Fatal(err)
	}
	// 拆分结构校验与工作树当前摘要校验，避免工作树普通文件漂移掩盖收据结构错误。
	t.Run("Structure", func(t *testing.T) {
		if err := validateUpstreamMergeFrameworkV3SuccessorServiceStructure(receipt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("CurrentDigests", func(t *testing.T) {
		if err := validateUpstreamMergeFrameworkV3SuccessorServiceCurrentDigests(receipt); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUpstreamMergeFrameworkV3SuccessorServiceRejectsMutation(t *testing.T) {
	// 从纯收据解析基线出发，不依赖工作树当前源码摘要，确保试验区存在普通文件漂移时变异测试仍独立实跑。
	receipt, err := parseUpstreamMergeFrameworkV3SuccessorService()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateUpstreamMergeFrameworkV3SuccessorServiceStructure(receipt); err != nil {
		t.Fatalf("未变异的 v3 successor 收据结构校验意外失败（errNil=%v）", err == nil)
	}

	t.Run("PathTraversal", func(t *testing.T) {
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3ServiceTransition(nil), receipt.Transitions...)
		mutated.Transitions[0].Path = "../越界"
		err := validateUpstreamMergeFrameworkV3SuccessorServiceStructure(mutated)
		if err == nil || err.Error() != "上游合并框架 v3 successor 条目非法" {
			t.Fatalf("期望命中精确条目非法拒绝原因（errNil=%v）", err == nil)
		}
	})

	t.Run("SafetyRelaxed", func(t *testing.T) {
		mutated := receipt
		mutated.Safety.OfficialEgressProfileChanged = true
		err := validateUpstreamMergeFrameworkV3SuccessorServiceStructure(mutated)
		if err == nil || err.Error() != "上游合并框架 v3 successor 顶层事实非法" {
			t.Fatalf("期望命中精确顶层事实非法拒绝原因（errNil=%v）", err == nil)
		}
	})

	t.Run("TamperedToSHA256", func(t *testing.T) {
		fakeRoot := t.TempDir()
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3ServiceTransition(nil), receipt.Transitions...)
		for idx, tr := range mutated.Transitions {
			target := filepath.Join(fakeRoot, filepath.FromSlash(tr.Path))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			content := []byte("synthetic-v3-service-file-" + tr.Path)
			if err := os.WriteFile(target, content, 0o600); err != nil {
				t.Fatal(err)
			}
			mutated.Transitions[idx].ToSHA256 = upstreamMergeFrameworkV3ServiceDigest(content)
		}
		targetPath := mutated.Transitions[0].Path
		mutated.Transitions[0].ToSHA256 = strings.Repeat("0", 64)
		err := validateUpstreamMergeFrameworkV3SuccessorServiceCurrentDigestsFromRoot(fakeRoot, mutated)
		wantErr := "上游合并框架 v3 successor 当前摘要不一致" + "：" + targetPath
		if err == nil || err.Error() != wantErr {
			t.Fatalf("期望精确命中被篡改条目的摘要校验失败（target=%q errNil=%v）", targetPath, err == nil)
		}
	})

	t.Run("DriftDoesNotMaskStructureMutation", func(t *testing.T) {
		fakeRoot := t.TempDir()
		targetPath := receipt.Transitions[0].Path
		driftedTarget := filepath.Join(fakeRoot, filepath.FromSlash(targetPath))
		if err := os.MkdirAll(filepath.Dir(driftedTarget), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(driftedTarget, []byte("drifted-content"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantDriftErr := "上游合并框架 v3 successor 当前摘要不一致" + "：" + targetPath
		driftErr := validateUpstreamMergeFrameworkV3SuccessorServiceCurrentDigestsFromRoot(fakeRoot, receipt)
		if driftErr == nil || driftErr.Error() != wantDriftErr {
			t.Fatalf("期望临时目录独立命中目标条目的摘要校验失败（target=%q errNil=%v）", targetPath, driftErr == nil)
		}
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3ServiceTransition(nil), receipt.Transitions...)
		mutated.Transitions[0].ToSHA256 = mutated.Transitions[0].PredecessorSHA256s[0]
		structErr := validateUpstreamMergeFrameworkV3SuccessorServiceStructure(mutated)
		if structErr == nil || structErr.Error() != "上游合并框架 v3 successor 前序摘要非法" {
			t.Fatalf("期望在存在摘要漂移同时独立命中前序摘要非法拒绝原因（errNil=%v）", structErr == nil)
		}
	})
}
