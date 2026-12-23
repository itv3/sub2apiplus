package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// 上游合并 source-transition 节点的通用复算：维护目录下每一份上游合并节点都按同一规则逐项
// 复算，取代按上游版本各手写一份测试的做法，新合并的节点无需再加测试。节点格式有 v2（历史，无签发时间）
// 与 v3（写明签发时间 issued_at_utc）两种，按同一规则复算并各自核对签发时间。早期格式（v1、计划式
// v2、扫描器单跳收据）由各自的冻结测试负责，这里只确认它们仍可识别，避免新节点被误判为旧
// 格式而漏检。
const (
	upstreamSourceTransitionGenericGlobService     = "docs/egress/maintenance/upstream-v*-source-transition.json"
	upstreamSourceTransitionGenericSchemaService   = "official-egress-upstream-source-transition/v2"
	upstreamSourceTransitionGenericSchemaV3Service = "official-egress-upstream-source-transition/v3"
	upstreamSourceTransitionLegacySchemaService    = "official-egress-upstream-source-transition/v1"
	upstreamScannerSuccessorSchemaSuffixService    = "-scanner-successor-source-transition/v1"
)

type upstreamSourceTransitionGenericEntryService struct {
	Path              string  `json:"path"`
	OldPath           string  `json:"old_path"`
	Status            string  `json:"status"`
	PredecessorSHA256 *string `json:"predecessor_sha256"`
	CurrentSHA256     *string `json:"current_sha256"`
	Reason            string  `json:"reason"`
}

type upstreamSourceTransitionGenericNodeService struct {
	SchemaVersion       string                                        `json:"schema_version"`
	BaseCommit          string                                        `json:"base_commit"`
	CurrentCommit       string                                        `json:"current_commit"`
	BaseTree            string                                        `json:"base_tree"`
	CurrentTree         string                                        `json:"current_tree"`
	ChainSequence       int                                           `json:"chain_sequence"`
	PredecessorRegister json.RawMessage                               `json:"predecessor_register"`
	Entries             []upstreamSourceTransitionGenericEntryService `json:"entries"`
	EntryCount          int                                           `json:"entry_count"`
	ReasonPolicy        string                                        `json:"reason_policy"`
	Result              string                                        `json:"result"`
	IssuedAtUTC         *string                                       `json:"issued_at_utc"`
	IdentitySHA256      string                                        `json:"identity_sha256"`
}

// upstreamSourceTransitionGenericNodePathsService 返回全部节点格式的收据路径；无法识别的格式直接失败。
func upstreamSourceTransitionGenericNodePathsService(t *testing.T) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("../../..", upstreamSourceTransitionGenericGlobService))
	if err != nil {
		t.Fatal(err)
	}
	var nodes []string
	for _, path := range matches {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("上游 source-transition 收据不是 JSON 对象：%s：%v", path, err)
		}
		var schema string
		if err := json.Unmarshal(probe["schema_version"], &schema); err != nil {
			t.Fatalf("上游 source-transition 收据缺少 schema_version：%s", path)
		}
		_, hasEntries := probe["entries"]
		_, hasPlanTransitions := probe["source_transitions"]
		switch {
		case (schema == upstreamSourceTransitionGenericSchemaService || schema == upstreamSourceTransitionGenericSchemaV3Service) && hasEntries:
			nodes = append(nodes, path)
		case schema == upstreamSourceTransitionGenericSchemaService && hasPlanTransitions,
			schema == upstreamSourceTransitionLegacySchemaService,
			strings.HasSuffix(schema, upstreamScannerSuccessorSchemaSuffixService):
			// 早期格式由各自的冻结测试复算。
		default:
			t.Fatalf("无法识别的上游 source-transition 收据格式：%s（%s）", path, schema)
		}
	}
	if len(nodes) < 2 {
		t.Fatalf("上游 source-transition 节点数量异常：%d", len(nodes))
	}
	return nodes
}

func readUpstreamSourceTransitionGenericNodeService(path string) (upstreamSourceTransitionGenericNodeService, error) {
	var node upstreamSourceTransitionGenericNodeService
	raw, err := os.ReadFile(path)
	if err != nil {
		return node, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&node); err != nil {
		return node, fmt.Errorf("%s：%w", path, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return node, errors.New("上游 source-transition 节点尾部存在额外 JSON：" + path)
	}
	var identityDocument map[string]any
	if err := json.Unmarshal(raw, &identityDocument); err != nil {
		return node, err
	}
	delete(identityDocument, "identity_sha256")
	canonical, err := json.Marshal(identityDocument)
	if err != nil || upstreamMergeFrameworkServiceDigest(append(canonical, '\n')) != node.IdentitySHA256 {
		return node, errors.New("上游 source-transition 节点自摘要不一致：" + path)
	}
	return node, nil
}

// validateUpstreamSourceTransitionGenericNodeServiceStructure 校验节点签发时间、顶层事实、Git tree 与祖先关系、
// 条目静态约束及路径排序，不核对工作树内源码文件的当前摘要。
func validateUpstreamSourceTransitionGenericNodeServiceStructure(node upstreamSourceTransitionGenericNodeService) error {
	if err := upstreamSourceTransitionGenericIssuedAtService(node.SchemaVersion, node.IssuedAtUTC, time.Now()); err != nil {
		return err
	}
	if (node.SchemaVersion != upstreamSourceTransitionGenericSchemaService && node.SchemaVersion != upstreamSourceTransitionGenericSchemaV3Service) ||
		!upstreamSourceTransitionGenericGitObjectService(node.BaseCommit) ||
		!upstreamSourceTransitionGenericGitObjectService(node.CurrentCommit) ||
		!upstreamSourceTransitionGenericGitObjectService(node.BaseTree) ||
		!upstreamSourceTransitionGenericGitObjectService(node.CurrentTree) ||
		node.EntryCount != len(node.Entries) || node.EntryCount == 0 ||
		strings.TrimSpace(node.ReasonPolicy) == "" || node.Result != "generated" ||
		!validOpenAIReplayOOMRepairServiceSHA(node.IdentitySHA256) {
		return errors.New("上游 source-transition 节点顶层事实非法")
	}
	// 每次合并独立成节；带前序登记的链式节点尚无先例，出现时须先补充链尾校验再放行。
	if string(node.PredecessorRegister) != "null" || node.ChainSequence != 1 {
		return errors.New("上游 source-transition 节点带前序登记，通用复算尚未覆盖")
	}
	baseTree, err := upstreamSourceTransitionGenericGitOutputService("rev-parse", node.BaseCommit+"^{tree}")
	if err != nil || baseTree != node.BaseTree {
		return errors.New("上游 source-transition 节点基准 tree 不一致")
	}
	currentTree, err := upstreamSourceTransitionGenericGitOutputService("rev-parse", node.CurrentCommit+"^{tree}")
	if err != nil || currentTree != node.CurrentTree {
		return errors.New("上游 source-transition 节点当前 tree 不一致")
	}
	if upstreamSourceTransitionGenericGitAncestorService(node.BaseCommit, node.CurrentCommit) != nil {
		return errors.New("上游 source-transition 节点提交关系非法")
	}
	if upstreamSourceTransitionGenericGitAncestorService(node.CurrentCommit, "HEAD") != nil {
		return errors.New("上游 source-transition 节点未被当前 HEAD 承接")
	}
	paths := make([]string, 0, len(node.Entries))
	for _, entry := range node.Entries {
		if err := validateUpstreamSourceTransitionGenericEntryServiceStructure(entry); err != nil {
			return err
		}
		paths = append(paths, entry.Path)
	}
	if !slices.IsSorted(paths) || len(paths) != len(slices.Compact(append([]string(nil), paths...))) {
		return errors.New("上游 source-transition 节点路径未严格排序")
	}
	return nil
}

// validateUpstreamSourceTransitionGenericNodeServiceCurrentDigests 校验工作树内所有登记条目的存在性与当前摘要。
func validateUpstreamSourceTransitionGenericNodeServiceCurrentDigests(node upstreamSourceTransitionGenericNodeService) error {
	return validateUpstreamSourceTransitionGenericNodeServiceCurrentDigestsFromRoot("../../..", node)
}

func validateUpstreamSourceTransitionGenericNodeServiceCurrentDigestsFromRoot(repoRoot string, node upstreamSourceTransitionGenericNodeService) error {
	for _, entry := range node.Entries {
		if err := validateUpstreamSourceTransitionGenericEntryServiceDigest(repoRoot, entry); err != nil {
			return err
		}
	}
	return nil
}

func validateUpstreamSourceTransitionGenericNodeService(node upstreamSourceTransitionGenericNodeService) error {
	if err := validateUpstreamSourceTransitionGenericNodeServiceStructure(node); err != nil {
		return err
	}
	return validateUpstreamSourceTransitionGenericNodeServiceCurrentDigests(node)
}

func validateUpstreamSourceTransitionGenericEntryServiceStructure(entry upstreamSourceTransitionGenericEntryService) error {
	if strings.TrimSpace(entry.Path) == "" || filepath.IsAbs(filepath.FromSlash(entry.Path)) ||
		strings.HasPrefix(filepath.ToSlash(entry.Path), "../") || strings.TrimSpace(entry.Reason) == "" {
		return errors.New("上游 source-transition 节点条目非法：" + entry.Path)
	}
	if entry.OldPath != "" && entry.Status != "R" && entry.Status != "C" {
		return errors.New("上游 source-transition 节点 old_path 非法：" + entry.Path)
	}
	switch entry.Status {
	case "A":
		if entry.PredecessorSHA256 != nil || !upstreamSourceTransitionGenericDigestService(entry.CurrentSHA256) {
			return errors.New("上游 source-transition 节点新增条目非法：" + entry.Path)
		}
	case "D":
		if !upstreamSourceTransitionGenericDigestService(entry.PredecessorSHA256) || entry.CurrentSHA256 != nil {
			return errors.New("上游 source-transition 节点删除条目非法：" + entry.Path)
		}
	case "M", "R", "C", "T":
		if !upstreamSourceTransitionGenericDigestService(entry.PredecessorSHA256) ||
			!upstreamSourceTransitionGenericDigestService(entry.CurrentSHA256) {
			return errors.New("上游 source-transition 节点修改条目非法：" + entry.Path)
		}
	default:
		return errors.New("上游 source-transition 节点状态非法：" + entry.Path)
	}
	return nil
}

func validateUpstreamSourceTransitionGenericEntryServiceDigest(repoRoot string, entry upstreamSourceTransitionGenericEntryService) error {
	currentPath := filepath.Join(repoRoot, filepath.FromSlash(entry.Path))
	if entry.CurrentSHA256 == nil {
		if _, err := os.Stat(currentPath); !errors.Is(err, os.ErrNotExist) {
			return errors.New("上游 source-transition 节点删除路径仍存在：" + entry.Path)
		}
		return nil
	}
	raw, err := os.ReadFile(currentPath)
	if err != nil {
		if auditedSourceCurrentStateAcceptedService(entry.Path, *entry.CurrentSHA256, raw, err) {
			return nil
		}
		return errors.New("上游 source-transition 节点路径无法读取：" + entry.Path)
	}
	// 合并之后该路径又被改过时，当前摘要必须能沿已登记的后继边从节点摘要走到。
	digest := upstreamMergeFrameworkServiceDigest(raw)
	if digest != *entry.CurrentSHA256 && !auditedSourceSuccessorReachesService(entry.Path, *entry.CurrentSHA256, digest) {
		return errors.New("上游 source-transition 节点当前摘要不一致：" + entry.Path)
	}
	return nil
}

func validateUpstreamSourceTransitionGenericEntryService(entry upstreamSourceTransitionGenericEntryService) error {
	if err := validateUpstreamSourceTransitionGenericEntryServiceStructure(entry); err != nil {
		return err
	}
	return validateUpstreamSourceTransitionGenericEntryServiceDigest("../../..", entry)
}

// upstreamSourceTransitionGenericIssuedAtService 核对签发时间：v3 节点必须写明 UTC 秒级签发时间且不晚于校验时刻，
// v2 历史节点没有签发时间，也不得补写。
func upstreamSourceTransitionGenericIssuedAtService(schema string, issuedAt *string, now time.Time) error {
	switch schema {
	case upstreamSourceTransitionGenericSchemaService:
		if issuedAt != nil {
			return errors.New("上游 source-transition v2 节点不得带签发时间")
		}
		return nil
	case upstreamSourceTransitionGenericSchemaV3Service:
		if issuedAt == nil {
			return errors.New("上游 source-transition v3 节点缺少签发时间")
		}
		issued, err := time.Parse("2006-01-02T15:04:05Z", *issuedAt)
		if err != nil {
			return errors.New("上游 source-transition v3 节点签发时间格式非法：" + *issuedAt)
		}
		if issued.After(now) {
			return errors.New("上游 source-transition v3 节点签发时间晚于当前时刻：" + *issuedAt)
		}
		return nil
	default:
		return errors.New("上游 source-transition 节点格式非法：" + schema)
	}
}

func upstreamSourceTransitionGenericDigestService(value *string) bool {
	return value != nil && validOpenAIReplayOOMRepairServiceSHA(*value)
}

func upstreamSourceTransitionGenericGitObjectService(value string) bool {
	return len(value) == 40 && strings.Trim(value, "0123456789abcdef") == ""
}

func upstreamSourceTransitionGenericGitOutputService(arguments ...string) (string, error) {
	command := exec.Command("git", arguments...)
	command.Dir = filepath.Join("../../..")
	raw, err := command.Output()
	return strings.TrimSpace(string(raw)), err
}

func upstreamSourceTransitionGenericGitAncestorService(before, after string) error {
	command := exec.Command("git", "merge-base", "--is-ancestor", before, after)
	command.Dir = filepath.Join("../../..")
	return command.Run()
}

func TestUpstreamSourceTransitionNodesAreFrozenService(t *testing.T) {
	paths := upstreamSourceTransitionGenericNodePathsService(t)
	nodes := make([]upstreamSourceTransitionGenericNodeService, 0, len(paths))
	for _, path := range paths {
		node, err := readUpstreamSourceTransitionGenericNodeService(path)
		if err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, node)
	}
	// 拆分结构校验与工作树当前摘要校验，避免普通文件摘要漂移遮蔽节点结构／Git 绑定错误。
	t.Run("Structure", func(t *testing.T) {
		for idx, node := range nodes {
			if err := validateUpstreamSourceTransitionGenericNodeServiceStructure(node); err != nil {
				t.Fatalf("%s：%v", filepath.Base(paths[idx]), err)
			}
		}
	})
	t.Run("CurrentDigests", func(t *testing.T) {
		for idx, node := range nodes {
			if err := validateUpstreamSourceTransitionGenericNodeServiceCurrentDigests(node); err != nil {
				t.Fatalf("%s：%v", filepath.Base(paths[idx]), err)
			}
		}
	})
}

func TestUpstreamSourceTransitionNodesRejectMutationService(t *testing.T) {
	mutatedDigest := sha256.Sum256([]byte("上游 source-transition 变异摘要"))
	for _, path := range upstreamSourceTransitionGenericNodePathsService(t) {
		node, err := readUpstreamSourceTransitionGenericNodeService(path)
		if err != nil {
			t.Fatal(err)
		}
		baseName := filepath.Base(path)
		// 结构类变异只调用结构校验器并断言精确拒绝原因，不受工作树普通源码漂移干扰。
		structureMutations := []struct {
			name        string
			mutate      func(*upstreamSourceTransitionGenericNodeService)
			wantContain string
		}{
			{
				name:        "路径越界",
				mutate:      func(n *upstreamSourceTransitionGenericNodeService) { n.Entries[0].Path = "../越界" },
				wantContain: "上游 source-transition 节点条目非法：../越界",
			},
			{
				name:        "条目计数",
				mutate:      func(n *upstreamSourceTransitionGenericNodeService) { n.EntryCount++ },
				wantContain: "上游 source-transition 节点顶层事实非法",
			},
			{
				name: "签发时间",
				mutate: func(n *upstreamSourceTransitionGenericNodeService) {
					// v2 节点补写签发时间、v3 节点删去签发时间都必须被拒绝。
					if n.IssuedAtUTC == nil {
						value := "2026-10-01T00:00:00Z"
						n.IssuedAtUTC = &value
					} else {
						n.IssuedAtUTC = nil
					}
				},
				wantContain: "签发时间",
			},
			{
				name:        "当前提交",
				mutate:      func(n *upstreamSourceTransitionGenericNodeService) { n.CurrentCommit = n.BaseCommit },
				wantContain: "上游 source-transition 节点当前 tree 不一致",
			},
		}
		for _, tc := range structureMutations {
			mutated := node
			mutated.Entries = append([]upstreamSourceTransitionGenericEntryService(nil), node.Entries...)
			tc.mutate(&mutated)
			err := validateUpstreamSourceTransitionGenericNodeServiceStructure(mutated)
			if err == nil || !strings.Contains(err.Error(), tc.wantContain) {
				t.Fatalf("%s 的 %s 变异未命中期望拒绝原因（want=%q errNil=%v）", baseName, tc.name, tc.wantContain, err == nil)
			}
		}

		// 摘要类变异在隔离的临时仓库根目录里仅验证被篡改的条目，精确命中该路径的当前摘要校验失败。
		var targetEntry upstreamSourceTransitionGenericEntryService
		targetIdx := -1
		for idx, entry := range node.Entries {
			if entry.CurrentSHA256 != nil {
				targetEntry = entry
				targetIdx = idx
				break
			}
		}
		if targetIdx < 0 {
			t.Fatalf("%s 缺少带 CurrentSHA256 的条目", baseName)
		}
		fakeRoot := t.TempDir()
		targetFile := filepath.Join(fakeRoot, filepath.FromSlash(targetEntry.Path))
		if err := os.MkdirAll(filepath.Dir(targetFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetFile, []byte("synthetic-generic-service-node-"+baseName), 0o600); err != nil {
			t.Fatal(err)
		}
		tampered := hex.EncodeToString(mutatedDigest[:])
		tamperedEntry := targetEntry
		tamperedEntry.CurrentSHA256 = &tampered
		digestErr := validateUpstreamSourceTransitionGenericEntryServiceDigest(fakeRoot, tamperedEntry)
		wantDigestErr := "上游 source-transition 节点当前摘要不一致" + "：" + targetEntry.Path
		if digestErr == nil || digestErr.Error() != wantDigestErr {
			t.Fatalf("%s 的当前摘要变异未精确命中目标条目（target=%q errNil=%v）", baseName, targetEntry.Path, digestErr == nil)
		}

		// 反例验证：同一隔离目录与同一节点同时注入普通源码摘要漂移和结构变异，确认两类失败各自独立报出且互不吞掉。
		t.Run("DriftDoesNotMaskStructureMutation/"+baseName, func(t *testing.T) {
			driftRoot := t.TempDir()
			driftedFile := filepath.Join(driftRoot, filepath.FromSlash(targetEntry.Path))
			if err := os.MkdirAll(filepath.Dir(driftedFile), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(driftedFile, []byte("drifted-generic-service-node-"+baseName), 0o600); err != nil {
				t.Fatal(err)
			}

			mutated := node
			mutated.Entries = append([]upstreamSourceTransitionGenericEntryService(nil), node.Entries...)
			mutated.Entries[targetIdx].Status = "X"

			driftErr := validateUpstreamSourceTransitionGenericNodeServiceCurrentDigestsFromRoot(driftRoot, mutated)
			if driftErr == nil || driftErr.Error() != wantDigestErr {
				t.Fatalf("%s 隔离目录未独立命中目标条目的摘要校验失败（target=%q errNil=%v）", baseName, targetEntry.Path, driftErr == nil)
			}
			wantStructErr := "上游 source-transition 节点状态非法：" + targetEntry.Path
			structErr := validateUpstreamSourceTransitionGenericNodeServiceStructure(mutated)
			if structErr == nil || structErr.Error() != wantStructErr {
				t.Fatalf("%s 在存在摘要漂移同时未独立命中状态非法拒绝原因（target=%q errNil=%v）", baseName, targetEntry.Path, structErr == nil)
			}
		})
	}
}

func TestUpstreamSourceTransitionIssuedAtContractService(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	valid := "2026-10-01T11:59:00Z"
	future := "2026-10-01T12:01:00Z"
	malformed := "2026-10-01 11:59:00"
	cases := []struct {
		name     string
		schema   string
		issuedAt *string
		accept   bool
	}{
		{"v2 无签发时间", upstreamSourceTransitionGenericSchemaService, nil, true},
		{"v2 带签发时间", upstreamSourceTransitionGenericSchemaService, &valid, false},
		{"v3 带签发时间", upstreamSourceTransitionGenericSchemaV3Service, &valid, true},
		{"v3 缺签发时间", upstreamSourceTransitionGenericSchemaV3Service, nil, false},
		{"v3 签发时间晚于当前", upstreamSourceTransitionGenericSchemaV3Service, &future, false},
		{"v3 签发时间格式非法", upstreamSourceTransitionGenericSchemaV3Service, &malformed, false},
		{"未知格式", "official-egress-upstream-source-transition/v4", &valid, false},
	}
	for _, testCase := range cases {
		err := upstreamSourceTransitionGenericIssuedAtService(testCase.schema, testCase.issuedAt, now)
		if (err == nil) != testCase.accept {
			t.Fatalf("%s：期望接受=%v，实际错误=%v", testCase.name, testCase.accept, err)
		}
	}
}
