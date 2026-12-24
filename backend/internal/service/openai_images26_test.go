package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/gif"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGPTImage26ComplexityAcrossImageEndpoints(t *testing.T) {
	for _, model := range []string{"gpt-image-2.6-flare", "gpt-image-2.6-sunburst"} {
		for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
			for _, format := range []string{"generation", "json-edit", "multipart-edit"} {
				for _, complexity := range []string{"", "low", "medium", "high"} {
					t.Run(strings.Join([]string{model, accountType, format, complexity}, "/"), func(t *testing.T) {
						body := []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","quality":"medium"`, model))
						if complexity != "" {
							body = append(body, []byte(fmt.Sprintf(`,"complexity":%q`, complexity))...)
						}
						if format == "json-edit" {
							body = append(body, []byte(`,"images":[{"image_url":"data:image/png;base64,AA=="}]`)...)
						}
						body = append(body, '}')
						contentType := "application/json"
						if format == "multipart-edit" {
							var buf bytes.Buffer
							writer := multipart.NewWriter(&buf)
							for key, value := range map[string]string{"model": model, "prompt": "draw", "quality": "medium"} {
								require.NoError(t, writer.WriteField(key, value))
							}
							if complexity != "" {
								require.NoError(t, writer.WriteField("complexity", complexity))
							}
							part, err := writer.CreateFormFile("image", "input.png")
							require.NoError(t, err)
							_, err = part.Write([]byte("image-bytes"))
							require.NoError(t, err)
							require.NoError(t, writer.Close())
							body, contentType = buf.Bytes(), writer.FormDataContentType()
						}
						c, rec := newOpenAIImagesTestContext(t, body)
						c.Request.Header.Set("Content-Type", contentType)
						endpoint := "/backend-api/codex/images/generations"
						if format != "generation" {
							c.Request.URL.Path = openAIImagesEditsEndpoint
							endpoint = "/backend-api/codex/images/edits"
						}
						upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
						svc := newOpenAIImagesTestService(upstream)
						parsed, err := svc.ParseOpenAIImagesRequest(c, body)
						require.NoError(t, err)
						account := directImagesTestAccount()
						account.Type = accountType
						result, err := svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, account, body, parsed, "")
						if complexity != "" {
							require.Error(t, err)
							require.Nil(t, result)
							require.Equal(t, http.StatusBadRequest, rec.Code)
							require.Equal(t, "complexity", gjson.GetBytes(rec.Body.Bytes(), "error.param").String())
							require.Empty(t, upstream.requests)
							return
						}
						require.NoError(t, err)
						require.Equal(t, endpoint, result.UpstreamEndpoint)
						require.Equal(t, model, result.UpstreamModel)
						require.Equal(t, "medium", gjson.GetBytes(upstream.lastBody, "quality").String())
						require.Len(t, upstream.requests, 1)
						require.False(t, gjson.GetBytes(upstream.lastBody, "complexity").Exists())
						require.False(t, gjson.GetBytes(upstream.lastBody, "reasoning").Exists())
						if format != "generation" {
							require.Len(t, gjson.GetBytes(upstream.lastBody, "images").Array(), 1)
						}
					})
				}
			}
		}
	}
}

func TestGPTImage26DoesNotFallbackToResponses(t *testing.T) {
	for _, model := range []string{"gpt-image-2.6-flare", "gpt-image-2.6-sunburst"} {
		for _, status := range []int{400, 404, 405, 429} {
			t.Run(fmt.Sprintf("%s/%d", model, status), func(t *testing.T) {
				calls := 0
				upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					require.Equal(t, "/backend-api/codex/images/generations", req.URL.Path)
					return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"unsupported image option"}}`))}, nil
				}}
				body := []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw"}`, model))
				c, rec := newOpenAIImagesTestContext(t, body)
				svc := newOpenAIImagesTestService(upstream)
				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)
				result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
				require.Error(t, err)
				require.Nil(t, result)
				require.Equal(t, 1, calls)
				if status == 400 {
					require.Equal(t, 400, rec.Code)
				}
			})
		}
	}
}

func TestOpenAIImagesComplexityLegacyBridgeAndAPIKey(t *testing.T) {
	body := []byte(`{"model":"gpt-image-1","prompt":"draw","complexity":"low","quality":"high","custom_option":{"keep":true}}`)
	for _, apiKey := range []bool{false, true} {
		t.Run(fmt.Sprint(apiKey), func(t *testing.T) {
			c, _ := newOpenAIImagesTestContext(t, body)
			upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			if apiKey {
				_, err = svc.ForwardImages(context.Background(), c, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
				require.NoError(t, err)
				require.JSONEq(t, string(body), string(upstream.lastBody))
			} else {
				payload, err := buildOpenAIImagesResponsesRequest(parsed, parsed.Model)
				require.NoError(t, err)
				require.Equal(t, chatgptCodexURL, activeImageEndpointForTest(t, officialCodexEndpointResponsesHTTP))
				require.Equal(t, "low", gjson.GetBytes(payload, "tools.0.complexity").String())
				require.Equal(t, "medium", gjson.GetBytes(payload, "reasoning.effort").String())
			}
		})
	}
	c, _ := newOpenAIImagesTestContext(t, []byte(`{"prompt":"draw","complexity":"low"}`))
	parsed, err := newOpenAIImagesTestService(nil).ParseOpenAIImagesRequest(c, []byte(`{"prompt":"draw","complexity":"low"}`))
	require.NoError(t, err)
	require.Equal(t, OpenAIImagesCapabilityNative, parsed.RequiredCapability)
}

func TestGPTImage26OutputFormats(t *testing.T) {
	for _, format := range []string{"gif", "svg"} {
		t.Run(format, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":"gpt-image-2.6-flare","prompt":"draw","output_format":%q,"response_format":"url"}`, format))
			c, rec := newOpenAIImagesTestContext(t, body)
			response := fmt.Sprintf(`{"output_format":%q,"data":[{"b64_json":"AA=="}],"usage":{"input_tokens":10,"output_tokens":20}}`, format)
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response))}}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
			require.NoError(t, err)
			require.Equal(t, 1, result.ImageCount)
			mime := "image/gif"
			if format == "svg" {
				mime = "image/svg+xml"
			}
			require.Equal(t, "data:"+mime+";base64,AA==", gjson.GetBytes(rec.Body.Bytes(), "data.0.url").String())
		})
	}
	var buf bytes.Buffer
	require.NoError(t, gif.Encode(&buf, image.NewGray(image.Rect(0, 0, 64, 32)), nil))
	require.Equal(t, "64x32", detectOpenAIImageResultSize("data:image/gif;base64,"+base64.StdEncoding.EncodeToString(buf.Bytes())))
}

func TestGPTImage26NativeOptions(t *testing.T) {
	for _, tc := range []struct{ field, options string }{
		{"frame_count", `"output_format":"gif","frame_count":2`},
		{"frame_duration_ms", `"output_format":"gif","frame_duration_ms":100`},
		{"svg", `"output_format":"svg","svg":{"model":"gpt-6-astra","reasoning":{"effort":"high"},"ignored":true}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			body := []byte(`{"model":"gpt-image-2.6-sunburst","prompt":"draw",` + tc.options + `}`)
			c, rec := newOpenAIImagesTestContext(t, body)
			upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			result, err := svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, directImagesTestAccount(), body, parsed, "")
			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, tc.field, gjson.GetBytes(rec.Body.Bytes(), "error.param").String())
			require.Empty(t, upstream.requests)
			_, err = buildOpenAIImagesResponsesRequest(parsed, parsed.Model)
			require.ErrorContains(t, err, "native Images endpoint")
			c, _ = newOpenAIImagesTestContext(t, body)
			_, err = svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.JSONEq(t, string(body), string(upstream.lastBody))
		})
	}
	for _, multipartInput := range []bool{false, true} {
		t.Run(fmt.Sprintf("markup/multipart=%t", multipartInput), func(t *testing.T) {
			body := []byte(`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,aW1hZ2U="}],"markup":{"image_url":"data:image/png;base64,bWFya3Vw"}}`)
			contentType := "application/json"
			if multipartInput {
				var buf bytes.Buffer
				writer := multipart.NewWriter(&buf)
				require.NoError(t, writer.WriteField("model", "gpt-image-2.6-flare"))
				require.NoError(t, writer.WriteField("prompt", "edit"))
				for _, name := range []string{"image", "markup"} {
					header := textproto.MIMEHeader{}
					header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename="input.png"`, name))
					header.Set("Content-Type", "image/png")
					part, err := writer.CreatePart(header)
					require.NoError(t, err)
					_, err = part.Write([]byte(name))
					require.NoError(t, err)
				}
				require.NoError(t, writer.Close())
				body, contentType = buf.Bytes(), writer.FormDataContentType()
			}
			newContext := func() (*gin.Context, *httptest.ResponseRecorder) {
				c, rec := newOpenAIImagesTestContext(t, body)
				c.Request.URL.Path = openAIImagesEditsEndpoint
				c.Request.Header.Set("Content-Type", contentType)
				return c, rec
			}
			c, rec := newContext()
			upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			require.Len(t, gjson.GetBytes(parsed.ModerationBody(), "images").Array(), 2)
			_, err = svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, directImagesTestAccount(), body, parsed, "")
			require.Error(t, err)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, "markup", gjson.GetBytes(rec.Body.Bytes(), "error.param").String())
			require.Empty(t, upstream.requests)
			_, err = buildOpenAIImagesResponsesRequest(parsed, parsed.Model)
			require.ErrorContains(t, err, "native Images endpoint")
			c, _ = newContext()
			_, err = svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			if !multipartInput {
				require.JSONEq(t, string(body), string(upstream.lastBody))
			} else {
				_, params, err := mime.ParseMediaType(upstream.lastReq.Header.Get("Content-Type"))
				require.NoError(t, err)
				form, err := multipart.NewReader(bytes.NewReader(upstream.lastBody), params["boundary"]).ReadForm(4096)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, form.RemoveAll()) })
				for _, name := range []string{"image", "markup"} {
					require.Len(t, form.File[name], 1)
					part, err := form.File[name][0].Open()
					require.NoError(t, err)
					content, err := io.ReadAll(part)
					require.NoError(t, part.Close())
					require.NoError(t, err)
					require.Equal(t, name, string(content))
				}
			}
		})
	}
}

func TestGPTImage26StreamedJSONEdits(t *testing.T) {
	for _, model := range []string{"gpt-image-2.6-flare", "gpt-image-2.6-sunburst"} {
		for _, disconnect := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/disconnect=%t", model, disconnect), func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"model":%q,"prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}],"n":2,"stream":true,"response_format":"url"}`, model))
				c, rec := newOpenAIImagesTestContext(t, body)
				c.Request.URL.Path = openAIImagesEditsEndpoint
				if disconnect {
					// 第一张图片的 SSE 帧写完后断开，此时最后一张和整次用量均无法发给客户端。
					c.Writer = &failingOpenAIImageWriter{ResponseWriter: c.Writer, failAfter: 2}
				}
				response := `{"created":1710000000,"size":"1024x1024","output_format":"png","data":[{"b64_json":"AA=="},{"b64_json":"AQ=="}],"usage":{"input_tokens":100,"input_tokens_details":{"image_tokens":80,"cached_tokens":50,"cached_tokens_details":{"image_tokens":40,"text_tokens":10}},"output_tokens":40}}`
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}}
				svc := newOpenAIImagesTestService(upstream)
				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)
				result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
				if disconnect {
					require.EqualError(t, err, "write failed: client disconnected")
					var failoverErr *UpstreamFailoverError
					require.NotErrorAs(t, err, &failoverErr)
				} else {
					require.NoError(t, err)
				}
				require.NotNil(t, result)
				require.Equal(t, 2, result.ImageCount)
				require.Equal(t, OpenAIUsage{InputTokens: 100, ImageInputTokens: 80, CacheReadInputTokens: 50, ImageCacheReadTokens: 40, OutputTokens: 40, ImageOutputTokens: 40}, result.Usage)
				require.Len(t, upstream.requests, 1)
				require.Equal(t, "/backend-api/codex/images/edits", upstream.requests[0].URL.Path)
				if disconnect {
					require.Equal(t, 1, strings.Count(rec.Body.String(), "event: image_edit.completed"))
					require.Contains(t, rec.Body.String(), "data:image/png;base64,AA==")
					require.NotContains(t, rec.Body.String(), `"usage"`)
				} else {
					require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
					require.Equal(t, 2, strings.Count(rec.Body.String(), "event: image_edit.completed"))
					require.Equal(t, 1, strings.Count(rec.Body.String(), `"usage"`))
					require.Contains(t, rec.Body.String(), "data:image/png;base64,AQ==")
				}
			})
		}
	}
	for _, response := range []string{`{}`, `{"data":[]}`, `{"data":[{"b64_json":""}]}`, `{"error":{"type":"invalid_request_error","message":"bad image"}}`, `not json`} {
		t.Run(response, func(t *testing.T) {
			body := []byte(`{"model":"gpt-image-2.6-flare","prompt":"draw","stream":true}`)
			c, rec := newOpenAIImagesTestContext(t, body)
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
			require.Error(t, err)
			require.Nil(t, result)
			require.NotContains(t, rec.Body.String(), "event: image_generation.completed")
		})
	}
}

func TestGPTImage26InvalidNativeOptions(t *testing.T) {
	for _, options := range []string{
		`"frame_count":"2"`, `"frame_count":2.5`, `"frame_duration_ms":true`,
		`"svg":[]`, `"svg":{"reasoning":"high"}`,
		`"markup":[]`, `"markup":{"file_id":"file-1"}`, `"markup":{}`,
	} {
		t.Run(options, func(t *testing.T) {
			body := []byte(`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}],` + options + `}`)
			c, _ := newOpenAIImagesTestContext(t, body)
			c.Request.URL.Path = openAIImagesEditsEndpoint
			_, err := newOpenAIImagesTestService(nil).ParseOpenAIImagesRequest(c, body)
			require.Error(t, err)
		})
	}
}

func TestGPTImage26BillingWithoutDynamicPricing(t *testing.T) {
	svc := &BillingService{}
	for _, model := range []string{"gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "gpt-image-2.6-flare-2026-11-06"} {
		p, err := svc.GetModelPricing(model)
		require.NoError(t, err)
		require.Equal(t, 5e-6, p.InputPricePerToken)
		require.Equal(t, 1.25e-6, p.CacheReadPricePerToken)
		require.Equal(t, 8e-6, p.ImageInputPricePerToken)
		require.Equal(t, 2e-6, p.ImageCacheReadPricePerToken)
		require.Equal(t, 30e-6, p.ImageOutputPricePerToken)
		require.Zero(t, p.OutputPricePerToken)
	}
}

func TestGPTImage26GenerationsWithReferencesPreservesAccountBoundary(t *testing.T) {
	for _, model := range []string{"gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "gpt-image-2.6-flare-2026-11-06"} {
		for _, multipartInput := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/multipart=%t", model, multipartInput), func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"model":%q,"prompt":"combine and edit","complexity":"high","quality":"high","size":"1024x1024","images":[{"image_url":"data:image/png;base64,aW1nMQ=="},{"url":"https://example.com/ref2.png"}],"mask":{"image_url":"data:image/png;base64,bWFzaw=="},"markup":{"image_url":"data:image/png;base64,bWFya3Vw"}}`, model))
				contentType := "application/json"
				if multipartInput {
					var buf bytes.Buffer
					writer := multipart.NewWriter(&buf)
					for key, value := range map[string]string{
						"model": model, "prompt": "combine and edit", "complexity": "high", "quality": "high", "size": "1024x1024",
					} {
						require.NoError(t, writer.WriteField(key, value))
					}
					for _, partSpec := range []struct{ field, content string }{
						{"image[]", "img1"},
						{"image[]", "img2"},
						{"mask", "mask"},
						{"markup", "markup"},
					} {
						header := textproto.MIMEHeader{}
						header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename="in.png"`, partSpec.field))
						header.Set("Content-Type", "image/png")
						part, err := writer.CreatePart(header)
						require.NoError(t, err)
						_, err = part.Write([]byte(partSpec.content))
						require.NoError(t, err)
					}
					require.NoError(t, writer.Close())
					body, contentType = buf.Bytes(), writer.FormDataContentType()
				}

				c, rec := newOpenAIImagesTestContext(t, body)
				c.Request.Header.Set("Content-Type", contentType)
				upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
				svc := newOpenAIImagesTestService(upstream)

				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)
				require.Equal(t, OpenAIImagesCapabilityNative, parsed.RequiredCapability)
				require.Len(t, gjson.GetBytes(parsed.ModerationBody(), "images").Array(), 4)

				result, err := svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, directImagesTestAccount(), body, parsed, "")
				require.Error(t, err)
				require.Nil(t, result)
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Empty(t, upstream.requests)
				if !multipartInput {
					// 只带生成参考图时仍须因 images 本身拒绝，不能靠遮罩或标注短路。
					referencesOnly := []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","images":[{"image_url":"data:image/png;base64,AA=="}]}`, model))
					refContext, refResponse := newOpenAIImagesTestContext(t, referencesOnly)
					refParsed, err := svc.ParseOpenAIImagesRequest(refContext, referencesOnly)
					require.NoError(t, err)
					_, err = svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), refContext, directImagesTestAccount(), referencesOnly, refParsed, "")
					require.Error(t, err)
					require.Equal(t, "images", gjson.GetBytes(refResponse.Body.Bytes(), "error.param").String())
					require.Empty(t, upstream.requests)
				}
				c, _ = newOpenAIImagesTestContext(t, body)
				c.Request.Header.Set("Content-Type", contentType)
				result, err = svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Len(t, upstream.requests, 1)
				require.Equal(t, openAIImagesGenerationsEndpoint, upstream.lastReq.URL.Path)
				if !multipartInput {
					require.JSONEq(t, string(body), string(upstream.lastBody))
				} else {
					_, params, err := mime.ParseMediaType(upstream.lastReq.Header.Get("Content-Type"))
					require.NoError(t, err)
					form, err := multipart.NewReader(bytes.NewReader(upstream.lastBody), params["boundary"]).ReadForm(4096)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, form.RemoveAll()) })
					require.Len(t, form.File["image[]"], 2)
					require.Len(t, form.File["mask"], 1)
					require.Len(t, form.File["markup"], 1)
					require.Equal(t, []string{"high"}, form.Value["complexity"])
				}
			})
		}
	}

	for _, invalidBody := range []string{
		`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[]}`,
		`{"model":"gpt-image-2.6-flare","prompt":"edit","images":"bad"}`,
		`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="},{}]}`,
		`{"model":"gpt-image-2.6-flare","prompt":"edit","images":["data:image/png;base64,AA==",""]}`,
		`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}],"mask":{}}`,
		`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}],"mask":""}`,
		`{"model":"gpt-image-2.6-flare","prompt":"edit","mask":{"image_url":"data:image/png;base64,AA=="}}`,
		`{"model":"gpt-image-2.6-flare","prompt":"edit","markup":{"image_url":"data:image/png;base64,AA=="}}`,
	} {
		t.Run(invalidBody, func(t *testing.T) {
			c, _ := newOpenAIImagesTestContext(t, []byte(invalidBody))
			_, err := newOpenAIImagesTestService(nil).ParseOpenAIImagesRequest(c, []byte(invalidBody))
			require.Error(t, err)
		})
	}

	t.Run("文件引用只做语法解析，不交给_API_Key", func(t *testing.T) {
		body := []byte(`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"file_id":"file-1"}]}`)
		c, rec := newOpenAIImagesTestContext(t, body)
		c.Request.URL.Path = openAIImagesEditsEndpoint
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := newOpenAIImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		require.Equal(t, []string{"file-1"}, parsed.InputImageFileIDs)
		_, err = svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Empty(t, upstream.requests)
	})

	nullOptionalBody := []byte(`{"prompt":"draw a cat","images":null,"mask":null,"markup":null}`)
	cNull, _ := newOpenAIImagesTestContext(t, nullOptionalBody)
	parsedNull, err := newOpenAIImagesTestService(nil).ParseOpenAIImagesRequest(cNull, nullOptionalBody)
	require.NoError(t, err)
	require.False(t, parsedNull.HasMask)
	require.False(t, parsedNull.HasImageInputs())
	require.Equal(t, OpenAIImagesCapabilityBasic, parsedNull.RequiredCapability)
}

func TestGPTImage26UnavailableEditsKeepsFixedEndpoint(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var paths []string
			var lastPayload []byte
			upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				paths = append(paths, req.URL.Path)
				var err error
				lastPayload, err = io.ReadAll(req.Body)
				require.NoError(t, err)
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"edits endpoint retired"}}`)),
				}, nil
			}}
			body := []byte(`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}]}`)
			c, _ := newOpenAIImagesTestContext(t, body)
			c.Request.URL.Path = openAIImagesEditsEndpoint
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			result, err := svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, []string{"/backend-api/codex/images/edits"}, paths)
			require.Len(t, gjson.GetBytes(lastPayload, "images").Array(), 1)
			require.Equal(t, "data:image/png;base64,AA==", gjson.GetBytes(lastPayload, "images.0.image_url").String())
			var failover *UpstreamFailoverError
			if status == http.StatusMethodNotAllowed {
				require.ErrorAs(t, err, &failover)
			} else {
				require.NotErrorAs(t, err, &failover)
			}
		})
	}

	t.Run("model_not_found_404_does_not_retry_generations_on_same_account", func(t *testing.T) {
		var paths []string
		upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"model_not_found","message":"The model 'gpt-image-2.6-flare' does not exist"}}`)),
			}, nil
		}}
		body := []byte(`{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}]}`)
		c, _ := newOpenAIImagesTestContext(t, body)
		c.Request.URL.Path = openAIImagesEditsEndpoint
		svc := newOpenAIImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		_, err = svc.ForwardImages(context.Background(), c, directImagesTestAccount(), body, parsed, "")
		require.Error(t, err)
		require.Equal(t, []string{"/backend-api/codex/images/edits"}, paths)
	})
}
