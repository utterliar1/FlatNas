package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"
)

func TestTieredRateLimiterGuestVsAuthed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	limiter := &tieredRateLimiter{
		guest:  newIPRateLimiter(rate.Limit(0.001), 2, time.Minute),
		authed: newIPRateLimiter(rate.Limit(0.001), 2, time.Minute),
	}
	r := gin.New()
	r.GET("/x", func(c *gin.Context) {
		if c.Query("user") != "" {
			c.Set("username", c.Query("user"))
		}
		c.Next()
	}, limiter.handler(), func(c *gin.Context) { c.Status(http.StatusOK) })

	call := func(path string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "203.0.113.9:1234"
		r.ServeHTTP(rec, req)
		return rec.Code
	}
	if call("/x") != 200 || call("/x") != 200 {
		t.Fatal("guest burst of 2 must pass")
	}
	if call("/x") != http.StatusTooManyRequests {
		t.Fatal("guest over burst must be 429")
	}
	// 登录用户走独立桶，不受访客桶耗尽影响
	if call("/x?user=wlup") != 200 {
		t.Fatal("authed user must have separate bucket")
	}
}
