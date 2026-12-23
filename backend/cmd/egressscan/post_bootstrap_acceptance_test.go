package main

import "testing"

func postBootstrapAcceptanceTestRecord(id, function, rationale string) SinkRecord {
	return SinkRecord{
		ScanCandidateID:    id,
		File:               "backend/internal/service/openai_gateway_chat_completions.go",
		Func:               function,
		Package:            "github.com/Wei-Shaw/sub2api/internal/service",
		Callee:             "(*github.com/Wei-Shaw/sub2api/internal/service.OpenAIGatewayService).doOpenAIHTTPUpstreamForRequest",
		Receiver:           "*github.com/Wei-Shaw/sub2api/internal/service.OpenAIGatewayService",
		SinkKind:           "facade_openai_upstream_req",
		Protocol:           "http",
		SinkType:           "facade",
		ASTFingerprint:     "4fa501ed584c",
		Resolution:         TargetUnknown,
		BuildContexts:      []string{"darwin/arm64", "linux/amd64"},
		RuntimeSinkID:      "codex.responses.chat_completions",
		Purpose:            "user_request.chat_completions",
		Persona:            "codex-cli",
		EndpointEvidence:   "codex_profile",
		Routes:             []string{"POST chatgpt.com/backend-api/codex/responses"},
		Backend:            "http_upstream",
		TargetBackend:      "http_upstream",
		EnforcementState:   "legacy_observe",
		Owner:              "czs",
		MigrationChangeset: "3",
		ExpiryCondition:    "变更集 3 迁入 Executor",
		Rationale:          rationale,
	}
}

func postBootstrapAcceptanceFixture() (map[string]SinkRecord, map[string]SinkRecord) {
	transition := reviewedPostBootstrapSinkTransitions[0]
	before := postBootstrapAcceptanceTestRecord(transition.beforeID,
		"*OpenAIGatewayService.ForwardAsChatCompletions", "旧实现")
	after := postBootstrapAcceptanceTestRecord(transition.afterID,
		"*OpenAIGatewayService.forwardAsChatCompletions", "上游内部 helper")
	addition := reviewedPostBootstrapSinkAdditions[0]
	image := SinkRecord{
		ScanCandidateID:  addition.candidateID,
		Persona:          "out-of-scope",
		EndpointEvidence: "not_applicable",
		SinkKind:         "facade_http_upstream_do",
		Backend:          "-",
		TargetBackend:    "-",
		EnforcementState: "not_applicable",
		Rationale:        addition.rationale,
	}
	return map[string]SinkRecord{before.ScanCandidateID: before}, map[string]SinkRecord{
		after.ScanCandidateID: after, image.ScanCandidateID: image,
	}
}

func TestReviewedPostBootstrapSinkTransitionAcceptsExactSuccessor(t *testing.T) {
	transition := reviewedPostBootstrapSinkTransitions[0]
	before := postBootstrapAcceptanceTestRecord(transition.beforeID,
		"*OpenAIGatewayService.ForwardAsChatCompletions", "旧实现")
	after := postBootstrapAcceptanceTestRecord(transition.afterID,
		"*OpenAIGatewayService.forwardAsChatCompletions", "上游内部 helper")
	oldByID, currentByID := postBootstrapAcceptanceFixture()
	accepted, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID)
	if len(problems) != 0 {
		t.Fatalf("精确 successor 不应失败：%v", problems)
	}
	if _, ok := accepted.acceptedAdded[after.ScanCandidateID]; !ok {
		t.Fatal("successor 未登记为 accepted addition")
	}
	if _, ok := accepted.acceptedRemoved[before.ScanCandidateID]; !ok {
		t.Fatal("旧 candidate 未登记为 accepted removal")
	}
}

func TestReviewedPostBootstrapSinkTransitionRejectsSemanticMutation(t *testing.T) {
	transition := reviewedPostBootstrapSinkTransitions[0]
	after := postBootstrapAcceptanceTestRecord(transition.afterID,
		"*OpenAIGatewayService.forwardAsChatCompletions", "上游内部 helper")
	after.RuntimeSinkID = "codex.responses.other"
	oldByID, currentByID := postBootstrapAcceptanceFixture()
	currentByID[after.ScanCandidateID] = after
	_, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID)
	if len(problems) == 0 {
		t.Fatal("RuntimeSinkID 漂移未被拒绝")
	}
}

func TestReviewedPostBootstrapSinkTransitionRejectsBothGenerations(t *testing.T) {
	transition := reviewedPostBootstrapSinkTransitions[0]
	before := postBootstrapAcceptanceTestRecord(transition.beforeID,
		"*OpenAIGatewayService.ForwardAsChatCompletions", "旧实现")
	oldByID, currentByID := postBootstrapAcceptanceFixture()
	currentByID[before.ScanCandidateID] = before
	_, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID)
	if len(problems) == 0 {
		t.Fatal("新旧两代 candidate 并存未被拒绝")
	}
}

func TestReviewedPostBootstrapSinkAdditionIsOutOfScopeAndFailClosed(t *testing.T) {
	addition := reviewedPostBootstrapSinkAdditions[0]
	_, currentByID := postBootstrapAcceptanceFixture()
	current := currentByID[addition.candidateID]
	oldByID, _ := postBootstrapAcceptanceFixture()
	accepted, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID)
	if len(problems) != 0 {
		t.Fatalf("范围外新增项不应失败：%v", problems)
	}
	if _, ok := accepted.acceptedAdded[current.ScanCandidateID]; !ok {
		t.Fatal("范围外新增项未被接受")
	}
	current.RuntimeSinkID = "unexpected.runtime"
	currentByID[current.ScanCandidateID] = current
	_, problems = validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID)
	if len(problems) == 0 {
		t.Fatal("范围外新增项进入运行时身份后未被拒绝")
	}
}

// pendingAdditionRecords 按登记内容构造合并后应出现的发送点记录（分类字段与审核收据逐字一致），
// 按 mergeGroup 分组、组的顺序与登记顺序一致；每组各自独立地“整组缺失或整组齐全”。
func pendingAdditionRecords(t *testing.T) ([]string, map[string][]SinkRecord) {
	t.Helper()
	var groups []string
	byGroup := make(map[string][]SinkRecord)
	for _, addition := range reviewedPostBootstrapSinkAdditions {
		if !addition.absentBeforeMerge {
			continue
		}
		if _, seen := byGroup[addition.mergeGroup]; !seen {
			groups = append(groups, addition.mergeGroup)
		}
		byGroup[addition.mergeGroup] = append(byGroup[addition.mergeGroup], SinkRecord{
			ScanCandidateID:  addition.candidateID,
			Persona:          addition.persona,
			RuntimeSinkID:    addition.runtimeSinkID,
			Purpose:          addition.purpose,
			EndpointEvidence: addition.endpointEvidence,
			SinkKind:         addition.sinkKind,
			Backend:          addition.backend,
			TargetBackend:    addition.targetBackend,
			EnforcementState: addition.enforcementState,
			Rationale:        addition.rationale,
		})
	}
	return groups, byGroup
}

// 合并前整组缺失、合并后整组齐全都合法；只出现一部分、或出现后分类漂移都必须失败。
// 多个 mergeGroup 各自独立判定：一组齐全时，其余组仍可整组缺失。
func TestReviewedPostBootstrapSinkAdditionPendingGroupIsAllOrNothing(t *testing.T) {
	groups, byGroup := pendingAdditionRecords(t)
	if len(groups) == 0 {
		t.Fatal("没有合并前预先登记的上游新增发送点")
	}

	oldByID, currentByID := postBootstrapAcceptanceFixture()
	accepted, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID)
	if len(problems) != 0 {
		t.Fatalf("合并前各组整组缺失不应失败：%v", problems)
	}
	for _, group := range groups {
		for _, record := range byGroup[group] {
			if _, ok := accepted.acceptedAdded[record.ScanCandidateID]; ok {
				t.Fatalf("尚未出现的候选不应被接受：%s", record.ScanCandidateID)
			}
		}
	}

	for _, group := range groups {
		records := byGroup[group]
		oldByID, currentByID := postBootstrapAcceptanceFixture()
		for _, record := range records {
			currentByID[record.ScanCandidateID] = record
		}
		accepted, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID)
		if len(problems) != 0 {
			t.Fatalf("%s 合并后整组齐全（其余组缺失）不应失败：%v", group, problems)
		}
		for _, record := range records {
			if _, ok := accepted.acceptedAdded[record.ScanCandidateID]; !ok {
				t.Fatalf("%s 合并后出现的候选未被接受：%s", group, record.ScanCandidateID)
			}
		}

		// 只有一条的组没有“只出现一部分”的情形（删掉唯一一条就是整组缺失，合法）；sink-registration-draft
		// 按批次起草，上游一个版本只新增一个发送点时就是这种组（UM-25）。
		if len(records) >= 2 {
			delete(currentByID, records[0].ScanCandidateID)
			if _, problems = validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID); len(problems) == 0 {
				t.Fatalf("%s 整组只出现一部分未被拒绝", group)
			}
		}

		drifted := records[0]
		drifted.RuntimeSinkID = "unexpected.runtime"
		currentByID[drifted.ScanCandidateID] = drifted
		if _, problems = validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID); len(problems) == 0 {
			t.Fatalf("%s 出现后进入运行时身份未被拒绝", group)
		}
	}

	// 全部组同时齐全（连续两次合并都已完成）同样合法。
	oldByID, currentByID = postBootstrapAcceptanceFixture()
	for _, group := range groups {
		for _, record := range byGroup[group] {
			currentByID[record.ScanCandidateID] = record
		}
	}
	if _, problems = validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID); len(problems) != 0 {
		t.Fatalf("各组都已齐全不应失败：%v", problems)
	}
}

// TestUpstreamV0232PendingAdditionsGroupContractAndClassification 验证 v0232 合并前预登记组
// 精确覆盖 5 个核实后的范围外发送点，且现有 classify 规则对其分类结果与预登记边界完全一致、
// 不触发 legacy_observe 到期字段，部分出现或字段漂移均失败关闭。
func TestUpstreamV0232PendingAdditionsGroupContractAndClassification(t *testing.T) {
	const groupName = "upstream-v0232-additions"

	expectedSinks := []struct {
		candidateID string
		file        string
		function    string
		sinkKind    string
	}{
		{
			candidateID: "github.com/Wei-Shaw/sub2api/internal/pkg/websearch.*ExaProvider.Search@backend/internal/pkg/websearch/exa.go#net_http_client_do#1",
			file:        "backend/internal/pkg/websearch/exa.go",
			function:    "*ExaProvider.Search",
			sinkKind:    "net_http_client_do",
		},
		{
			candidateID: "github.com/Wei-Shaw/sub2api/internal/pkg/websearch.*SearchAPIProvider.Search@backend/internal/pkg/websearch/searchapi.go#net_http_client_do#1",
			file:        "backend/internal/pkg/websearch/searchapi.go",
			function:    "*SearchAPIProvider.Search",
			sinkKind:    "net_http_client_do",
		},
		{
			candidateID: "github.com/Wei-Shaw/sub2api/internal/service.*GeminiMessagesCompatService.ForwardInteractions@backend/internal/service/gemini_interactions_service.go#facade_http_upstream_do#1",
			file:        "backend/internal/service/gemini_interactions_service.go",
			function:    "*GeminiMessagesCompatService.ForwardInteractions",
			sinkKind:    "facade_http_upstream_do",
		},
		{
			candidateID: "github.com/Wei-Shaw/sub2api/internal/service.*GeminiMessagesCompatService.forwardClaudeBodyAsOpenAI@backend/internal/service/gemini_chat_completions_compat_service.go#facade_http_upstream_do#1",
			file:        "backend/internal/service/gemini_chat_completions_compat_service.go",
			function:    "*GeminiMessagesCompatService.forwardClaudeBodyAsOpenAI",
			sinkKind:    "facade_http_upstream_do",
		},
		{
			candidateID: "github.com/Wei-Shaw/sub2api/internal/service.*UpstreamBillingProbeService.fetchBilling@backend/internal/service/upstream_billing_probe.go#facade_http_upstream_do_tls#1",
			file:        "backend/internal/service/upstream_billing_probe.go",
			function:    "*UpstreamBillingProbeService.fetchBilling",
			sinkKind:    "facade_http_upstream_do_tls",
		},
	}

	registered := make(map[string]postBootstrapSinkAddition)
	for _, addition := range reviewedPostBootstrapSinkAdditions {
		if addition.mergeGroup != groupName {
			continue
		}
		if _, dup := registered[addition.candidateID]; dup {
			t.Fatalf("%s 存在重复登记：%s", groupName, addition.candidateID)
		}
		registered[addition.candidateID] = addition
	}
	if len(registered) != len(expectedSinks) {
		t.Fatalf("%s 登记条数=%d，期望 %d", groupName, len(registered), len(expectedSinks))
	}

	rawRecords := make([]SinkRecord, 0, len(expectedSinks))
	for _, spec := range expectedSinks {
		addition, ok := registered[spec.candidateID]
		if !ok {
			t.Fatalf("%s 缺少精确发送点：%s", groupName, spec.candidateID)
		}
		if !addition.absentBeforeMerge {
			t.Fatalf("%s 必须标记 absentBeforeMerge=true：%s", groupName, spec.candidateID)
		}
		if addition.persona != "out-of-scope" || addition.runtimeSinkID != "" ||
			addition.purpose != "" || addition.endpointEvidence != "not_applicable" ||
			addition.sinkKind != spec.sinkKind || addition.backend != "-" ||
			addition.targetBackend != "-" || addition.enforcementState != "not_applicable" {
			t.Fatalf("%s 安全边界字段异常：%+v", spec.candidateID, addition)
		}
		rawRecords = append(rawRecords, SinkRecord{
			ScanCandidateID: spec.candidateID,
			File:            spec.file,
			Func:            spec.function,
			SinkKind:        spec.sinkKind,
		})
	}

	classified, unclassified := applyClassification(rawRecords)
	if len(unclassified) != 0 {
		t.Fatalf("%s 存在未命中 classify 规则的候选：%v", groupName, unclassified)
	}
	if len(classified) != len(expectedSinks) {
		t.Fatalf("%s 分类后条数=%d，期望 %d", groupName, len(classified), len(expectedSinks))
	}

	// 验证经 classify.go 实际分类后的记录在整组齐全时通过验收，且不带 legacy_observe 到期字段。
	oldByID, currentByID := postBootstrapAcceptanceFixture()
	for _, rec := range classified {
		if rec.ExpiryCondition != "" || rec.EnforcementState != "not_applicable" {
			t.Fatalf("%s 范围外候选不应携带到期条件或非 not_applicable 状态：%+v", rec.ScanCandidateID, rec)
		}
		currentByID[rec.ScanCandidateID] = rec
	}
	accepted, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID)
	if len(problems) != 0 {
		t.Fatalf("%s 经 classify 分类后整组齐全不应失败：%v", groupName, problems)
	}
	for _, rec := range classified {
		if _, ok := accepted.acceptedAdded[rec.ScanCandidateID]; !ok {
			t.Fatalf("%s 候选未被接受：%s", groupName, rec.ScanCandidateID)
		}
	}

	// 只出现 1/5 条必须被拒绝。
	_, partialOne := postBootstrapAcceptanceFixture()
	partialOne[classified[0].ScanCandidateID] = classified[0]
	if _, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, partialOne); len(problems) == 0 {
		t.Fatalf("%s 只出现 1/%d 条未被拒绝", groupName, len(classified))
	}

	// 出现后 sinkKind 漂移必须被拒绝。
	mutated := classified[0]
	mutated.SinkKind = "facade_http_upstream_do"
	currentByID[mutated.ScanCandidateID] = mutated
	if _, problems := validateReviewedPostBootstrapSinkAcceptance(oldByID, currentByID); len(problems) == 0 {
		t.Fatalf("%s 出现后 sinkKind 漂移未被拒绝", groupName)
	}
}
