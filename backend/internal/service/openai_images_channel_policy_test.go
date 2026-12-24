//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIImagesChannelPolicyAcrossSchedulers(t *testing.T) {
	const requested = "gpt-image-1"
	const mapped = "gpt-image-2"
	const upstream = "gpt-image-2.5-flare"
	groupID := int64(3130)
	cases := []struct {
		name    string
		source  string
		priced  string
		allowed bool
	}{
		{"原请求允许", BillingModelSourceRequested, requested, true},
		{"原请求不在定价范围", BillingModelSourceRequested, mapped, false},
		{"第一跳允许", BillingModelSourceChannelMapped, mapped, true},
		{"第一跳不在定价范围", BillingModelSourceChannelMapped, upstream, false},
		{"实际发送模型允许", BillingModelSourceUpstream, upstream, true},
		{"实际发送模型不在定价范围", BillingModelSourceUpstream, mapped, false},
	}
	for _, mode := range openAIImageSizeSchedulerModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					account := newOpenAIImageSizeTestAccount(21, 0)
					account.Credentials = map[string]any{"model_mapping": map[string]any{mapped: upstream}}
					// Images 仍会应用账号映射，不能套用文本透传的上游模型规则。
					account.Extra["openai_passthrough"] = true
					require.True(t, account.IsOpenAIPassthroughEnabled())
					svc := newOpenAIImageSizeSchedulerTestService(mode, []Account{account}, nil, schedulerTestConcurrencyCache{})
					svc.channelService = NewChannelService(&mockChannelRepository{
						listAllFn: func(context.Context) ([]Channel, error) {
							return []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{groupID}, RestrictModels: true,
								BillingModelSource: tc.source,
								ModelPricing:       []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{tc.priced}}},
								ModelMapping:       map[string]map[string]string{PlatformOpenAI: {requested: mapped, mapped: upstream}},
							}}, nil
						},
						getGroupPlatformsFn: func(context.Context, []int64) (map[int64]string, error) {
							return map[int64]string{groupID: PlatformOpenAI}, nil
						},
					}, nil, nil, nil, nil)
					ctx := context.Background()
					mapping, _ := svc.ResolveChannelMappingAndRestrict(ctx, &groupID, requested)
					require.Equal(t, mapped, mapping.MappedModel)
					selection, _, err := svc.SelectAccountWithSchedulerForImagesMapping(ctx, &groupID, "", requested, requested, mapping, nil, OpenAIImagesCapabilityNative)
					if !tc.allowed {
						require.ErrorIs(t, err, ErrNoAvailableAccounts)
						require.Nil(t, selection)
						return
					}
					require.NoError(t, err)
					require.NotNil(t, selection)
					require.Equal(t, account.ID, selection.Account.ID)
					if selection.ReleaseFunc != nil {
						selection.ReleaseFunc()
					}
				})
			}
		})
	}
}

func TestOpenAIImagesChannelPolicySkipsIncompatiblePreferredAccount(t *testing.T) {
	const model = "gpt-image-2"
	groupID := int64(3130)
	for _, mode := range openAIImageSizeSchedulerModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
				t.Run(accountType, func(t *testing.T) {
					bad := newOpenAIImageSizeTestAccount(21, 0)
					bad.Type = accountType
					bad.Credentials = map[string]any{"model_mapping": map[string]any{model: "gpt-5.4"}}
					good := newOpenAIImageSizeTestAccount(22, 1)
					good.Type = accountType
					good.Credentials = map[string]any{"model_mapping": map[string]any{model: "gpt-image-2.5-flare"}}
					svc := newOpenAIImageSizeSchedulerTestService(mode, []Account{bad, good}, nil, schedulerTestConcurrencyCache{})
					selection, _, err := svc.SelectAccountWithSchedulerForImages(context.Background(), &groupID, "", model, nil, OpenAIImagesCapabilityBasic)
					require.NoError(t, err)
					require.NotNil(t, selection)
					require.Equal(t, good.ID, selection.Account.ID)
					if selection.ReleaseFunc != nil {
						selection.ReleaseFunc()
					}
				})
			}
		})
	}
}

func TestOpenAIImagesChannelPolicyUsesResolvedModelForBlankMapping(t *testing.T) {
	groupID := int64(3130)
	account := newOpenAIImageSizeTestAccount(22, 1)
	account.Credentials = map[string]any{"model_mapping": map[string]any{"gpt-image-2": "gpt-image-2.5-flare"}}
	for _, mode := range openAIImageSizeSchedulerModes {
		t.Run(mode.name, func(t *testing.T) {
			gateway := newOpenAIImageSizeSchedulerTestService(mode, []Account{account}, nil, schedulerTestConcurrencyCache{})
			mapping := ChannelMappingResult{MappedModel: "  "}
			selection, _, err := gateway.SelectAccountWithSchedulerForImagesMapping(context.Background(), &groupID, "", "public-image-alias", "gpt-image-2", mapping, nil, OpenAIImagesCapabilityNative)
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.Equal(t, account.ID, selection.Account.ID)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
		})
	}
}
