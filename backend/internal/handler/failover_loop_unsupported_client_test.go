package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestFailoverUnsupportedClientRejectionAndProfitVetoExhaustWithoutBackoff(t *testing.T) {
	fs := NewFailoverState(3, false)
	unscheduler := &mockTempUnscheduler{}
	rejected := &service.UpstreamFailoverError{
		StatusCode: http.StatusBadRequest, Reason: service.GeminiUnsupportedClientReason,
		NextAccountAction: service.NextAccountRetry, RequestScopedTransient: true,
	}
	require.Equal(t, FailoverContinue, fs.HandleFailoverError(context.Background(), unscheduler, 900, service.PlatformGemini, 0, rejected))
	require.Equal(t, FailoverContinue, fs.HandleFailoverError(context.Background(), unscheduler, 901, service.PlatformGemini, 0, newTestFailoverErr(503, false, false)))
	require.Equal(t, FailoverContinue, fs.RecordProfitVeto(901))
	start := time.Now()

	action := fs.HandleSelectionExhausted(context.Background())

	require.Equal(t, FailoverExhausted, action)
	require.Less(t, time.Since(start), time.Second, "所有候选都被本请求永久排除，退避无法恢复候选")
	require.Contains(t, fs.FailedAccountIDs, int64(900))
	require.Contains(t, fs.FailedAccountIDs, int64(901))
	require.Equal(t, 1, fs.ProfitVetoCount())
	require.Equal(t, 2, fs.SwitchCount)
	require.Empty(t, unscheduler.calls)
}
