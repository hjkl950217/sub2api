package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// FORK-ANCHOR: account-concurrency-batch-handler-test (二开：监控使用轻量并发接口单测)

func newConcurrencyBatchRouter(concurrencyService *service.ConcurrencyService) *gin.Engine {
	handler := NewAccountHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, concurrencyService, nil, nil, nil, nil)
	router := gin.New()
	router.GET("/accounts/concurrency", handler.GetConcurrencyBatch)
	return router
}

func TestGetConcurrencyBatch_MissingIDs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := newConcurrencyBatchRouter(nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/accounts/concurrency", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestGetConcurrencyBatch_InvalidID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := newConcurrencyBatchRouter(nil)

	for _, raw := range []string{"ids=1,abc", "ids=0", "ids=-5", "ids=,"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/accounts/concurrency?"+raw, nil)
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "raw=%s body=%s", raw, rec.Body.String())
	}
}

func TestGetConcurrencyBatch_NoServiceReturnsEmpty(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := newConcurrencyBatchRouter(nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/accounts/concurrency?ids=1,2", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `{"code":0,"message":"success","data":{"concurrency":{}}}`, rec.Body.String())
}
