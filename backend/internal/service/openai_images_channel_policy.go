package service

import (
	"context"
	"strings"
)

type openAIImagesChannelPolicyKey struct{}

type openAIImagesChannelPolicy struct {
	groupID        int64
	requestedModel string
	selectionModel string
}

func openAIImagesPolicyForGroup(ctx context.Context, groupID int64) (openAIImagesChannelPolicy, bool) {
	policy, ok := ctx.Value(openAIImagesChannelPolicyKey{}).(openAIImagesChannelPolicy)
	return policy, ok && policy.groupID == groupID
}

// OpenAIImagesSelectionModel 返回用于选号与失败诊断的同一个模型。
func OpenAIImagesSelectionModel(mapping ChannelMappingResult, routingModel string) string {
	if model := strings.TrimSpace(mapping.MappedModel); model != "" {
		return model
	}
	return routingModel
}

// SelectAccountWithSchedulerForImagesMapping 复用入口已解析的第一跳渠道映射；
// 选号使用映射结果，渠道限制仍按照配置分别使用原请求、第一跳或最终账号模型。
func (s *OpenAIGatewayService) SelectAccountWithSchedulerForImagesMapping(
	ctx context.Context,
	groupID *int64,
	sessionHash string,
	requestedModel string,
	routingModel string,
	mapping ChannelMappingResult,
	excludedIDs map[int64]struct{},
	requiredCapability OpenAIImagesCapability,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	selectionModel := OpenAIImagesSelectionModel(mapping, routingModel)
	ctx = context.WithValue(ctx, openAIImagesChannelPolicyKey{}, openAIImagesChannelPolicy{
		groupID: derefGroupID(groupID), requestedModel: requestedModel, selectionModel: selectionModel,
	})
	return s.selectAccountWithSchedulerForImages(ctx, groupID, sessionHash, selectionModel, excludedIDs, requiredCapability)
}

// openAIImagesAccountUpstreamModel 与 API Key、OAuth 和 SetupToken 生图发送端共享；
// 文本 Responses 的透传模型规则不适用于 Images 的账号映射。
func openAIImagesAccountUpstreamModel(account *Account, model string) string {
	mapped := account.GetMappedModel(model)
	if account.Type == AccountTypeOAuth || account.Type == AccountTypeSetupToken {
		return strings.TrimSpace(mapped)
	}
	return mapped
}

// 生图选号只接受该账号实际能转发的模型，避免把模型配置错误当成请求错误。
func openAIImagesAccountAcceptsModel(account *Account, requestedModel string) bool {
	if account == nil {
		return false
	}
	upstreamModel := openAIImagesAccountUpstreamModel(account, requestedModel)
	switch account.Type {
	case AccountTypeOAuth, AccountTypeSetupToken:
		return IsGPTImageGenerationModel(requestedModel) && IsGPTImageGenerationModel(upstreamModel)
	case AccountTypeAPIKey:
		return validateCompatibleImagesModel(requestedModel) == nil && validateCompatibleImagesModel(upstreamModel) == nil
	default:
		return false
	}
}

func (s *OpenAIGatewayService) isOpenAIImagesUpstreamModelRestricted(ctx context.Context, groupID *int64, model string) bool {
	return s.needsUpstreamChannelRestrictionCheck(ctx, groupID) && s.channelService.IsModelRestricted(ctx, *groupID, model)
}
