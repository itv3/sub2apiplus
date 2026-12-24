package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestManagedCodexImagesRejectsUnsupportedEditInputsBeforeSending(t *testing.T) {
	// generations 不发送参考图片，edits 不发送蒙版；两者都不能删掉入参后照常发起请求。
	makeUpload := func(fields ...string) (string, string) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		require.NoError(t, writer.WriteField("prompt", "edit"))
		for _, field := range fields {
			part, err := writer.CreateFormFile(field, field+".png")
			require.NoError(t, err)
			_, err = io.WriteString(part, field)
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())
		return body.String(), writer.FormDataContentType()
	}
	imageBody, imageContentType := makeUpload("image")
	maskBody, maskContentType := makeUpload("image", "mask")
	fileFieldBody, fileFieldContentType := makeUpload("complexity")
	var textFieldBody bytes.Buffer
	textWriter := multipart.NewWriter(&textFieldBody)
	require.NoError(t, textWriter.WriteField("prompt", "draw"))
	require.NoError(t, textWriter.WriteField("input_fidelity", ""))
	require.NoError(t, textWriter.Close())

	for _, tc := range []struct {
		name, path, contentType, body, param string
	}{
		{"生成带参考图", openAIImagesGenerationsEndpoint, "application/json", `{"prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}]}`, "images"},
		{"生成引用会话图片", openAIImagesGenerationsEndpoint, "application/json", `{"prompt":"edit","images":[{"file_id":"file-test"}]}`, "images"},
		{"编辑带蒙版地址", openAIImagesEditsEndpoint, "application/json", `{"prompt":"edit","image":"data:image/png;base64,AA==","mask":{"image_url":"data:image/png;base64,AQ=="}}`, "mask"},
		{"编辑指定输入保真度", openAIImagesEditsEndpoint, "application/json", `{"prompt":"edit","image":"data:image/png;base64,AA==","input_fidelity":"high"}`, "input_fidelity"},
		{"生成指定复杂度", openAIImagesGenerationsEndpoint, "application/json", `{"model":"gpt-image-2.6-flare","prompt":"draw","complexity":"high"}`, "complexity"},
		{"GIF 帧数", openAIImagesGenerationsEndpoint, "application/json", `{"model":"gpt-image-2.6-flare","prompt":"draw","output_format":"gif","frame_count":2}`, "frame_count"},
		{"GIF 帧时长", openAIImagesGenerationsEndpoint, "application/json", `{"model":"gpt-image-2.6-flare","prompt":"draw","output_format":"gif","frame_duration_ms":100}`, "frame_duration_ms"},
		{"SVG 选项", openAIImagesGenerationsEndpoint, "application/json", `{"model":"gpt-image-2.6-flare","prompt":"draw","output_format":"svg","svg":{"model":"gpt-6-astra","reasoning":{"effort":"high"}}}`, "svg"},
		{"编辑标注图", openAIImagesEditsEndpoint, "application/json", `{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}],"markup":{"image_url":"data:image/png;base64,AQ=="}}`, "markup"},
		{"JSON 空白复杂度", openAIImagesGenerationsEndpoint, "application/json", `{"prompt":"draw","complexity":" "}`, "complexity"},
		{"JSON null 保真度", openAIImagesGenerationsEndpoint, "application/json", `{"prompt":"draw","input_fidelity":null}`, "input_fidelity"},
		{"JSON 对象复杂度", openAIImagesGenerationsEndpoint, "application/json", `{"prompt":"draw","complexity":{}}`, "complexity"},
		{"表单空保真度", openAIImagesGenerationsEndpoint, textWriter.FormDataContentType(), textFieldBody.String(), "input_fidelity"},
		{"表单文件项复杂度", openAIImagesGenerationsEndpoint, fileFieldContentType, fileFieldBody, "complexity"},
		{"生成上传参考图", openAIImagesGenerationsEndpoint, imageContentType, imageBody, "images"},
		{"编辑上传蒙版", openAIImagesEditsEndpoint, maskContentType, maskBody, "mask"},
	} {
		for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
			t.Run(tc.name+"/"+accountType, func(t *testing.T) {
				body := []byte(tc.body)
				c, rec := newOpenAIImagesTestContext(t, body)
				c.Request.URL.Path = tc.path
				c.Request.Header.Set("Content-Type", tc.contentType)
				calls := 0
				upstream := &codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					return openAIImagesJSONResponse(), nil
				}}
				svc := newOpenAIImagesTestService(upstream)
				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)
				// 不配凭据也应先得到入参错误，且不能进入换号分支。
				account := &Account{Platform: PlatformOpenAI, Type: accountType}
				result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, "")
				var rejection *OpenAIImagesUpstreamError
				require.ErrorAs(t, err, &rejection)
				require.False(t, IsOpenAIImagesRetryableUpstreamError(rejection))
				var failoverErr *UpstreamFailoverError
				require.NotErrorAs(t, err, &failoverErr)
				require.Nil(t, result)
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.type").String())
				require.Equal(t, tc.param, gjson.Get(rec.Body.String(), "error.param").String())
				require.Zero(t, calls)
			})
		}
	}
}

func TestManagedCodexImagesMissingEndpointDoesNotFallBack(t *testing.T) {
	for _, endpoint := range []string{openAIImagesGenerationsEndpoint, openAIImagesEditsEndpoint} {
		for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
			for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
				t.Run(fmt.Sprintf("%s/%d/%s", endpoint, status, accountType), func(t *testing.T) {
					body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
					if endpoint == openAIImagesEditsEndpoint {
						body = []byte(`{"model":"gpt-image-2","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}]}`)
					}
					c, _ := newOpenAIImagesTestContext(t, body)
					c.Request.URL.Path = endpoint
					upstream := &httpUpstreamRecorder{resp: &http.Response{
						StatusCode: status,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"endpoint unavailable"}}`)),
					}}
					svc := newOpenAIImagesTestService(upstream)
					account := directImagesTestAccount()
					account.Type = accountType
					parsed, err := svc.ParseOpenAIImagesRequest(c, body)
					require.NoError(t, err)
					result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, "")
					require.Error(t, err)
					require.Nil(t, result)
					require.Len(t, upstream.requests, 1)
					require.Equal(t, "/backend-api/codex"+strings.TrimPrefix(endpoint, "/v1"), upstream.requests[0].URL.Path)
					require.Equal(t, "*/*", upstream.requests[0].Header.Get("Accept"))
					require.False(t, gjson.GetBytes(upstream.lastBody, "stream").Exists())
				})
			}
		}
	}
}

func TestOpenAIImagesAPIKeyPreservesExplicitMultipartOptions(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("model", "gpt-image-2.6-flare"))
	require.NoError(t, writer.WriteField("prompt", "draw"))
	require.NoError(t, writer.WriteField("complexity", " "))
	require.NoError(t, writer.WriteField("input_fidelity", ""))
	require.NoError(t, writer.Close())
	c, _ := newOpenAIImagesTestContext(t, body.Bytes())
	c.Request.URL.Path = openAIImagesGenerationsEndpoint
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
	svc := newOpenAIImagesTestService(upstream)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body.Bytes())
	require.NoError(t, err)
	_, err = svc.ForwardImages(context.Background(), c, newOpenAIImagesAPIKeyAccount(), body.Bytes(), parsed, "")
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	mediaType, params, err := mime.ParseMediaType(upstream.lastReq.Header.Get("Content-Type"))
	require.NoError(t, err)
	require.Equal(t, "multipart/form-data", mediaType)
	form, err := multipart.NewReader(bytes.NewReader(upstream.lastBody), params["boundary"]).ReadForm(4096)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, form.RemoveAll()) })
	require.Equal(t, []string{" "}, form.Value["complexity"])
	require.Equal(t, []string{""}, form.Value["input_fidelity"])
}

func TestOpenAIImagesAPIKeyPreservesImageInputsOutsideManagedCodex(t *testing.T) {
	// API Key 路径在原端点透传这些编辑参数，不受 Codex 请求字段闭集限制。
	for _, path := range []string{openAIImagesGenerationsEndpoint, openAIImagesEditsEndpoint} {
		t.Run(path, func(t *testing.T) {
			body := []byte(`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}],"mask":{"image_url":"data:image/png;base64,AQ=="},"input_fidelity":"high","complexity":"high"}`)
			c, _ := newOpenAIImagesTestContext(t, body)
			c.Request.URL.Path = path
			upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			result, err := svc.ForwardImages(context.Background(), c, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, 1, result.ImageCount)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, path, upstream.lastReq.URL.Path)
			require.JSONEq(t, string(body), string(upstream.lastBody))
		})
	}
}
