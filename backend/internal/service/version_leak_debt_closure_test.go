package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const versionLeakDebtClosureSHA256 = "deaaf580764c1cab5313b377b82f74ad48b820b113da7b565bb6c6a2c5eb0205"

type versionLeakDebtReference struct {
	Path        string `json:"path"`
	Fingerprint string `json:"fingerprint"`
	Count       int    `json:"count"`
	Reason      string `json:"reason"`
}

type versionLeakRetainedHistoricalEvidence struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
	Count   int    `json:"count"`
	Reason  string `json:"reason"`
}

type versionLeakDebtSourceTransition struct {
	Path       string `json:"path"`
	FromSHA256 string `json:"from_sha256"`
	ToSHA256   string `json:"to_sha256"`
	Reason     string `json:"reason"`
}

type versionLeakDebtClosure struct {
	SchemaVersion string `json:"schema_version"`
	Date          string `json:"date"`
	BaseCommit    string `json:"base_commit"`
	Scope         string `json:"scope"`
	TextDebt      struct {
		PriorFiles           int `json:"prior_files"`
		PriorHits            int `json:"prior_hits"`
		CurrentFiles         int `json:"current_files"`
		CurrentHits          int `json:"current_hits"`
		ApprovedNonLeakFiles int `json:"approved_non_leak_files"`
		ApprovedNonLeakHits  int `json:"approved_non_leak_hits"`
	} `json:"text_debt"`
	ApprovedNonLeakReferences  []versionLeakDebtReference              `json:"approved_non_leak_references"`
	RetainedHistoricalEvidence []versionLeakRetainedHistoricalEvidence `json:"retained_historical_evidence"`
	ASTScan                    struct {
		PriorFiles               int `json:"prior_files"`
		PriorHits                int `json:"prior_hits"`
		CurrentFiles             int `json:"current_files"`
		CurrentHits              int `json:"current_hits"`
		RemainingClassifications []struct {
			Path   string `json:"path"`
			Hits   int    `json:"hits"`
			Reason string `json:"reason"`
		} `json:"remaining_classifications"`
	} `json:"ast_scan"`
	SourceTransitions      []versionLeakDebtSourceTransition `json:"source_transitions"`
	RuntimeBehaviorChanged bool                              `json:"runtime_behavior_changed"`
	AllowedWireDeltas      []string                          `json:"allowed_wire_deltas"`
	ClosureResult          string                            `json:"closure_result"`
	Verification           []string                          `json:"verification"`
}

// checkVersionLeakDebtClosureSourceDigests 校验工作树内版本泄漏债务闭集相关源码摘要及后继承接。
func checkVersionLeakDebtClosureSourceDigests(
	repoRoot string,
	receipt versionLeakDebtClosure,
) error {
	for _, transition := range receipt.SourceTransitions {
		raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(transition.Path)))
		if err != nil {
			return err
		}
		if got := versionLeakDebtDigest(raw); got != transition.ToSHA256 &&
			!upstreamV0177SourceTransitionSupersedes(transition.Path, transition.ToSHA256, got) &&
			!upstreamMergeFrameworkTransitionSupersedesService(
				transition.Path, transition.ToSHA256, got,
			) {
			return fmt.Errorf("版本泄漏源码摘要漂移：path=%s got=%s want=%s", transition.Path, got, transition.ToSHA256)
		}
	}
	return nil
}

// checkVersionLeakDebtClosurePolicies 校验保留历史证据分类、文本策略零债务与 AST 基线闭环。
func checkVersionLeakDebtClosurePolicies(
	t *testing.T,
	repoRoot string,
	receipt versionLeakDebtClosure,
) error {
	t.Helper()
	for _, evidence := range receipt.RetainedHistoricalEvidence {
		raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(evidence.Path)))
		if err != nil {
			return err
		}
		if got := bytes.Count(raw, []byte(evidence.Pattern)); got != evidence.Count {
			return fmt.Errorf("保留历史证据分类漂移：path=%s got=%d want=%d", evidence.Path, got, evidence.Count)
		}
	}
	if err := checkVersionLeakTextPolicyMatchesClosure(repoRoot, receipt); err != nil {
		return err
	}
	return checkVersionLeakASTPolicyMatchesClosure(t, repoRoot, receipt)
}

func TestVersionLeakDebtClosureIsComplete(t *testing.T) {
	repoRoot := filepath.Clean("../../..")
	receipt := readVersionLeakDebtClosure(t, repoRoot)
	if receipt.SchemaVersion != "official-egress.version-leak-debt-closure/v1" ||
		receipt.Date != "2026-08-16" || receipt.BaseCommit == "" || receipt.Scope == "" ||
		receipt.TextDebt.PriorFiles != 19 || receipt.TextDebt.PriorHits != 58 ||
		receipt.TextDebt.CurrentFiles != 0 || receipt.TextDebt.CurrentHits != 0 ||
		receipt.TextDebt.ApprovedNonLeakFiles != 2 || receipt.TextDebt.ApprovedNonLeakHits != 2 ||
		len(receipt.ApprovedNonLeakReferences) != 2 || len(receipt.RetainedHistoricalEvidence) != 1 ||
		receipt.ASTScan.PriorFiles != 26 || receipt.ASTScan.PriorHits != 71 ||
		receipt.ASTScan.CurrentFiles != 8 || receipt.ASTScan.CurrentHits != 10 ||
		len(receipt.ASTScan.RemainingClassifications) != 8 ||
		len(receipt.SourceTransitions) != 8 || receipt.RuntimeBehaviorChanged ||
		len(receipt.AllowedWireDeltas) != 0 || receipt.ClosureResult != "complete" ||
		len(receipt.Verification) != 6 {
		t.Fatalf("版本泄漏债务闭集事实不完整：%+v", receipt)
	}
	for _, transition := range receipt.SourceTransitions {
		if transition.Path == "" || transition.FromSHA256 == "" ||
			transition.ToSHA256 == "" || transition.FromSHA256 == transition.ToSHA256 ||
			transition.Reason == "" {
			t.Fatalf("版本泄漏源码 transition 不完整：%+v", transition)
		}
	}
	for _, evidence := range receipt.RetainedHistoricalEvidence {
		if evidence.Path == "" || evidence.Pattern == "" || evidence.Count <= 0 || evidence.Reason == "" {
			t.Fatalf("保留历史证据分类不完整：%+v", evidence)
		}
	}

	// 拆分为互不遮蔽的子测试：工作树源码摘要漂移不得阻断文本策略零债务与 AST 基线闭环断言。
	t.Run("SourceDigests", func(t *testing.T) {
		if err := checkVersionLeakDebtClosureSourceDigests(repoRoot, receipt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("PolicyClosure", func(t *testing.T) {
		if err := checkVersionLeakDebtClosurePolicies(t, repoRoot, receipt); err != nil {
			t.Fatal(err)
		}
	})
}

func TestVersionLeakDebtClosureDriftDoesNotMaskPolicyFailure(t *testing.T) {
	repoRoot := filepath.Clean("../../..")
	receipt := readVersionLeakDebtClosure(t, repoRoot)

	// 在临时目录同时制造源码摘要漂移与文本零债务策略破坏，验证两类失败各自独立报出。
	fakeRoot := t.TempDir()
	firstTransition := receipt.SourceTransitions[0]
	driftTarget := filepath.Join(fakeRoot, filepath.FromSlash(firstTransition.Path))
	if err := os.MkdirAll(filepath.Dir(driftTarget), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(driftTarget, []byte("// drifted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, evidence := range receipt.RetainedHistoricalEvidence {
		evidenceTarget := filepath.Join(fakeRoot, filepath.FromSlash(evidence.Path))
		if err := os.MkdirAll(filepath.Dir(evidenceTarget), 0o755); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(evidence.Path)))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(evidenceTarget, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	policyTarget := filepath.Join(fakeRoot, "tools/version_leak_baseline.json")
	if err := os.MkdirAll(filepath.Dir(policyTarget), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyTarget, []byte(`{"schema_version":"codex-oauth-version-leak-policy/v2","files":{"a.go":{"leak":1}},"approved_non_leak_references":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	targetPath := firstTransition.Path
	wantDigestPrefix := "版本泄漏源码摘要漂移" + "：path=" + targetPath
	digestErr := checkVersionLeakDebtClosureSourceDigests(fakeRoot, receipt)
	if digestErr == nil || !strings.Contains(digestErr.Error(), wantDigestPrefix) ||
		strings.Contains(digestErr.Error(), "文本版本泄漏策略") {
		t.Fatalf("期望独立命中目标文件的源码摘要校验失败（target=%q errNil=%v）", targetPath, digestErr == nil)
	}
	policyErr := checkVersionLeakTextPolicyMatchesClosure(fakeRoot, receipt)
	if policyErr == nil || !strings.Contains(policyErr.Error(), "文本版本泄漏策略未保持零债务：") {
		t.Fatalf("期望在摘要漂移同时独立命中文本零债务策略失败（errNil=%v）", policyErr == nil)
	}
}

func checkVersionLeakTextPolicyMatchesClosure(
	repoRoot string,
	receipt versionLeakDebtClosure,
) error {
	raw, err := os.ReadFile(filepath.Join(repoRoot, "tools/version_leak_baseline.json"))
	if err != nil {
		return err
	}
	var policy struct {
		SchemaVersion string                    `json:"schema_version"`
		Files         map[string]map[string]int `json:"files"`
		Approved      map[string]map[string]struct {
			Count  int    `json:"count"`
			Reason string `json:"reason"`
		} `json:"approved_non_leak_references"`
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		return err
	}
	if policy.SchemaVersion != "codex-oauth-version-leak-policy/v2" || len(policy.Files) != 0 ||
		len(policy.Approved) != receipt.TextDebt.ApprovedNonLeakFiles {
		return fmt.Errorf("文本版本泄漏策略未保持零债务：%+v", policy)
	}
	for _, reference := range receipt.ApprovedNonLeakReferences {
		entry, ok := policy.Approved[reference.Path][reference.Fingerprint]
		if !ok || entry.Count != reference.Count || entry.Reason != reference.Reason {
			return fmt.Errorf("受审非泄漏引用与闭集收据不一致：%+v", reference)
		}
	}
	return nil
}

func checkVersionLeakASTPolicyMatchesClosure(t *testing.T, repoRoot string, receipt versionLeakDebtClosure) error {
	t.Helper()
	hits, err := scanOfficialEgressVersionLiterals(filepath.Join(repoRoot, "backend"))
	if err != nil {
		return err
	}
	baseline := readVersionLeakASTBaseline(t)
	if diff := diffVersionLeakBaseline(hits, baseline); diff != "" {
		return fmt.Errorf("AST 版本命中与收紧基线不一致：%s", diff)
	}
	if len(hits) != receipt.ASTScan.CurrentFiles || totalVersionLeakHits(hits) != receipt.ASTScan.CurrentHits {
		return fmt.Errorf("AST 版本命中数量漂移：files=%d hits=%d", len(hits), totalVersionLeakHits(hits))
	}
	for _, classification := range receipt.ASTScan.RemainingClassifications {
		if classification.Path == "" || classification.Hits <= 0 || classification.Reason == "" {
			return fmt.Errorf("AST 剩余命中缺少分类理由：%+v", classification)
		}
		count := 0
		for _, entry := range hits[classification.Path] {
			count += entry.Count
		}
		if count != classification.Hits {
			return fmt.Errorf("AST 剩余命中分类漂移：path=%s got=%d want=%d", classification.Path, count, classification.Hits)
		}
	}
	return nil
}

func readVersionLeakDebtClosure(t *testing.T, repoRoot string) versionLeakDebtClosure {
	t.Helper()
	path := filepath.Join(repoRoot, "docs/egress/maintenance/version-leak-debt-closure.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := versionLeakDebtDigest(raw); got != versionLeakDebtClosureSHA256 {
		t.Fatalf("版本泄漏债务闭集收据漂移：got=%s want=%s", got, versionLeakDebtClosureSHA256)
	}
	var receipt versionLeakDebtClosure
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatal("版本泄漏债务闭集收据尾部存在额外 JSON")
	}
	return receipt
}

func versionLeakDebtTransitionSupersedes(path, priorDigest, currentDigest string) bool {
	raw, err := os.ReadFile("../../../docs/egress/maintenance/version-leak-debt-closure.json")
	if err != nil || versionLeakDebtDigest(raw) != versionLeakDebtClosureSHA256 {
		return false
	}
	var receipt struct {
		SchemaVersion     string                            `json:"schema_version"`
		SourceTransitions []versionLeakDebtSourceTransition `json:"source_transitions"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil ||
		receipt.SchemaVersion != "official-egress.version-leak-debt-closure/v1" {
		return false
	}
	for _, transition := range receipt.SourceTransitions {
		if transition.Path == path && transition.FromSHA256 == priorDigest &&
			transition.ToSHA256 == currentDigest {
			return true
		}
		if transition.Path == path && transition.FromSHA256 == priorDigest &&
			upstreamV0177SourceTransitionSupersedes(path, transition.ToSHA256, currentDigest) {
			return true
		}
	}
	return upstreamV0177SourceTransitionSupersedes(path, priorDigest, currentDigest)
}

func versionLeakDebtDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
