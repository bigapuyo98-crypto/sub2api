package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/googleapi"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const geminiResponseModelMaxAttempts = 3

var errGeminiResponseModelIdentityTimeout = errors.New("cannot safely verify upstream response model before the identity timeout")

type geminiResponseModelRetry struct {
	cfg         *config.Config
	account     *Account
	model       string
	deadline    time.Time
	maxAttempts int
	mismatches  int
}

func (g *geminiResponseModelRetry) do(upstream HTTPUpstream, req *http.Request, proxyURL string) (*http.Response, error) {
	if g.deadline.IsZero() || !shouldCheckGeminiResponseModel(g.account, req) {
		return upstream.Do(req, proxyURL, g.account.ID, g.account.Concurrency)
	}
	if !time.Now().Before(g.deadline) {
		return nil, errGeminiResponseModelIdentityTimeout
	}
	requestCtx, cancel := context.WithCancelCause(req.Context())
	body := &geminiResponseModelAttemptBody{ctx: requestCtx, cancel: cancel, expired: make(chan struct{})}
	body.timer = time.AfterFunc(time.Until(g.deadline), func() {
		defer close(body.expired)
		cancel(errGeminiResponseModelIdentityTimeout)
	})
	resp, err := upstream.Do(req.WithContext(requestCtx), proxyURL, g.account.ID, g.account.Concurrency)
	if err != nil {
		timeoutErr := body.stopTimeout()
		cancel(nil)
		if timeoutErr != nil {
			return nil, timeoutErr
		}
		return nil, err
	}
	body.ReadCloser = resp.Body
	resp.Body = body
	return resp, nil
}

type geminiResponseModelAttemptBody struct {
	io.ReadCloser
	ctx        context.Context
	cancel     context.CancelCauseFunc
	timer      *time.Timer
	expired    chan struct{}
	stopOnce   sync.Once
	timeoutErr error
}

func (b *geminiResponseModelAttemptBody) stopTimeout() error {
	b.stopOnce.Do(func() {
		if !b.timer.Stop() {
			<-b.expired
		}
		if errors.Is(context.Cause(b.ctx), errGeminiResponseModelIdentityTimeout) {
			b.timeoutErr = errGeminiResponseModelIdentityTimeout
		}
	})
	return b.timeoutErr
}

func (b *geminiResponseModelAttemptBody) Close() error {
	_ = b.stopTimeout()
	b.cancel(nil)
	return b.ReadCloser.Close()
}

func (g *geminiResponseModelRetry) backoff(ctx context.Context, attempt int) error {
	delay := geminiBackoffDelay(attempt)
	if g.deadline.IsZero() {
		time.Sleep(delay)
		return ctx.Err()
	}
	waitCtx, cancel := context.WithDeadline(ctx, g.deadline)
	defer cancel()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errGeminiResponseModelIdentityTimeout
	}
}

func (g *geminiResponseModelRetry) check(ctx context.Context, c *gin.Context, req *http.Request, resp *http.Response, stream bool, attempt int) (bool, error) {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !shouldCheckGeminiResponseModel(g.account, req) {
		return false, nil
	}
	checkErr := g.verify(ctx, resp, stream)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if checkErr == nil {
		return false, nil
	}
	var mismatch *geminiResponseModelMismatchError
	retry := false
	reason := "response_model_unverified"
	if errors.As(checkErr, &mismatch) {
		g.mismatches++
		retry = attempt < g.maxAttempts && g.mismatches < geminiResponseModelMaxAttempts
		reason = "response_model_mismatch"
	}
	kind := "retry_exhausted"
	if retry {
		kind = "retry"
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(g.account),
		ProxyName:          opsUpstreamProxyName(g.account),
		Platform:           g.account.Platform,
		AccountID:          g.account.ID,
		AccountName:        g.account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  firstNonEmpty(resp.Header.Get("x-request-id"), resp.Header.Get("x-goog-request-id")),
		Kind:               kind,
		Reason:             reason,
		Message:            fmt.Sprintf("attempt=%d: %s", attempt, checkErr),
	})
	if retry {
		return true, nil
	}
	setOpsUpstreamError(c, http.StatusBadGateway, checkErr.Error(), "")
	return false, checkErr
}

func (g *geminiResponseModelRetry) verify(ctx context.Context, resp *http.Response, stream bool) error {
	// 首个成功响应开始共享身份窗口，不扣除首次等待响应头的正常推理时间。
	if g.deadline.IsZero() {
		timeout := 30 * time.Second
		if g.cfg != nil && g.cfg.Gateway.StreamDataIntervalTimeout > 0 {
			timeout = time.Duration(g.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
		}
		g.deadline = time.Now().Add(timeout)
	}
	checkCtx, cancel := context.WithDeadline(ctx, g.deadline)
	source := resp.Body
	closed := make(chan struct{})
	// Body.Close 必须解除正在进行的 Read；net/http 响应体支持并发关闭。
	stopClose := context.AfterFunc(checkCtx, func() {
		defer close(closed)
		_ = source.Close()
	})
	checkErr := g.prepare(checkCtx, resp, stream)
	if !stopClose() {
		<-closed
	}
	var requestErr error
	if attemptBody, ok := source.(*geminiResponseModelAttemptBody); ok {
		// 模型已确认后解除计时，正常长流的 context 留到 Body.Close 时释放。
		requestErr = attemptBody.stopTimeout()
	}
	interrupted := checkCtx.Err()
	cancel()
	if interrupted != nil {
		return fmt.Errorf("%w: %v", errGeminiResponseModelIdentityTimeout, interrupted)
	}
	if requestErr != nil {
		return requestErr
	}
	return checkErr
}

type geminiResponseModelMismatchError struct {
	sentModel     string
	responseModel string
}

func (e *geminiResponseModelMismatchError) Error() string {
	return fmt.Sprintf("Upstream response model mismatch: requested %q, received %q", e.sentModel, e.responseModel)
}

func shouldCheckGeminiResponseModel(account *Account, req *http.Request) bool {
	return account.Type == AccountTypeAPIKey && req.URL != nil &&
		strings.EqualFold(req.URL.Hostname(), "agentrouter.org") &&
		(strings.HasSuffix(req.URL.Path, ":generateContent") || strings.HasSuffix(req.URL.Path, ":streamGenerateContent"))
}

func geminiResponseModelsMatch(sentModel, responseModel string) bool {
	sentModel = strings.ToLower(strings.TrimSpace(sentModel))
	responseModel = strings.ToLower(strings.TrimSpace(responseModel))
	if sentModel == responseModel {
		return true
	}
	sentAlias := strings.TrimSuffix(sentModel, "-latest")
	if geminiRuntimeAliasMatches(sentAlias, responseModel) {
		return true
	}
	// 其他响应只允许同一 Gemini 名称的 latest 或日期展开，显式请求的不同日期版本不互认。
	responseAlias := strings.TrimSuffix(responseModel, "-latest")
	if !strings.HasPrefix(sentAlias, "gemini-") || !strings.HasPrefix(responseAlias, "gemini-") {
		return false
	}
	return sentAlias == responseAlias || sentAlias == geminiModelWithoutDate(responseAlias) ||
		geminiModelWithoutDate(sentAlias) == responseAlias
}

func geminiRuntimeAliasMatches(sentAlias, responseModel string) bool {
	switch strings.TrimPrefix(responseModel, "google/") {
	case "gemini-4-carbon-ps":
		return sentAlias == "gemini-4-carbon"
	case "gemini-4-neon-es":
		return sentAlias == "gemini-4-neon"
	default:
		return false
	}
}

func geminiModelWithoutDate(model string) string {
	for _, layout := range []string{"2006-01-02", "01-2006", "01-02"} {
		if len(model) <= len(layout)+1 {
			continue
		}
		separator := len(model) - len(layout) - 1
		if model[separator] != '-' {
			continue
		}
		if _, err := time.Parse(layout, model[separator+1:]); err == nil {
			return model[:separator]
		}
	}
	return model
}

func checkGeminiResponseModel(payload []byte, sentModel string) error {
	if parsed := gjson.ParseBytes(payload); parsed.IsArray() && gjson.ValidBytes(payload) {
		var mismatch error
		parsed.ForEach(func(_, item gjson.Result) bool {
			mismatch = checkGeminiResponseModel([]byte(item.Raw), sentModel)
			return mismatch == nil
		})
		return mismatch
	}
	responseModel := geminiResponseModel(payload)
	if responseModel == "" || geminiResponseModelsMatch(sentModel, responseModel) {
		return nil
	}
	return &geminiResponseModelMismatchError{
		sentModel:     normalizeObservedUpstreamResponseModel(sentModel),
		responseModel: normalizeObservedUpstreamResponseModel(responseModel),
	}
}

func (g *geminiResponseModelRetry) prepare(ctx context.Context, resp *http.Response, stream bool) error {
	if stream {
		if err := g.bufferStreamUntilModel(ctx, resp); err != nil {
			_ = resp.Body.Close()
			return err
		}
		return nil
	}
	body, err := readUpstreamResponseBodyLimited(resp.Body, resolveUpstreamResponseReadLimit(g.cfg))
	_ = resp.Body.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if err := checkGeminiResponseModel(body, g.model); err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

func (g *geminiResponseModelRetry) bufferStreamUntilModel(ctx context.Context, resp *http.Response) error {
	// 校验前的注释、内容和工具调用一起暂存，最多沿用非 SSE 兜底的 1 MiB 上限。
	limit := min(int64(geminiSSEFallbackBodyLimit), resolveUpstreamResponseReadLimit(g.cfg))
	reader := newBoundedSSELineReader(io.LimitReader(resp.Body, limit+1), g.cfg)
	events := geminiResponseModelEventReader{lines: reader}
	var prefix bytes.Buffer
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wire, payload, err := events.readEvent()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if int64(len(wire)) > limit-int64(prefix.Len()) {
			return fmt.Errorf("cannot safely verify upstream response model before the %d-byte stream buffer limit", limit)
		}
		_, _ = prefix.Write(wire)
		if geminiResponseModel(payload) != "" {
			if err := checkGeminiResponseModel(payload, g.model); err != nil {
				return err
			}
			break
		}
		if errors.Is(err, io.EOF) {
			// 上游忽略 alt=sse 返回 JSON 时仍校验；始终缺少字段则保持未知，原样放行。
			if err := checkGeminiResponseModel(prefix.Bytes(), g.model); err != nil {
				return err
			}
			break
		}
	}
	resp.Body = &geminiResponseModelStream{
		Closer: resp.Body,
		reader: geminiResponseModelEventReader{lines: newBoundedSSELineReader(io.MultiReader(bytes.NewReader(prefix.Bytes()), bytes.NewReader(events.pending), reader.reader, resp.Body), g.cfg)},
		model:  g.model,
	}
	return nil
}

type geminiResponseModelEventReader struct {
	lines      *boundedSSELineReader
	pending    []byte
	pendingErr error
}

func (r *geminiResponseModelEventReader) readLine() ([]byte, error) {
	if len(r.pending) == 0 {
		if r.pendingErr != nil {
			return nil, r.pendingErr
		}
		r.pending, r.pendingErr = r.lines.ReadLine()
		if r.pendingErr != nil && !errors.Is(r.pendingErr, io.EOF) {
			return nil, r.pendingErr
		}
	}
	// 有界读取保留原字节；同一个读取块内的裸 CR 也属于合法 SSE 换行。
	advance, line, _ := scanSSELinesPreservingEndings(r.pending, errors.Is(r.pendingErr, io.EOF))
	r.pending = r.pending[advance:]
	if len(r.pending) == 0 {
		return line, r.pendingErr
	}
	return line, nil
}

func (r *geminiResponseModelEventReader) readEvent() ([]byte, []byte, error) {
	var wire, data bytes.Buffer
	for {
		line, err := r.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, nil, err
		}
		_, _ = wire.Write(line)
		trimmed := bytes.TrimRight(line, "\r\n")
		value, isData := bytes.CutPrefix(trimmed, []byte("data:"))
		if isData || bytes.Equal(trimmed, []byte("data")) {
			// SSE 的多条 data 字段以换行连接，只去掉冒号后的一个空格。
			_, _ = data.Write(bytes.TrimPrefix(value, []byte(" ")))
			_ = data.WriteByte('\n')
		}
		if len(trimmed) == 0 || errors.Is(err, io.EOF) {
			return wire.Bytes(), bytes.TrimSuffix(data.Bytes(), []byte("\n")), err
		}
	}
}

type geminiResponseModelStream struct {
	io.Closer
	reader  geminiResponseModelEventReader
	model   string
	pending []byte
	err     error
}

func (r *geminiResponseModelStream) Read(p []byte) (int, error) {
	if len(r.pending) == 0 && r.err == nil {
		wire, payload, err := r.reader.readEvent()
		if err != nil && !errors.Is(err, io.EOF) {
			r.err = err
			return 0, err
		}
		if checkErr := checkGeminiResponseModel(payload, r.model); checkErr != nil {
			r.err = checkErr
			return 0, checkErr
		}
		r.pending, r.err = wire, err
	}
	if len(r.pending) > 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	return 0, r.err
}

func recordGeminiResponseModelStreamError(c *gin.Context, err error) {
	var mismatch *geminiResponseModelMismatchError
	if errors.As(err, &mismatch) {
		upstreamResponseModelObserverFromContext(c).Observe(mismatch.responseModel, true)
	}
	setOpsUpstreamError(c, http.StatusBadGateway, err.Error(), "")
	MarkOpsStreamFailure(c, "upstream_error", "RESPONSE_MODEL_MISMATCH", err.Error(), http.StatusBadGateway)
}

func writeGeminiResponseModelStreamError(c *gin.Context, err error) {
	recordGeminiResponseModelStreamError(c, err)
	payload, _ := json.Marshal(gin.H{"error": gin.H{
		"code":    http.StatusBadGateway,
		"message": err.Error(),
		"status":  googleapi.HTTPStatusToGoogleStatus(http.StatusBadGateway),
	}})
	_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", payload)
	c.Writer.Flush()
}
