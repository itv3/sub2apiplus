package officialegress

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

const catalogGenericBindRetirementSHA256 = "2d9cb043dfba2ef27403cfec86d10ab8cc7cb26f6592e21c99e751d947e82bef"

type catalogGenericBindRetirementReceipt struct {
	SchemaVersion         string `json:"schema_version"`
	Date                  string `json:"date"`
	BaseCommit            string `json:"base_commit"`
	Scope                 string `json:"scope"`
	ConsumerClosureBefore struct {
		BindContextProductionConsumers     int `json:"bind_context_production_consumers"`
		BindDefaultSinkProductionConsumers int `json:"bind_default_sink_production_consumers"`
		TestOnlyCallSites                  int `json:"test_only_call_sites"`
	} `json:"consumer_closure_before"`
	ConsumerClosureAfter struct {
		BindContextCallSites     int `json:"bind_context_call_sites"`
		BindDefaultSinkCallSites int `json:"bind_default_sink_call_sites"`
	} `json:"consumer_closure_after"`
	MigratedTestConsumers  string   `json:"migrated_test_consumers"`
	CatalogItemRemovals    []string `json:"catalog_item_removals"`
	RemovalReceiptRequired bool     `json:"removal_receipt_required"`
	RetiredSymbols         []string `json:"retired_symbols"`
	RetiredBehaviors       []string `json:"retired_behaviors"`
	RetainedSemantics      []string `json:"retained_product_semantics"`
	SourceTransitions      []struct {
		Path       string `json:"path"`
		FromSHA256 string `json:"from_sha256"`
		ToSHA256   string `json:"to_sha256"`
		Reason     string `json:"reason"`
	} `json:"source_transitions"`
	AllowedWireDeltas []string `json:"allowed_wire_deltas"`
	Verification      []string `json:"verification"`
}

// readCatalogGenericBindRetirementReceipt 仅校验不可变退休收据文件自身摘要与结构事实，不核对工作树源码摘要。
func readCatalogGenericBindRetirementReceipt(t *testing.T, repoRoot string) catalogGenericBindRetirementReceipt {
	t.Helper()
	receiptPath := filepath.Join(repoRoot, "docs/egress/maintenance/catalog-generic-bind-compat-retirement.json")
	raw, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := catalogGenericBindRetirementDigest(raw); got != catalogGenericBindRetirementSHA256 {
		t.Fatalf("Catalog 通用 binding 退休收据漂移：got=%s want=%s", got, catalogGenericBindRetirementSHA256)
	}

	var receipt catalogGenericBindRetirementReceipt
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatal("Catalog 通用 binding 退休收据尾部存在额外 JSON")
	}
	if receipt.SchemaVersion != "official-egress.catalog-generic-bind-compat-retirement/v1" ||
		receipt.Date != "2026-08-16" || receipt.BaseCommit == "" || receipt.Scope == "" ||
		receipt.ConsumerClosureBefore.BindContextProductionConsumers != 0 ||
		receipt.ConsumerClosureBefore.BindDefaultSinkProductionConsumers != 0 ||
		receipt.ConsumerClosureBefore.TestOnlyCallSites != 6 ||
		receipt.ConsumerClosureAfter.BindContextCallSites != 0 ||
		receipt.ConsumerClosureAfter.BindDefaultSinkCallSites != 0 ||
		receipt.MigratedTestConsumers == "" || receipt.RemovalReceiptRequired ||
		len(receipt.CatalogItemRemovals) != 0 || len(receipt.RetiredSymbols) != 2 ||
		len(receipt.RetiredBehaviors) != 3 || len(receipt.RetainedSemantics) != 4 ||
		len(receipt.SourceTransitions) != 5 || len(receipt.AllowedWireDeltas) != 0 ||
		len(receipt.Verification) != 5 {
		t.Fatalf("Catalog 通用 binding 退休收据事实不完整：%+v", receipt)
	}
	for _, transition := range receipt.SourceTransitions {
		if transition.Path == "" || transition.FromSHA256 == "" ||
			transition.ToSHA256 == "" || transition.Reason == "" {
			t.Fatalf("Catalog 通用 binding 源码 transition 不完整：%+v", transition)
		}
	}
	return receipt
}

// checkCatalogGenericBindRetirementSourceDigests 校验工作树内对应源码文件的摘要及后继承接。
func checkCatalogGenericBindRetirementSourceDigests(
	repoRoot string,
	receipt catalogGenericBindRetirementReceipt,
) error {
	for _, transition := range receipt.SourceTransitions {
		source, readErr := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(transition.Path)))
		if readErr != nil {
			return readErr
		}
		if got := catalogGenericBindRetirementDigest(source); got != transition.ToSHA256 &&
			!codex0151EvaluationRecoverySupersedes(transition.Path, transition.ToSHA256, got) &&
			!compatibilityCodeRetirementTransitionSupersedes(transition.Path, transition.ToSHA256, got) {
			return fmt.Errorf("Catalog 通用 binding 源码摘要漂移：path=%s got=%s want=%s", transition.Path, got, transition.ToSHA256)
		}
	}
	return nil
}

// checkCatalogGenericBindRetirementSourceExtinction 校验全仓库生产 Go 源码中已退休入口已灭绝，且保留的 attempt 入口未丢失。
func checkCatalogGenericBindRetirementSourceExtinction(repoRoot string) error {
	retiredPatterns := [][]byte{
		[]byte(".BindContext("),
		[]byte("BindDefaultSink("),
	}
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
		for _, pattern := range retiredPatterns {
			if bytes.Contains(source, pattern) {
				return fmt.Errorf("已退休 Catalog 通用 binding 入口重新进入生产源码：path=%s pattern=%s", path, pattern)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	catalogSource, err := os.ReadFile(filepath.Join(repoRoot, "backend/internal/officialegress/catalog.go"))
	if err != nil {
		return err
	}
	executorSource, err := os.ReadFile(filepath.Join(repoRoot, "backend/internal/officialegress/executor.go"))
	if err != nil {
		return err
	}
	for _, retained := range [][]byte{
		[]byte("func (c SinkCatalog) StartAttemptContext("),
		[]byte("func (c SinkCatalog) PreserveAttemptContext("),
		[]byte("func StartDefaultSinkAttempt("),
		[]byte("func PreserveDefaultSinkAttempt("),
	} {
		if !bytes.Contains(catalogSource, retained) {
			return fmt.Errorf("Catalog 通用 binding 退休误删必须保留的 attempt 入口：%s", retained)
		}
	}
	if !bytes.Contains(executorSource, []byte("WithAttemptMetadata(")) {
		return errors.New("Catalog 通用 binding 退休误删 Executor 的终态身份写入路径")
	}
	return nil
}

func TestCatalogGenericBindCompatibilityRetirementReceiptAndSourceExtinction(t *testing.T) {
	repoRoot := filepath.Clean("../../..")
	receipt := readCatalogGenericBindRetirementReceipt(t, repoRoot)

	// 拆分为互不遮蔽的子测试：工作树源码摘要漂移不得阻断退休入口与保留语义断言。
	t.Run("SourceDigests", func(t *testing.T) {
		if err := checkCatalogGenericBindRetirementSourceDigests(repoRoot, receipt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("SourceExtinction", func(t *testing.T) {
		if err := checkCatalogGenericBindRetirementSourceExtinction(repoRoot); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCatalogGenericBindCompatibilityRetirementDriftDoesNotMaskExtinctionFailure(t *testing.T) {
	repoRoot := filepath.Clean("../../..")
	receipt := readCatalogGenericBindRetirementReceipt(t, repoRoot)

	// 在临时仓库根目录同时制造源码摘要漂移与已退休 .BindContext( 回归，验证两类失败各自独立报出。
	fakeRoot := t.TempDir()
	for _, transition := range receipt.SourceTransitions {
		target := filepath.Join(fakeRoot, filepath.FromSlash(transition.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(transition.Path)))
		if err != nil {
			t.Fatal(err)
		}
		if transition.Path == "backend/internal/officialegress/catalog.go" {
			raw = append(append([]byte(nil), raw...), []byte("\n// drift-and-regression x.BindContext(\n")...)
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	executorTarget := filepath.Join(fakeRoot, "backend/internal/officialegress/executor.go")
	if err := os.MkdirAll(filepath.Dir(executorTarget), 0o755); err != nil {
		t.Fatal(err)
	}
	executorRaw, err := os.ReadFile(filepath.Join(repoRoot, "backend/internal/officialegress/executor.go"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executorTarget, executorRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	targetPath := "backend/internal/officialegress/catalog.go"
	wantDigestPrefix := "Catalog 通用 binding 源码摘要漂移" + "：path=" + targetPath
	digestErr := checkCatalogGenericBindRetirementSourceDigests(fakeRoot, receipt)
	if digestErr == nil || !strings.Contains(digestErr.Error(), wantDigestPrefix) ||
		strings.Contains(digestErr.Error(), "已退休") {
		t.Fatalf("期望独立命中目标文件的源码摘要校验失败（target=%q errNil=%v）", targetPath, digestErr == nil)
	}
	extinctionErr := checkCatalogGenericBindRetirementSourceExtinction(fakeRoot)
	if extinctionErr == nil || !strings.Contains(extinctionErr.Error(), "已退休 Catalog 通用 binding 入口重新进入生产源码：") {
		t.Fatalf("期望在摘要漂移同时独立命中退休入口回归（errNil=%v）", extinctionErr == nil)
	}
}

func catalogGenericBindRetirementDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
