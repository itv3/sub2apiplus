package officialegress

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

// upstreamMergeFrameworkV3SuccessorPath 是本次合并框架修复产生的追加收据。
// v2 及更早收据保持只读；本收据只登记本地历史证据路径的精确后继摘要。
const upstreamMergeFrameworkV3SuccessorPath = "docs/egress/maintenance/upstream-merge-framework-v3-source-transition.json"

type upstreamMergeFrameworkV3Transition struct {
	Path               string   `json:"path"`
	PredecessorSHA256s []string `json:"predecessor_sha256s"`
	ToSHA256           string   `json:"to_sha256"`
	SourceReceipts     []string `json:"source_receipts"`
	Reason             string   `json:"reason"`
}

type upstreamMergeFrameworkV3Safety struct {
	LiveAccountUsed               bool `json:"live_account_used"`
	ProductionConfigChanged       bool `json:"production_config_changed"`
	OfficialEgressProfileChanged  bool `json:"official_egress_profile_changed"`
	WireOrPersonaSelectionChanged bool `json:"wire_or_persona_selection_changed"`
}

type upstreamMergeFrameworkV3Receipt struct {
	SchemaVersion     string                               `json:"schema_version"`
	IssuedAtUTC       string                               `json:"issued_at_utc"`
	BaseCommit        string                               `json:"base_commit"`
	Scope             string                               `json:"scope"`
	Purpose           string                               `json:"purpose"`
	Transitions       []upstreamMergeFrameworkV3Transition `json:"transitions"`
	AllowedWireDeltas []string                             `json:"allowed_wire_deltas"`
	Verification      []string                             `json:"verification"`
	Safety            upstreamMergeFrameworkV3Safety       `json:"safety"`
	Result            string                               `json:"result"`
	IdentitySHA256    string                               `json:"identity_sha256"`
}

var (
	upstreamMergeFrameworkV3Once    sync.Once
	upstreamMergeFrameworkV3Cached  upstreamMergeFrameworkV3Receipt
	upstreamMergeFrameworkV3LoadErr error
)

func upstreamMergeFrameworkV3Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func loadUpstreamMergeFrameworkV3Successor() (
	upstreamMergeFrameworkV3Receipt,
	error,
) {
	upstreamMergeFrameworkV3Once.Do(func() {
		upstreamMergeFrameworkV3Cached, upstreamMergeFrameworkV3LoadErr =
			readUpstreamMergeFrameworkV3Successor()
	})
	return upstreamMergeFrameworkV3Cached, upstreamMergeFrameworkV3LoadErr
}

// parseUpstreamMergeFrameworkV3Successor 仅读取并校验收据 JSON 语法与自摘要，不校验当前工作树源码摘要。
func parseUpstreamMergeFrameworkV3Successor() (
	upstreamMergeFrameworkV3Receipt,
	error,
) {
	var receipt upstreamMergeFrameworkV3Receipt
	raw, err := os.ReadFile(filepath.Join(
		"../../..", filepath.FromSlash(upstreamMergeFrameworkV3SuccessorPath),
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
	if err != nil || upstreamMergeFrameworkV3Digest(canonical) != receipt.IdentitySHA256 {
		return receipt, errors.New("上游合并框架 v3 successor 自摘要不一致")
	}
	return receipt, nil
}

func readUpstreamMergeFrameworkV3Successor() (
	upstreamMergeFrameworkV3Receipt,
	error,
) {
	receipt, err := parseUpstreamMergeFrameworkV3Successor()
	if err != nil {
		return receipt, err
	}
	if err := validateUpstreamMergeFrameworkV3Successor(receipt); err != nil {
		return receipt, err
	}
	return receipt, nil
}

// validateUpstreamMergeFrameworkV3SuccessorStructure 校验收据顶层事实、条目结构、前序摘要、来源收据与路径排序，
// 不核对工作树内源码文件的当前摘要。
func validateUpstreamMergeFrameworkV3SuccessorStructure(
	receipt upstreamMergeFrameworkV3Receipt,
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
			!receiptSHA256(transition.ToSHA256) ||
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
			if !receiptSHA256(predecessor) || predecessor == transition.ToSHA256 {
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

// validateUpstreamMergeFrameworkV3SuccessorCurrentDigests 校验工作树中所有登记路径的当前摘要及后继承接。
func validateUpstreamMergeFrameworkV3SuccessorCurrentDigests(
	receipt upstreamMergeFrameworkV3Receipt,
) error {
	return validateUpstreamMergeFrameworkV3SuccessorCurrentDigestsFromRoot("../../..", receipt)
}

func validateUpstreamMergeFrameworkV3SuccessorCurrentDigestsFromRoot(
	repoRoot string,
	receipt upstreamMergeFrameworkV3Receipt,
) error {
	for _, transition := range receipt.Transitions {
		current, readErr := os.ReadFile(filepath.Join(
			repoRoot, filepath.FromSlash(transition.Path),
		))
		currentDigest := upstreamMergeFrameworkV3Digest(current)
		if readErr != nil || (currentDigest != transition.ToSHA256 &&
			!upstreamMergeFrameworkV4SuccessorSupersedes(
				transition.Path, transition.ToSHA256, currentDigest,
			) && !upstreamV023SourceTransitionDirectSupersedes(
			transition.Path, transition.ToSHA256, currentDigest,
		) && !auditedSourceSuccessorReaches(
			transition.Path, transition.ToSHA256, currentDigest,
		)) {
			return errors.New("上游合并框架 v3 successor 当前摘要不一致：" + transition.Path)
		}
	}
	return nil
}

func validateUpstreamMergeFrameworkV3Successor(
	receipt upstreamMergeFrameworkV3Receipt,
) error {
	if err := validateUpstreamMergeFrameworkV3SuccessorStructure(receipt); err != nil {
		return err
	}
	return validateUpstreamMergeFrameworkV3SuccessorCurrentDigests(receipt)
}

// upstreamMergeFrameworkV3SuccessorSupersedes 只承认收据登记的精确
// path／前序摘要／当前摘要三元组，绝不把任意工作树修改视为合法。
func upstreamMergeFrameworkV3SuccessorSupersedes(
	path string,
	priorDigest string,
	currentDigest string,
) bool {
	if !receiptSHA256(priorDigest) || !receiptSHA256(currentDigest) ||
		priorDigest == currentDigest {
		return false
	}
	// 先走非递归的精确 successor 闭包；不能在另一个收据的 sync.Once
	// 初始化期间回调该收据 loader，否则会再次形成递归等待。
	if auditedSourceSuccessorReaches(path, priorDigest, currentDigest) {
		return true
	}
	receipt, err := loadUpstreamMergeFrameworkV3Successor()
	if err != nil {
		return false
	}
	for _, transition := range receipt.Transitions {
		if transition.Path == path && slices.Contains(transition.PredecessorSHA256s, priorDigest) {
			if transition.ToSHA256 == currentDigest ||
				upstreamMergeFrameworkV4SuccessorSupersedes(
					path, transition.ToSHA256, currentDigest,
				) || upstreamV023SourceTransitionDirectSupersedes(
				path, transition.ToSHA256, currentDigest,
			) {
				return true
			}
		}
	}
	return false
}

func TestUpstreamMergeFrameworkV3SuccessorIsFrozen(t *testing.T) {
	receipt, err := parseUpstreamMergeFrameworkV3Successor()
	if err != nil {
		t.Fatal(err)
	}
	// 拆分结构校验与工作树当前摘要校验，避免工作树普通文件漂移掩盖收据结构错误。
	t.Run("Structure", func(t *testing.T) {
		if err := validateUpstreamMergeFrameworkV3SuccessorStructure(receipt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("CurrentDigests", func(t *testing.T) {
		if err := validateUpstreamMergeFrameworkV3SuccessorCurrentDigests(receipt); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUpstreamMergeFrameworkV3SuccessorRejectsMutation(t *testing.T) {
	// 从纯收据解析基线出发，不依赖工作树当前源码摘要，确保试验区存在普通文件漂移时变异测试仍独立实跑。
	receipt, err := parseUpstreamMergeFrameworkV3Successor()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateUpstreamMergeFrameworkV3SuccessorStructure(receipt); err != nil {
		t.Fatalf("未变异的 v3 successor 收据结构校验意外失败（errNil=%v）", err == nil)
	}

	// 1. 结构变异：路径越界必须命中精确的条目非法错误。
	t.Run("PathTraversal", func(t *testing.T) {
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3Transition(nil), receipt.Transitions...)
		mutated.Transitions[0].Path = "../越界"
		err := validateUpstreamMergeFrameworkV3SuccessorStructure(mutated)
		if err == nil || err.Error() != "上游合并框架 v3 successor 条目非法" {
			t.Fatalf("期望命中精确条目非法拒绝原因（errNil=%v）", err == nil)
		}
	})

	// 2. 结构变异：顶层安全边界被放宽必须命中精确的顶层事实非法错误。
	t.Run("SafetyRelaxed", func(t *testing.T) {
		mutated := receipt
		mutated.Safety.OfficialEgressProfileChanged = true
		err := validateUpstreamMergeFrameworkV3SuccessorStructure(mutated)
		if err == nil || err.Error() != "上游合并框架 v3 successor 顶层事实非法" {
			t.Fatalf("期望命中精确顶层事实非法拒绝原因（errNil=%v）", err == nil)
		}
	})

	// 3. 摘要变异：基于隔离的临时仓库根目录将单条 ToSHA256 篡改为全零，必须精确命中该条目的当前摘要校验失败。
	t.Run("TamperedToSHA256", func(t *testing.T) {
		fakeRoot := t.TempDir()
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3Transition(nil), receipt.Transitions...)
		for idx, tr := range mutated.Transitions {
			target := filepath.Join(fakeRoot, filepath.FromSlash(tr.Path))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			content := []byte("synthetic-v3-file-" + tr.Path)
			if err := os.WriteFile(target, content, 0o600); err != nil {
				t.Fatal(err)
			}
			mutated.Transitions[idx].ToSHA256 = upstreamMergeFrameworkV3Digest(content)
		}
		// 对首条注入目标摘要篡改，其余路径保持与临时目录一致，确保只有首条命中拒绝。
		targetPath := mutated.Transitions[0].Path
		mutated.Transitions[0].ToSHA256 = strings.Repeat("0", 64)
		err := validateUpstreamMergeFrameworkV3SuccessorCurrentDigestsFromRoot(fakeRoot, mutated)
		wantErr := "上游合并框架 v3 successor 当前摘要不一致" + "：" + targetPath
		if err == nil || err.Error() != wantErr {
			t.Fatalf("期望精确命中被篡改条目的摘要校验失败（target=%q errNil=%v）", targetPath, err == nil)
		}
	})

	// 4. 反例验证：临时目录其他路径存在普通摘要漂移时，结构变异仍独立命中自身拒绝原因且不被摘要漂移吞掉。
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
		driftErr := validateUpstreamMergeFrameworkV3SuccessorCurrentDigestsFromRoot(fakeRoot, receipt)
		if driftErr == nil || driftErr.Error() != wantDriftErr {
			t.Fatalf("期望临时目录独立命中目标条目的摘要校验失败（target=%q errNil=%v）", targetPath, driftErr == nil)
		}
		mutated := receipt
		mutated.Transitions = append([]upstreamMergeFrameworkV3Transition(nil), receipt.Transitions...)
		mutated.Transitions[0].ToSHA256 = mutated.Transitions[0].PredecessorSHA256s[0]
		structErr := validateUpstreamMergeFrameworkV3SuccessorStructure(mutated)
		if structErr == nil || structErr.Error() != "上游合并框架 v3 successor 前序摘要非法" {
			t.Fatalf("期望在存在摘要漂移同时独立命中前序摘要非法拒绝原因（errNil=%v）", structErr == nil)
		}
	})
}
