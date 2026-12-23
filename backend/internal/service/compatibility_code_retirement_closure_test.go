package service

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	compatibilityCodeRetirementClosureSHA256 = "82144fed8f781291c8b8c48aeba33da7dcc2237f892faa424fadec102b8122b0"
	multiPersonaControlTestTransitionSHA256  = "bb9b3e749dcc705b11d7b22bf2d6bb6f7d04bba8a1ccf5d9ae54d04475f21814"
	multiPersonaControlTestV2SHA256          = "28945ae3f0adf1a7746b8015e8d700ca9b664ab4357b594e7098c33e0aa1595a"
)

type compatibilityClosureArtifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type compatibilityClosureOccurrence struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
	Count   int    `json:"count"`
}

type compatibilityClosureRetiredCandidate struct {
	ID                        string   `json:"id"`
	RetiredSymbols            []string `json:"retired_symbols"`
	Replacement               string   `json:"replacement"`
	ProductionConsumersBefore int      `json:"production_consumers_before"`
	TestConsumersBefore       int      `json:"test_consumers_before"`
	ProductionConsumersAfter  int      `json:"production_consumers_after"`
	TestConsumersAfter        int      `json:"test_consumers_after"`
}

type compatibilityClosureRetainedCandidate struct {
	ID                  string                           `json:"id"`
	Reason              string                           `json:"reason"`
	RequiredOccurrences []compatibilityClosureOccurrence `json:"required_occurrences"`
}

type compatibilityClosureForbiddenOccurrence struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
}

type compatibilityClosureMarkerOccurrence struct {
	Path   string `json:"path"`
	Marker string `json:"marker"`
}

type compatibilityClosureSourceTransition struct {
	Path       string `json:"path"`
	FromSHA256 string `json:"from_sha256"`
	ToSHA256   string `json:"to_sha256"`
	Reason     string `json:"reason,omitempty"`
}

type compatibilityCodeRetirementClosure struct {
	SchemaVersion            string                                    `json:"schema_version"`
	Date                     string                                    `json:"date"`
	BaseCommit               string                                    `json:"base_commit"`
	Scope                    string                                    `json:"scope"`
	PriorRetirementReceipts  []compatibilityClosureArtifact            `json:"prior_retirement_receipts"`
	RetiredCandidates        []compatibilityClosureRetiredCandidate    `json:"retired_candidates"`
	RetainedCandidates       []compatibilityClosureRetainedCandidate   `json:"retained_candidates"`
	ForbiddenOccurrences     []compatibilityClosureForbiddenOccurrence `json:"forbidden_current_occurrences"`
	DiscoveryMarkers         []string                                  `json:"discovery_markers"`
	AllowedMarkerOccurrences []compatibilityClosureMarkerOccurrence    `json:"allowed_marker_occurrences"`
	SourceTransitions        []compatibilityClosureSourceTransition    `json:"source_transitions"`
	CatalogItemRemovals      []string                                  `json:"catalog_item_removals"`
	RemovalReceiptRequired   bool                                      `json:"removal_receipt_required"`
	AllowedWireDeltas        []string                                  `json:"allowed_wire_deltas"`
	ClosureResult            string                                    `json:"closure_result"`
	Verification             []string                                  `json:"verification"`
}

// readCompatibilityCodeRetirementClosure 仅校验不可变闭集收据文件自身摘要与结构事实，不核对工作树源码摘要。
func readCompatibilityCodeRetirementClosure(
	t *testing.T,
	repoRoot string,
) compatibilityCodeRetirementClosure {
	t.Helper()
	receiptPath := filepath.Join(
		repoRoot,
		"docs/egress/maintenance/compatibility-code-retirement-closure.json",
	)
	raw, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := compatibilityClosureDigest(raw); got != compatibilityCodeRetirementClosureSHA256 {
		t.Fatalf("兼容代码退休闭集收据漂移：got=%s want=%s", got, compatibilityCodeRetirementClosureSHA256)
	}

	var closure compatibilityCodeRetirementClosure
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&closure); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatal("兼容代码退休闭集收据尾部存在额外 JSON")
	}
	if closure.SchemaVersion != "official-egress.compatibility-code-retirement-closure/v1" ||
		closure.Date != "2026-08-16" || closure.BaseCommit == "" || closure.Scope == "" ||
		len(closure.PriorRetirementReceipts) != 6 || len(closure.RetiredCandidates) != 2 ||
		len(closure.RetainedCandidates) != 6 || len(closure.ForbiddenOccurrences) != 7 ||
		len(closure.DiscoveryMarkers) != 6 || len(closure.AllowedMarkerOccurrences) != 6 ||
		len(closure.SourceTransitions) != 21 || len(closure.CatalogItemRemovals) != 0 ||
		closure.RemovalReceiptRequired || len(closure.AllowedWireDeltas) != 0 ||
		closure.ClosureResult != "complete" || len(closure.Verification) != 7 {
		t.Fatalf("兼容代码退休闭集事实不完整：%+v", closure)
	}
	for _, retired := range closure.RetiredCandidates {
		if retired.ID == "" || len(retired.RetiredSymbols) == 0 || retired.Replacement == "" ||
			retired.ProductionConsumersBefore < 0 || retired.TestConsumersBefore < 0 ||
			retired.ProductionConsumersAfter != 0 || retired.TestConsumersAfter != 0 {
			t.Fatalf("退休候选闭集非法：%+v", retired)
		}
	}
	for _, transition := range closure.SourceTransitions {
		if transition.Path == "" || transition.FromSHA256 == "" || transition.ToSHA256 == "" {
			t.Fatalf("兼容代码源码 transition 不完整：%+v", transition)
		}
	}
	for _, retained := range closure.RetainedCandidates {
		if retained.ID == "" || retained.Reason == "" || len(retained.RequiredOccurrences) == 0 {
			t.Fatalf("必须保留候选缺少机器事实：%+v", retained)
		}
	}
	return closure
}

// checkCompatibilityCodeRetirementClosureBehavior 校验禁现片段、保留候选消费者闭集、发现标记闭集与 OAuth refresh 失败关闭链。
func checkCompatibilityCodeRetirementClosureBehavior(
	repoRoot string,
	closure compatibilityCodeRetirementClosure,
) error {
	for _, forbidden := range closure.ForbiddenOccurrences {
		source, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(forbidden.Path)))
		if err != nil {
			return err
		}
		if bytes.Contains(source, []byte(forbidden.Pattern)) {
			return fmt.Errorf("已退休兼容代码重新出现：path=%s pattern=%q", forbidden.Path, forbidden.Pattern)
		}
	}

	for _, retained := range closure.RetainedCandidates {
		for _, occurrence := range retained.RequiredOccurrences {
			source, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(occurrence.Path)))
			if err != nil {
				return err
			}
			if got := bytes.Count(source, []byte(occurrence.Pattern)); got != occurrence.Count {
				return fmt.Errorf("必须保留候选消费者闭集漂移：id=%s path=%s pattern=%q got=%d want=%d", retained.ID, occurrence.Path, occurrence.Pattern, got, occurrence.Count)
			}
		}
	}

	if err := checkCompatibilityDiscoveryMarkerClosure(repoRoot, closure); err != nil {
		return err
	}

	oauthService, err := os.ReadFile(filepath.Join(repoRoot, "backend/internal/service/openai_oauth_service.go"))
	if err != nil {
		return err
	}
	for _, required := range [][]byte{
		[]byte("OPENAI_OAUTH_REFRESH_DECODER_MISSING"),
		[]byte("OPENAI_OAUTH_RELEASE_RUNTIME_MISSING"),
		[]byte("decoder.DecodeRefreshResponse"),
		[]byte("s.executeOAuthRefresh("),
	} {
		if !bytes.Contains(oauthService, required) {
			return fmt.Errorf("OAuth refresh 当前失败关闭链缺失：%s", required)
		}
	}
	oauthTests, err := os.ReadFile(filepath.Join(repoRoot, "backend/internal/service/openai_oauth_service_refresh_test.go"))
	if err != nil {
		return err
	}
	for _, required := range [][]byte{
		[]byte("TestOpenAIOAuthService_RefreshMissingDecoderFailsClosed"),
		[]byte("TestOpenAIOAuthService_RefreshMissingRuntimeFailsClosed"),
		[]byte("newOfficialEgressTransitionRuntimeWithExecutor("),
	} {
		if !bytes.Contains(oauthTests, required) {
			return fmt.Errorf("OAuth refresh 退休正反测试缺失：%s", required)
		}
	}
	return nil
}

func TestCompatibilityCodeRetirementClosureIsComplete(t *testing.T) {
	repoRoot := filepath.Clean("../../..")
	closure := readCompatibilityCodeRetirementClosure(t, repoRoot)

	// 拆分为互不遮蔽的子测试：工作树源码摘要漂移不得阻断禁现符号、发现标记闭集与 OAuth 失败关闭链断言。
	t.Run("SourceDigests", func(t *testing.T) {
		multiPersonaTransitions := []map[string]compatibilityClosureSourceTransition{
			loadMultiPersonaControlTestTransition(t, repoRoot),
			loadMultiPersonaControlTestTransitionV2(t, repoRoot),
		}
		for _, artifact := range closure.PriorRetirementReceipts {
			assertCompatibilityClosureFileDigest(
				t, repoRoot, artifact.Path, artifact.SHA256, multiPersonaTransitions...,
			)
		}
		for _, transition := range closure.SourceTransitions {
			assertCompatibilityClosureFileDigest(
				t, repoRoot, transition.Path, transition.ToSHA256, multiPersonaTransitions...,
			)
		}
	})
	t.Run("BehaviorClosure", func(t *testing.T) {
		if err := checkCompatibilityCodeRetirementClosureBehavior(repoRoot, closure); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCompatibilityCodeRetirementClosureDriftDoesNotMaskBehaviorFailure(t *testing.T) {
	repoRoot := filepath.Clean("../../..")
	closure := readCompatibilityCodeRetirementClosure(t, repoRoot)

	// 构造临时仓库根目录：复制首个禁现目标文件并同时注入源码摘要漂移与禁现符号，验证两类失败各自独立报出。
	fakeRoot := t.TempDir()
	forbidden := closure.ForbiddenOccurrences[0]
	target := filepath.Join(fakeRoot, filepath.FromSlash(forbidden.Path))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(forbidden.Path)))
	if err != nil {
		t.Fatal(err)
	}
	mutated := append(append([]byte(nil), raw...), []byte("\n// drift-and-regression "+forbidden.Pattern+"\n")...)
	if err := os.WriteFile(target, mutated, 0o600); err != nil {
		t.Fatal(err)
	}

	var matchedTransition compatibilityClosureSourceTransition
	for _, transition := range closure.SourceTransitions {
		if transition.Path == forbidden.Path {
			matchedTransition = transition
			break
		}
	}
	if matchedTransition.Path == "" {
		matchedTransition = closure.SourceTransitions[0]
		driftTarget := filepath.Join(fakeRoot, filepath.FromSlash(matchedTransition.Path))
		if err := os.MkdirAll(filepath.Dir(driftTarget), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(driftTarget, []byte("// drifted\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 不依赖工作树中其它历史测试文件的当前摘要，直接验证被注入漂移的临时路径触发摘要校验失败且行为闭集独立报出回归。
	targetPath := matchedTransition.Path
	wantDigestPrefix := "兼容代码闭集文件摘要漂移" + "：path=" + targetPath
	digestErr := checkCompatibilityClosureFileDigest(fakeRoot, targetPath, matchedTransition.ToSHA256)
	if digestErr == nil || !strings.Contains(digestErr.Error(), wantDigestPrefix) ||
		strings.Contains(digestErr.Error(), "已退休兼容代码重新出现") {
		t.Fatalf("期望独立命中目标文件的闭集摘要校验失败（target=%q errNil=%v）", targetPath, digestErr == nil)
	}
	behaviorErr := checkCompatibilityCodeRetirementClosureBehavior(fakeRoot, closure)
	if behaviorErr == nil || !strings.Contains(behaviorErr.Error(), "已退休兼容代码重新出现：path=") {
		t.Fatalf("期望在摘要漂移同时独立命中禁现兼容代码回归（errNil=%v）", behaviorErr == nil)
	}
}

func checkCompatibilityClosureFileDigest(
	repoRoot string,
	path string,
	want string,
	multiPersonaTransitions ...map[string]compatibilityClosureSourceTransition,
) error {
	source, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(path)))
	if err != nil {
		return err
	}
	got := compatibilityClosureDigest(source)
	expected := want
	for _, transitions := range multiPersonaTransitions {
		if transition, ok := transitions[path]; ok {
			if transition.FromSHA256 != expected || strings.TrimSpace(transition.Reason) == "" {
				return fmt.Errorf("多 Persona 测试 transition 未连续承接摘要：path=%s got=%s want=%s",
					path, transition.FromSHA256, expected)
			}
			expected = transition.ToSHA256
		}
	}
	if got != expected &&
		!codex0151EvaluationRecoverySupersedesCompatibilityClosureService(path, expected, want, got) &&
		!upstreamMergeFrameworkTransitionSupersedesService(path, expected, got) &&
		!upstreamMergeFrameworkTransitionSupersedesService(path, want, got) &&
		!claudeFWGTestTransitionSupersedesService(path, expected, got) &&
		!claudeFWGSourceTransitionSupersedesService(path, expected, got) &&
		!versionLeakDebtTransitionSupersedes(path, want, got) &&
		!upstreamV0177SourceTransitionSupersedes(path, want, got) &&
		!upstreamV0180EgressPrerequisiteTransitionSupersedesService(path, expected, got) &&
		!upstreamV0180EgressPrerequisiteTransitionSupersedesService(path, want, got) {
		return fmt.Errorf("兼容代码闭集文件摘要漂移：path=%s got=%s want=%s", path, got, expected)
	}
	return nil
}

func assertCompatibilityClosureFileDigest(
	t *testing.T,
	repoRoot string,
	path string,
	want string,
	multiPersonaTransitions ...map[string]compatibilityClosureSourceTransition,
) {
	t.Helper()
	if err := checkCompatibilityClosureFileDigest(repoRoot, path, want, multiPersonaTransitions...); err != nil {
		t.Fatal(err)
	}
}

// codex0151EvaluationRecoverySupersedesCompatibilityClosureService 先用既有闭集
// 到达本次 transition 的 from 摘要，再用有界恢复图到达当前摘要。
func codex0151EvaluationRecoverySupersedesCompatibilityClosureService(
	path, expected, want, currentDigest string,
) bool {
	if codex0151CurrentSourceDigestAcceptedService(path, expected, currentDigest) ||
		codex0151CurrentSourceDigestAcceptedService(path, want, currentDigest) {
		return true
	}
	if codex0151EvaluationRecoverySupersedesService(path, expected, currentDigest) ||
		codex0151EvaluationRecoverySupersedesService(path, want, currentDigest) {
		return true
	}
	receipt, err := loadCodex0151EvaluationRecoveryService()
	if err != nil {
		return false
	}
	for _, transition := range receipt.Transitions {
		if transition.Path != path ||
			!codex0151EvaluationRecoverySupersedesService(
				path, transition.FromSHA256, currentDigest,
			) {
			continue
		}
		if upstreamMergeFrameworkTransitionSupersedesService(path, expected, transition.FromSHA256) ||
			upstreamMergeFrameworkTransitionSupersedesService(path, want, transition.FromSHA256) ||
			claudeFWGTestTransitionSupersedesService(path, expected, transition.FromSHA256) ||
			claudeFWGSourceTransitionSupersedesService(path, expected, transition.FromSHA256) ||
			versionLeakDebtTransitionSupersedes(path, want, transition.FromSHA256) ||
			upstreamV0177SourceTransitionSupersedes(path, want, transition.FromSHA256) ||
			upstreamV0180EgressPrerequisiteTransitionSupersedesService(path, expected, transition.FromSHA256) ||
			upstreamV0180EgressPrerequisiteTransitionSupersedesService(path, want, transition.FromSHA256) {
			return true
		}
	}
	return false
}

func loadMultiPersonaControlTestTransition(
	t *testing.T,
	repoRoot string,
) map[string]compatibilityClosureSourceTransition {
	t.Helper()
	path := filepath.Join(
		repoRoot,
		"docs/egress/maintenance/multi-persona-control-test-transition.json",
	)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := compatibilityClosureDigest(raw); got != multiPersonaControlTestTransitionSHA256 {
		t.Fatalf("多 Persona 控制层测试 transition 漂移：got=%s want=%s",
			got, multiPersonaControlTestTransitionSHA256)
	}
	var receipt struct {
		SchemaVersion         string                                 `json:"schema_version"`
		PriorTransition       string                                 `json:"prior_transition"`
		PriorTransitionSHA256 string                                 `json:"prior_transition_sha256"`
		Transitions           []compatibilityClosureSourceTransition `json:"transitions"`
		Result                string                                 `json:"result"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatal("多 Persona 控制层测试 transition 尾部存在额外 JSON")
	}
	if receipt.SchemaVersion != "official-egress-multi-persona-control-test-transition/v1" ||
		receipt.PriorTransition != "docs/egress/maintenance/multi-persona-control-source-transition.json" ||
		receipt.PriorTransitionSHA256 != multiPersonaControlSourceTransitionSHA256 ||
		receipt.Result != "passed" || len(receipt.Transitions) != 2 {
		t.Fatalf("多 Persona 控制层测试 transition 顶层事实非法：%+v", receipt)
	}
	result := make(map[string]compatibilityClosureSourceTransition, len(receipt.Transitions))
	paths := make([]string, 0, len(receipt.Transitions))
	for _, transition := range receipt.Transitions {
		if transition.Path == "" || transition.FromSHA256 == "" ||
			transition.ToSHA256 == "" || strings.TrimSpace(transition.Reason) == "" {
			t.Fatalf("多 Persona 控制层测试 transition 条目不完整：%+v", transition)
		}
		if _, duplicate := result[transition.Path]; duplicate {
			t.Fatalf("多 Persona 控制层测试 transition 路径重复：%s", transition.Path)
		}
		paths = append(paths, transition.Path)
		result[transition.Path] = transition
	}
	if !sort.StringsAreSorted(paths) {
		t.Fatalf("多 Persona 控制层测试 transition 路径未排序：%v", paths)
	}
	return result
}

func loadMultiPersonaControlTestTransitionV2(
	t *testing.T,
	repoRoot string,
) map[string]compatibilityClosureSourceTransition {
	t.Helper()
	path := filepath.Join(
		repoRoot,
		"docs/egress/maintenance/multi-persona-control-test-transition-v2.json",
	)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := compatibilityClosureDigest(raw); got != multiPersonaControlTestV2SHA256 {
		t.Fatalf("多 Persona 控制层 v2 测试 transition 漂移：got=%s want=%s",
			got, multiPersonaControlTestV2SHA256)
	}
	var receipt struct {
		SchemaVersion          string                                 `json:"schema_version"`
		PriorTransition        string                                 `json:"prior_transition"`
		PriorTransitionSHA256  string                                 `json:"prior_transition_sha256"`
		SourceTransition       string                                 `json:"source_transition"`
		SourceTransitionSHA256 string                                 `json:"source_transition_sha256"`
		Transitions            []compatibilityClosureSourceTransition `json:"transitions"`
		Result                 string                                 `json:"result"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatal("多 Persona 控制层 v2 测试 transition 尾部存在额外 JSON")
	}
	if receipt.SchemaVersion != "official-egress-multi-persona-control-test-transition/v2" ||
		receipt.PriorTransition !=
			"docs/egress/maintenance/multi-persona-control-test-transition.json" ||
		receipt.PriorTransitionSHA256 != multiPersonaControlTestTransitionSHA256 ||
		receipt.SourceTransition !=
			"docs/egress/maintenance/multi-persona-control-source-transition-v2.json" ||
		receipt.SourceTransitionSHA256 != multiPersonaControlSourceV2SHA256 ||
		receipt.Result != "passed" || len(receipt.Transitions) != 3 {
		t.Fatalf("多 Persona 控制层 v2 测试 transition 顶层事实非法：%+v", receipt)
	}
	result := make(map[string]compatibilityClosureSourceTransition, len(receipt.Transitions))
	paths := make([]string, 0, len(receipt.Transitions))
	for _, transition := range receipt.Transitions {
		if transition.Path == "" || transition.FromSHA256 == "" ||
			transition.ToSHA256 == "" || strings.TrimSpace(transition.Reason) == "" {
			t.Fatalf("多 Persona 控制层 v2 测试 transition 条目不完整：%+v", transition)
		}
		if _, duplicate := result[transition.Path]; duplicate {
			t.Fatalf("多 Persona 控制层 v2 测试 transition 路径重复：%s", transition.Path)
		}
		current := readCompatibilityClosureSource(t, repoRoot, transition.Path)
		if got := compatibilityClosureDigest(current); got != transition.ToSHA256 &&
			!claudeFWGTestTransitionSupersedesService(
				transition.Path, transition.ToSHA256, got,
			) &&
			!fwEObservationSourceTransitionSupersedes(
				transition.Path, transition.ToSHA256, got,
			) {
			t.Fatalf("多 Persona 控制层 v2 测试源码漂移：path=%s got=%s want=%s",
				transition.Path, got, transition.ToSHA256)
		}
		paths = append(paths, transition.Path)
		result[transition.Path] = transition
	}
	if !sort.StringsAreSorted(paths) {
		t.Fatalf("多 Persona 控制层 v2 测试 transition 路径未排序：%v", paths)
	}
	return result
}

func readCompatibilityClosureSource(t *testing.T, repoRoot, path string) []byte {
	t.Helper()
	source, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(path)))
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func checkCompatibilityDiscoveryMarkerClosure(
	repoRoot string,
	closure compatibilityCodeRetirementClosure,
) error {
	want := make(map[string]int, len(closure.AllowedMarkerOccurrences))
	for _, occurrence := range closure.AllowedMarkerOccurrences {
		key := occurrence.Path + "\x00" + occurrence.Marker
		want[key]++
	}

	got := make(map[string]int)
	for _, root := range []string{
		"backend/internal/service",
		"backend/internal/officialegress",
	} {
		absoluteRoot := filepath.Join(repoRoot, filepath.FromSlash(root))
		if err := filepath.WalkDir(absoluteRoot, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, openErr := os.Open(path)
			if openErr != nil {
				return openErr
			}
			defer func() { _ = file.Close() }()
			relativePath, relativeErr := filepath.Rel(repoRoot, path)
			if relativeErr != nil {
				return relativeErr
			}
			relativePath = filepath.ToSlash(relativePath)
			scanner := bufio.NewScanner(file)
			for scanner.Scan() {
				line := scanner.Text()
				for _, marker := range closure.DiscoveryMarkers {
					if strings.Contains(line, marker) {
						got[relativePath+"\x00"+marker]++
					}
				}
			}
			return scanner.Err()
		}); err != nil {
			return err
		}
	}

	if !compatibilityClosureStringCountsEqual(got, want) {
		return fmt.Errorf("出现未分类兼容标记或批准标记消失：got=%v want=%v", sortedCompatibilityClosureCounts(got), sortedCompatibilityClosureCounts(want))
	}
	return nil
}

func compatibilityClosureStringCountsEqual(left, right map[string]int) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

func sortedCompatibilityClosureCounts(values map[string]int) []string {
	result := make([]string, 0, len(values))
	for key, count := range values {
		result = append(result, strings.ReplaceAll(key, "\x00", " :: ")+"="+strconv.Itoa(count))
	}
	sort.Strings(result)
	return result
}

func compatibilityClosureDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
