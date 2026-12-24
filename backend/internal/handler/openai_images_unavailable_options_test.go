package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestManagedImagesRejectUnavailableOptionsBeforeRuntime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	flag := 1
	for _, tt := range []struct {
		field string
		apply func(*service.OpenAIImagesRequest)
	}{
		{"frame_count", func(r *service.OpenAIImagesRequest) { r.FrameCount = &flag }},
		{"frame_duration_ms", func(r *service.OpenAIImagesRequest) { r.FrameDurationMS = &flag }},
		{"svg", func(r *service.OpenAIImagesRequest) { r.SVG = &service.OpenAIImagesSVGOptions{} }},
		{"markup", func(r *service.OpenAIImagesRequest) { r.MarkupUpload = &service.OpenAIImagesUpload{} }},
	} {
		t.Run(tt.field, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
			parsed := &service.OpenAIImagesRequest{Model: "gpt-image-2", Prompt: "fixture"}
			tt.apply(parsed)
			// 空服务不能解析运行时或访问上游，仍应先返回确定的客户端错误。
			svc := &service.OpenAIGatewayService{}
			result, err := svc.ForwardImages(t.Context(), c, &service.Account{Type: service.AccountTypeOAuth}, nil, parsed, "")
			var rejection *service.OpenAIImagesUpstreamError
			require.True(t, errors.As(err, &rejection), "%v", err)
			require.Equal(t, tt.field, rejection.Param)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Nil(t, result)
		})
	}
}
