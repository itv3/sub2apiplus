package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const websocketFinalizerCompatRetirementSHA256 = "6d04e3a5a2d56aab8ecbb181defcd5ce68611fb6d033f6ef1d0045ae220975a7"

const (
	retiredWebSocketFinalizer    = "finalizeOpenAIOfficialEgressWSFrame"
	currentWebSocketFramePrepare = "prepareOpenAIOfficialEgressSemanticWSFrame"
)

type websocketFinalizerCompatRetirementReceipt struct {
	SchemaVersion         string `json:"schema_version"`
	Date                  string `json:"date"`
	BaseCommit            string `json:"base_commit"`
	Scope                 string `json:"scope"`
	ConsumerClosureBefore struct {
		ProductionSymbolDefinitions int `json:"production_symbol_definitions"`
		ProductionCallSites         int `json:"production_call_sites"`
		DirectUnitTestCallSites     int `json:"direct_unit_test_call_sites"`
		LiveBenchmarkCallSites      int `json:"live_benchmark_call_sites"`
		FrozenEvidenceCallSites     int `json:"frozen_evidence_call_sites"`
	} `json:"consumer_closure_before"`
	ConsumerClosureAfter struct {
		ProductionSymbolDefinitions int `json:"production_symbol_definitions"`
		ProductionCallSites         int `json:"production_call_sites"`
		CurrentTestOldCallSites     int `json:"current_test_old_call_sites"`
		CurrentReplacementCallSites int `json:"current_replacement_call_sites"`
		FrozenEvidenceCallSites     int `json:"frozen_evidence_call_sites"`
	} `json:"consumer_closure_after"`
	CatalogItemRemovals    []string `json:"catalog_item_removals"`
	RemovalReceiptRequired bool     `json:"removal_receipt_required"`
	RetiredSymbols         []string `json:"retired_symbols"`
	ReplacementSymbol      string   `json:"replacement_symbol"`
	HistoricalBenchmark    struct {
		Immutable            bool     `json:"immutable"`
		SHA256               string   `json:"sha256"`
		FrozenCallSitesEach  int      `json:"frozen_call_sites_each"`
		LiveAdapterCallSites int      `json:"live_adapter_call_sites"`
		Paths                []string `json:"paths"`
		EquivalenceRule      string   `json:"equivalence_rule"`
	} `json:"historical_benchmark_evidence"`
	RetainedSemantics []string `json:"retained_product_semantics"`
	SourceTransitions []struct {
		Path       string `json:"path"`
		FromSHA256 string `json:"from_sha256"`
		ToSHA256   string `json:"to_sha256"`
		Reason     string `json:"reason"`
	} `json:"source_transitions"`
	AllowedWireDeltas []string `json:"allowed_wire_deltas"`
	Verification      []string `json:"verification"`
}

// readWebSocketFinalizerCompatRetirementReceipt 仅校验不可变退休收据文件自身摘要与结构事实，不核对工作树源码摘要。
func readWebSocketFinalizerCompatRetirementReceipt(
	t *testing.T,
	repoRoot string,
) websocketFinalizerCompatRetirementReceipt {
	t.Helper()
	receiptPath := filepath.Join(
		repoRoot,
		"docs/egress/maintenance/websocket-finalizer-compat-retirement.json",
	)
	raw, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := websocketFinalizerCompatRetirementDigest(raw); got != websocketFinalizerCompatRetirementSHA256 {
		t.Fatalf("WebSocket finalizer 兼容代码退休收据漂移：got=%s want=%s", got, websocketFinalizerCompatRetirementSHA256)
	}

	var receipt websocketFinalizerCompatRetirementReceipt
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatal("WebSocket finalizer 兼容代码退休收据尾部存在额外 JSON")
	}
	before := receipt.ConsumerClosureBefore
	after := receipt.ConsumerClosureAfter
	historical := receipt.HistoricalBenchmark
	if receipt.SchemaVersion != "official-egress.websocket-finalizer-compat-retirement/v1" ||
		receipt.Date != "2026-08-16" || receipt.BaseCommit == "" || receipt.Scope == "" ||
		before.ProductionSymbolDefinitions != 1 || before.ProductionCallSites != 0 ||
		before.DirectUnitTestCallSites != 14 || before.LiveBenchmarkCallSites != 2 ||
		before.FrozenEvidenceCallSites != 4 ||
		after.ProductionSymbolDefinitions != 0 || after.ProductionCallSites != 0 ||
		after.CurrentTestOldCallSites != 0 || after.CurrentReplacementCallSites != 16 ||
		after.FrozenEvidenceCallSites != 4 ||
		receipt.RemovalReceiptRequired || len(receipt.CatalogItemRemovals) != 0 ||
		len(receipt.RetiredSymbols) != 1 || receipt.RetiredSymbols[0] != retiredWebSocketFinalizer ||
		receipt.ReplacementSymbol != currentWebSocketFramePrepare ||
		!historical.Immutable || historical.SHA256 == "" ||
		historical.FrozenCallSitesEach != 2 || historical.LiveAdapterCallSites != 2 ||
		len(historical.Paths) != 2 || historical.EquivalenceRule == "" ||
		len(receipt.RetainedSemantics) != 6 || len(receipt.SourceTransitions) != 4 ||
		len(receipt.AllowedWireDeltas) != 0 || len(receipt.Verification) != 7 {
		t.Fatalf("WebSocket finalizer 兼容代码退休收据事实不完整：%+v", receipt)
	}
	for _, transition := range receipt.SourceTransitions {
		if transition.Path == "" || transition.FromSHA256 == "" ||
			transition.ToSHA256 == "" || transition.Reason == "" {
			t.Fatalf("WebSocket finalizer 源码 transition 不完整：%+v", transition)
		}
	}
	return receipt
}

// checkWebSocketFinalizerCompatRetirementSourceDigests 校验工作树内对应源码文件的摘要及后继承接。
func checkWebSocketFinalizerCompatRetirementSourceDigests(
	repoRoot string,
	receipt websocketFinalizerCompatRetirementReceipt,
) error {
	for _, transition := range receipt.SourceTransitions {
		source, readErr := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(transition.Path)))
		if readErr != nil {
			return readErr
		}
		if got := websocketFinalizerCompatRetirementDigest(source); got != transition.ToSHA256 &&
			!versionLeakDebtTransitionSupersedes(transition.Path, transition.ToSHA256, got) &&
			!codex0151CurrentSourceDigestAcceptedService(transition.Path, transition.ToSHA256, got) {
			return fmt.Errorf("WebSocket finalizer 源码摘要漂移：path=%s got=%s want=%s", transition.Path, got, transition.ToSHA256)
		}
	}
	return nil
}

// checkWebSocketFinalizerCompatRetirementSourceExtinction 校验生产源码灭绝、现行测试调用闭集、历史驱动冻结及 AST／等价门禁。
func checkWebSocketFinalizerCompatRetirementSourceExtinction(
	repoRoot string,
	receipt websocketFinalizerCompatRetirementReceipt,
) error {
	backendRoot := filepath.Join(repoRoot, "backend")
	if err := filepath.WalkDir(backendRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if bytes.Contains(source, []byte(retiredWebSocketFinalizer)) {
			return fmt.Errorf("已退休 WebSocket finalizer 重新进入生产源码：%s", path)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := checkWebSocketFinalizerCurrentTestSource(
		filepath.Join(repoRoot, "backend/internal/service/official_egress_openai_ws_test.go"),
		14,
	); err != nil {
		return err
	}
	if err := checkWebSocketFinalizerCurrentTestSource(
		filepath.Join(repoRoot, "backend/internal/service/official_egress_benchmark_test.go"),
		2,
	); err != nil {
		return err
	}

	historical := receipt.HistoricalBenchmark
	for _, historicalPath := range historical.Paths {
		historicalSource, readErr := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(historicalPath)))
		if readErr != nil {
			return readErr
		}
		if got := websocketFinalizerCompatRetirementDigest(historicalSource); got != historical.SHA256 {
			return fmt.Errorf("冻结 Profile benchmark driver 漂移：path=%s got=%s want=%s", historicalPath, got, historical.SHA256)
		}
		if got := bytes.Count(historicalSource, []byte(retiredWebSocketFinalizer+"(")); got != historical.FrozenCallSitesEach {
			return fmt.Errorf("冻结 Profile benchmark finalizer 调用点漂移：path=%s got=%d want=%d", historicalPath, got, historical.FrozenCallSitesEach)
		}
	}

	authorityGate, err := os.ReadFile(filepath.Join(repoRoot, "backend/internal/service/official_egress_changeset3_authority_ast_test.go"))
	if err != nil {
		return err
	}
	if !bytes.Contains(authorityGate, []byte("\""+retiredWebSocketFinalizer+"\":       true")) {
		return errors.New("Runtime Sink 对已退休 WebSocket finalizer 的 AST 禁止规则缺失")
	}

	benchmarkGate, err := os.ReadFile(filepath.Join(repoRoot, "tools/changeset6_benchmark_evidence.py"))
	if err != nil {
		return err
	}
	for _, proof := range [][]byte{
		[]byte("PROFILE_LIVE_CALLEE_DELTA_COUNT = 2"),
		[]byte("recovered_frozen_profile_driver"),
		[]byte("Profile benchmark driver 非法 mutation 未被退休等价门禁拒绝"),
	} {
		if !bytes.Contains(benchmarkGate, proof) {
			return fmt.Errorf("Profile benchmark 退休等价门禁缺少证明：%s", proof)
		}
	}
	return nil
}

func TestWebSocketFinalizerCompatibilityRetirementReceiptAndSourceExtinction(t *testing.T) {
	repoRoot := filepath.Clean("../../..")
	receipt := readWebSocketFinalizerCompatRetirementReceipt(t, repoRoot)

	// 拆分为互不遮蔽的子测试：工作树源码摘要漂移不得阻断退休符号、调用闭集与门禁规则断言。
	t.Run("SourceDigests", func(t *testing.T) {
		if err := checkWebSocketFinalizerCompatRetirementSourceDigests(repoRoot, receipt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("SourceExtinction", func(t *testing.T) {
		if err := checkWebSocketFinalizerCompatRetirementSourceExtinction(repoRoot, receipt); err != nil {
			t.Fatal(err)
		}
	})
}

func TestWebSocketFinalizerCompatibilityRetirementDriftDoesNotMaskExtinctionFailure(t *testing.T) {
	repoRoot := filepath.Clean("../../..")
	receipt := readWebSocketFinalizerCompatRetirementReceipt(t, repoRoot)

	// 在临时仓库根目录复制受检文件，同时制造源码摘要漂移与已退休 finalizer 符号回归，验证两类失败各自独立报出。
	fakeRoot := t.TempDir()
	copyPaths := make([]string, 0, len(receipt.SourceTransitions)+len(receipt.HistoricalBenchmark.Paths)+2)
	for _, transition := range receipt.SourceTransitions {
		copyPaths = append(copyPaths, transition.Path)
	}
	copyPaths = append(copyPaths, receipt.HistoricalBenchmark.Paths...)
	copyPaths = append(
		copyPaths,
		"backend/internal/service/official_egress_changeset3_authority_ast_test.go",
		"tools/changeset6_benchmark_evidence.py",
	)
	for _, rel := range copyPaths {
		target := filepath.Join(fakeRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if rel == "backend/internal/service/official_egress_openai_ws.go" {
			raw = append(append([]byte(nil), raw...), []byte("\n// drift-and-regression "+retiredWebSocketFinalizer+"\n")...)
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	targetPath := "backend/internal/service/official_egress_openai_ws.go"
	wantDigestPrefix := "WebSocket finalizer 源码摘要漂移" + "：path=" + targetPath
	digestErr := checkWebSocketFinalizerCompatRetirementSourceDigests(fakeRoot, receipt)
	if digestErr == nil || !strings.Contains(digestErr.Error(), wantDigestPrefix) ||
		strings.Contains(digestErr.Error(), "已退休") {
		t.Fatalf("期望独立命中目标文件的源码摘要校验失败（target=%q errNil=%v）", targetPath, digestErr == nil)
	}
	extinctionErr := checkWebSocketFinalizerCompatRetirementSourceExtinction(fakeRoot, receipt)
	if extinctionErr == nil || !strings.Contains(extinctionErr.Error(), "已退休 WebSocket finalizer 重新进入生产源码：") {
		t.Fatalf("期望在摘要漂移同时独立命中退休符号回归（errNil=%v）", extinctionErr == nil)
	}
}

func checkWebSocketFinalizerCurrentTestSource(path string, replacementCalls int) error {
	source, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if bytes.Contains(source, []byte(retiredWebSocketFinalizer)) {
		return fmt.Errorf("现行测试仍调用已退休 WebSocket finalizer：%s", path)
	}
	if got := bytes.Count(source, []byte(currentWebSocketFramePrepare+"(")); got != replacementCalls {
		return fmt.Errorf("现行测试的 WebSocket 语义帧转换调用闭集漂移：path=%s got=%d want=%d", path, got, replacementCalls)
	}
	return nil
}

func websocketFinalizerCompatRetirementDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
