package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/url"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

// blobRetryBudget 是直传/下载对象存储（Azure Blob）的重试预算。
const blobRetryBudget = 15 * time.Second

// putBlob 把文件 PUT 到上游给的 SAS 地址，遇到连接层失败时重试。
//
// 共享客户端里到对象存储的 HTTP/2 连接会被长期复用，对端偶发把旧连接上的流以
// PROTOCOL_ERROR 重置。Python 版底层的 libcurl 遇到"复用连接在响应前就断了"
// 会丢掉该连接、新建连接自动重发一次；fhttp 没有这层兜底，这里补上：重试前关闭
// 空闲连接，让下一次请求走新连接。向同一 SAS 地址重复 PUT BlockBlob 只会覆盖，
// 不会产生新文件，也不会再扣上传额度。
func (u *OpenAIBackendAPI) putBlob(ctx context.Context, uploadURL string, data []byte, contentType string) error {
	return u.blobRetry(ctx, "image_upload", uploadURL, len(data), func(client tls_client.HttpClient) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("x-ms-blob-type", "BlockBlob")
		req.Header.Set("x-ms-version", "2020-04-08")
		req.Header.Set("Origin", u.baseURL)
		req.Header.Set("Referer", u.baseURL+"/")
		req.Header.Set("User-Agent", upstreamUserAgent)
		response, err := client.Do(req)
		if err != nil {
			return err
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return responseError("image upload", response)
		}
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return nil
	})
}

// getBlob 下载上游给的文件地址，连接层失败（含读正文中途断开）时换新连接重试。
func (u *OpenAIBackendAPI) getBlob(ctx context.Context, downloadURL string) ([]byte, error) {
	var result []byte
	err := u.blobRetry(ctx, "image_download", downloadURL, 0, func(client tls_client.HttpClient) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
		if err != nil {
			return err
		}
		if req.URL.Scheme+"://"+req.URL.Host == u.baseURL {
			req.Header.Set("Authorization", "Bearer "+u.accessToken)
		}
		req.Header.Set("Referer", u.baseURL+"/library")
		response, err := client.Do(req)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return responseError("image download", response)
		}
		data, err := io.ReadAll(response.Body)
		if err != nil {
			return err
		}
		result = data
		return nil
	})
	return result, err
}

// blobRetry 在预算内重试 attempt；每次失败后关闭空闲连接，下一次走新连接。
// 每次失败、以及重试后成功都写诊断事件和标准输出日志（只含主机名，不含签名），
// 用来跟踪对象存储的 PROTOCOL_ERROR 是否集中在某段时间、重试能否救回。
// 最终失败才上报传输错误，避免一次抖动连续触发代理切换。
func (u *OpenAIBackendAPI) blobRetry(ctx context.Context, stage string, target string, size int, attempt func(tls_client.HttpClient) error) error {
	client, err := u.proxy.TLSClient(u.accountProxy, true)
	if err != nil {
		return err
	}
	host := ""
	if parsed, parseErr := url.Parse(target); parseErr == nil {
		host = parsed.Host
	}
	started := time.Now()
	attempts := 0
	err = retryTransient(ctx, blobRetryBudget, func() error {
		attempts++
		err := attempt(client)
		if err != nil {
			message := redactURLError(err).Error()
			transient := isTransientUpstreamError(err)
			u.note("对象存储请求失败", map[string]any{"stage": stage, "host": host, "attempt": attempts, "bytes": size, "retry": transient, "error": truncateRunes(message, 300)})
			log.Printf(`{"event":"blob_attempt_failed","stage":%q,"host":%q,"attempt":%d,"bytes":%d,"retry":%t,"error":%q}`, stage, host, attempts, size, transient, truncateRunes(message, 300))
			if transient {
				client.CloseIdleConnections()
			}
		}
		return err
	})
	if err == nil && attempts > 1 {
		u.note("对象存储重试成功", map[string]any{"stage": stage, "host": host, "attempts": attempts, "elapsed_ms": time.Since(started).Milliseconds()})
		log.Printf(`{"event":"blob_retry_recovered","stage":%q,"host":%q,"attempts":%d,"elapsed_ms":%d}`, stage, host, attempts, time.Since(started).Milliseconds())
	}
	if err != nil {
		u.reportTransport(true, err)
	}
	return redactURLError(err)
}

// redactURLError 去掉 *url.Error 中地址的 query（SAS 签名带写权限），其余原样返回。
func redactURLError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	if parsed, parseErr := url.Parse(urlErr.URL); parseErr == nil && parsed.RawQuery != "" {
		parsed.RawQuery = ""
		urlErr.URL = parsed.String()
	}
	return err
}
