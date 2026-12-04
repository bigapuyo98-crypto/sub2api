package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const GeminiUnsupportedClientReason GatewayFailureReason = "gemini_ar_unsupported_client"

func (s *GeminiMessagesCompatService) checkGeminiUnsupportedClient(
	ctx context.Context, c *gin.Context, account *Account, req *http.Request, resp *http.Response, attempt int,
) (*http.Response, error) {
	if resp.StatusCode != http.StatusBadRequest || !shouldCheckGeminiResponseModel(account, req) {
		return resp, nil
	}
	if err := ctx.Err(); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	body := s.readUpstreamErrorBody(resp)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil ||
		!strings.Contains(envelope.Error.Message, "unsupported client for Antigravity channel") ||
		!strings.Contains(envelope.Error.Message, "Pi Coding Agent requests are rejected upstream by Google") {
		return resp, nil
	}

	requestID := resp.Header.Get("x-request-id")
	if requestID == "" {
		requestID = resp.Header.Get("x-goog-request-id")
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  requestID,
		Kind:               "failover",
		Stage:              string(GatewayFailureStageInference),
		Scope:              string(GatewayFailureScopeRequest),
		Reason:             string(GeminiUnsupportedClientReason),
		Message:            fmt.Sprintf("AR unsupported client rejection (attempt=%d)", attempt),
	})
	return resp, &UpstreamFailoverError{
		StatusCode:             resp.StatusCode,
		ResponseBody:           body,
		ResponseHeaders:        resp.Header.Clone(),
		Stage:                  GatewayFailureStageInference,
		Scope:                  GatewayFailureScopeRequest,
		Reason:                 GeminiUnsupportedClientReason,
		NextAccountAction:      NextAccountRetry,
		RequestScopedTransient: true,
	}
}
