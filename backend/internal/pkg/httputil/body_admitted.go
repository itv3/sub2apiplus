package httputil

import (
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// ReadAdmittedLenientJSONRequestBody 仅供已取得整次请求内存额度的入口使用。
// 已知未压缩长度时直接读入精确大小的正文，避免分块合并的一份完整副本。
// 压缩正文直接从入站流解码，不同时保存完整的压缩原文与解压结果；未知长度的大正文
// 在非内存文件系统暂存，不能依据压缩帧内不可信的长度提前分配大内存。
func ReadAdmittedLenientJSONRequestBody(req *http.Request, maxNormalizedBytes int64) ([]byte, error) {
	return ReadAdmittedLenientJSONRequestBodyWithReservation(req, maxNormalizedBytes, nil)
}

// ReadAdmittedLenientJSONRequestBodyWithReservation 在规范化输出分配前通知准入器其确切长度。
// beforeNormalize 返回错误时不生成输出副本；原请求的预留仍由调用方负责统一释放。
func ReadAdmittedLenientJSONRequestBodyWithReservation(req *http.Request, maxNormalizedBytes int64, beforeNormalize func(int) error) ([]byte, error) {
	return readAdmittedLenientJSONRequestBodyAllocated(req, maxNormalizedBytes, beforeNormalize, allocateRequestBodyHeap)
}

func readAdmittedLenientJSONRequestBodyAllocated(req *http.Request, maxNormalizedBytes int64, beforeNormalize func(int) error, allocate requestBodyAllocator) ([]byte, error) {
	if maxNormalizedBytes <= 0 {
		maxNormalizedBytes = maxDecompressedBodySize
	}
	if req == nil || req.Body == nil {
		return nil, nil
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if preread, ok := req.Body.(*PrereadBody); ok {
		return normalizeLenientJSONRequestBodyAllocated(preread.Bytes(), maxNormalizedBytes, beforeNormalize, allocate)
	}
	encoding := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Encoding")))
	if encoding == "" || encoding == "identity" {
		if req.ContentLength > maxNormalizedBytes {
			return nil, &http.MaxBytesError{Limit: maxNormalizedBytes}
		}
		reader := requestBodyContextReader{ctx: req.Context(), reader: http.MaxBytesReader(nil, req.Body, maxNormalizedBytes)}
		var body []byte
		var err error
		if req.ContentLength > 0 {
			body, err = allocateRequestBodySize(req.ContentLength, allocate)
			if err != nil {
				return nil, err
			}
			if _, err = io.ReadFull(reader, body); err != nil {
				return nil, err
			}
			// 读取终止状态，保留底层上传错误，并拒绝声明长度之外的额外字节。
			var tail [1]byte
			if n, readErr := io.ReadFull(reader, tail[:]); n != 0 || readErr != io.EOF {
				if readErr != nil {
					return nil, readErr
				}
				return nil, errors.New("request body exceeds Content-Length")
			}
		} else {
			body, err = readAdmittedBodyStreamAllocated(req.Context(), reader, 0, AdmittedBodyReadHooks{}, newRequestBodySpool, allocate)
			if err != nil {
				return nil, err
			}
		}
		return normalizeLenientJSONRequestBodyAllocated(body, maxNormalizedBytes, beforeNormalize, allocate)
	}

	// 压缩传输本身与解压后的 JSON 各自受相同上限约束；读到上限后还会读取一个
	// 字节确认 EOF，超限返回 MaxBytesError，而不是把截断的 JSON 当成成功结果。
	source := http.MaxBytesReader(nil, req.Body, maxNormalizedBytes)
	contextSource := requestBodyContextReader{ctx: req.Context(), reader: source}
	var decoded io.Reader
	var closeDecoder func()
	switch encoding {
	case "zstd":
		// 解压后的字节上限不能阻止解码器先按帧头分配巨大的历史窗口。
		// 保留常用 8MiB 窗口兼容性，更大窗口最多使用本次已准入的正文上限。
		windowLimit := uint64(max(maxNormalizedBytes, 8<<20))
		decoder, err := zstd.NewReader(contextSource,
			zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxWindow(windowLimit), zstd.WithDecoderMaxMemory(windowLimit))
		if err != nil {
			return nil, fmt.Errorf("decode Content-Encoding %q: %w", encoding, err)
		}
		decoded, closeDecoder = decoder, decoder.Close
	case "gzip", "x-gzip":
		decoder, err := gzip.NewReader(contextSource)
		if err != nil {
			return nil, fmt.Errorf("decode Content-Encoding %q: %w", encoding, err)
		}
		decoded, closeDecoder = decoder, func() { _ = decoder.Close() }
	case "deflate":
		decoder, err := zlib.NewReader(contextSource)
		if err != nil {
			return nil, fmt.Errorf("decode Content-Encoding %q: %w", encoding, err)
		}
		decoded, closeDecoder = decoder, func() { _ = decoder.Close() }
	default:
		return nil, fmt.Errorf("decode Content-Encoding %q: unsupported Content-Encoding", encoding)
	}
	// defer 只捕获变量，完成解码时清空方法值；不能把 decoder.Close 方法值
	// 固定在 defer 里直到整个 handler 正文读取结束，否则历史窗口仍被保活。
	defer func() {
		if closeDecoder != nil {
			closeDecoder()
		}
	}()
	bounded := http.MaxBytesReader(nil, io.NopCloser(decoded), maxNormalizedBytes)
	body, err := readAdmittedBodyStreamAllocated(req.Context(), bounded, maxNormalizedBytes, AdmittedBodyReadHooks{
		ReadDone: func() error {
			closeDecoder()
			closeDecoder = nil
			decoded = nil
			bounded = nil
			// deflate 等解码器可以先于 wire 结束。暂存完成后先释放解码器引用、
			// 检查上传尾部，再分配最终正文；解除引用不承诺立即回收，不强制 GC。
			_, err := io.Copy(io.Discard, contextSource)
			return err
		},
	}, newRequestBodySpool, allocate)
	if err != nil {
		return nil, fmt.Errorf("decode Content-Encoding %q: %w", encoding, err)
	}
	body, err = normalizeLenientJSONRequestBodyAllocated(body, maxNormalizedBytes, beforeNormalize, allocate)
	if err != nil {
		return nil, err
	}
	req.Header.Del("Content-Encoding")
	req.Header.Del("Content-Length")
	req.ContentLength = int64(len(body))
	return body, nil
}

func normalizeAdmittedLenientJSONRequestBody(body []byte, maxNormalizedBytes int64, beforeNormalize func(int) error) ([]byte, error) {
	return normalizeLenientJSONRequestBodyAllocated(body, maxNormalizedBytes, beforeNormalize, allocateRequestBodyHeap)
}

func normalizeLenientJSONRequestBodyAllocated(body []byte, maxNormalizedBytes int64, beforeNormalize func(int) error, allocate requestBodyAllocator) ([]byte, error) {
	if maxNormalizedBytes <= 0 {
		maxNormalizedBytes = maxDecompressedBodySize
	}

	body = trimUTF8BOM(body)
	if int64(len(body)) > maxNormalizedBytes {
		return nil, &http.MaxBytesError{Limit: maxNormalizedBytes}
	}

	normalizedBytes := int64(len(body))
	firstControl := -1
	inString := false
	escaped := false
	for i, b := range body {
		if inString && isJSONControlByte(b) {
			if normalizedBytes > maxNormalizedBytes-5 {
				return nil, &http.MaxBytesError{Limit: maxNormalizedBytes}
			}
			normalizedBytes += 5
			if firstControl < 0 {
				firstControl = i
			}
			escaped = false
			continue
		}

		switch {
		case escaped:
			escaped = false
		case inString && b == '\\':
			escaped = true
		case b == '"':
			inString = !inString
		}
	}
	if normalizedBytes > int64(int(^uint(0)>>1)) {
		return nil, &RequestBodyStorageError{Err: errors.New("normalized request body size overflows")}
	}
	if beforeNormalize != nil {
		if err := beforeNormalize(int(normalizedBytes)); err != nil {
			return nil, err
		}
	}
	if firstControl < 0 {
		return body, nil
	}
	buffer, err := allocate(int(normalizedBytes))
	if err != nil {
		return nil, err
	}
	out := buffer[:0]
	out = append(out, body[:firstControl]...)
	inString, escaped = true, false
	for _, b := range body[firstControl:] {
		if inString && isJSONControlByte(b) {
			out = appendJSONUnicodeEscape(out, b)
			escaped = false
			continue
		}
		switch {
		case escaped:
			escaped = false
		case inString && b == '\\':
			escaped = true
		case b == '"':
			inString = !inString
		}
		out = append(out, b)
	}
	return out, nil
}
