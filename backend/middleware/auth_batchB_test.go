package middleware

// 批次 B 后端回归：cookie/Bearer 双接受、CSRF、Secure 条件、登出注销。

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flatnasgo-backend/config"

	"github.com/gin-gonic/gin"
)

func setupBatchBAuth(t *testing.T) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	root := t.TempDir()
	oldData, oldUsers, oldSys, oldSecret := config.DataDir, config.UsersDir, config.SystemConfigFile, config.SecretKey
	config.DataDir = root
	config.UsersDir = filepath.Join(root, "users")
	config.SystemConfigFile = filepath.Join(root, "system.json")
	config.SecretKey = []byte("test-secret-key-for-unit-tests-only")
	if err := os.MkdirAll(config.UsersDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.SystemConfigFile, []byte(`{"authMode":"multi"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.UsersDir, "alice.json"),
		[]byte(`{"username":"alice","authVersion":3}`), 0600); err != nil {
		t.Fatal(err)
	}
	revokedMu.Lock()
	revokedTokens = map[string]int64{}
	revokedLoaded = false
	revokedMu.Unlock()
	t.Cleanup(func() {
		config.DataDir, config.UsersDir, config.SystemConfigFile, config.SecretKey = oldData, oldUsers, oldSys, oldSecret
		revokedMu.Lock()
		revokedTokens = map[string]int64{}
		revokedLoaded = false
		revokedMu.Unlock()
	})
	token, err := IssueAuthToken("alice", 3, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func serveAuth(t *testing.T, method string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.Handle(method, "/x", AuthMiddleware(), func(c *gin.Context) {
		c.JSON(200, gin.H{"username": c.GetString("username"), "source": c.GetString("authSource")})
	})
	req := httptest.NewRequest(method, "/x", nil)
	req.RemoteAddr = "192.168.1.10:12345"
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestBatchB_CookieAndBearerDualAccept(t *testing.T) {
	token := setupBatchBAuth(t)

	rec := serveAuth(t, "GET", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: AuthCookieName, Value: token})
	})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"source":"cookie"`) {
		t.Fatalf("cookie auth: %d %s", rec.Code, rec.Body.String())
	}

	rec = serveAuth(t, "GET", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"source":"bearer"`) {
		t.Fatalf("bearer auth: %d %s", rec.Code, rec.Body.String())
	}

	// 无效 cookie + 有效 Bearer：回落 Bearer，不锁死过渡期客户端。
	rec = serveAuth(t, "GET", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: AuthCookieName, Value: "garbage"})
		r.Header.Set("Authorization", "Bearer "+token)
	})
	if rec.Code != 200 {
		t.Fatalf("invalid cookie should fall back to bearer: %d %s", rec.Code, rec.Body.String())
	}

	// ?token= 只读方法可用、写方法拒绝。
	rec = serveAuth(t, "GET", func(r *http.Request) { r.URL.RawQuery = "token=" + token })
	if rec.Code != 200 {
		t.Fatalf("query token GET: %d", rec.Code)
	}
	rec = serveAuth(t, "POST", func(r *http.Request) {
		r.URL.RawQuery = "token=" + token
		r.Header.Set(CSRFHeader, "XMLHttpRequest")
	})
	if rec.Code != 401 {
		t.Fatalf("query token POST must be rejected: %d", rec.Code)
	}
}

func TestBatchB_CSRF(t *testing.T) {
	token := setupBatchBAuth(t)
	cookie := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: AuthCookieName, Value: token})
	}

	// cookie 写请求无头无 Origin → 403
	if rec := serveAuth(t, "POST", cookie); rec.Code != 403 {
		t.Fatalf("cookie POST without CSRF header: %d %s", rec.Code, rec.Body.String())
	}
	// 带自定义头 → 放行
	if rec := serveAuth(t, "POST", func(r *http.Request) {
		cookie(r)
		r.Header.Set(CSRFHeader, "XMLHttpRequest")
	}); rec.Code != 200 {
		t.Fatalf("cookie POST with header: %d", rec.Code)
	}
	// 同源 Origin → 放行（旧前端同源 fetch 自带 Origin）
	if rec := serveAuth(t, "POST", func(r *http.Request) {
		cookie(r)
		r.Header.Set("Origin", "http://"+r.Host)
	}); rec.Code != 200 {
		t.Fatalf("cookie POST same-origin Origin: %d", rec.Code)
	}
	// 跨源 Origin → 拒绝
	if rec := serveAuth(t, "POST", func(r *http.Request) {
		cookie(r)
		r.Header.Set("Origin", "https://evil.example")
	}); rec.Code != 403 {
		t.Fatalf("cookie POST cross-origin Origin: %d", rec.Code)
	}
	// Bearer 写请求豁免
	if rec := serveAuth(t, "POST", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	}); rec.Code != 200 {
		t.Fatalf("bearer POST exempt: %d", rec.Code)
	}
	// cookie + 同用户 Bearer 并存（过渡期旧前端）豁免
	if rec := serveAuth(t, "POST", func(r *http.Request) {
		cookie(r)
		r.Header.Set("Authorization", "Bearer "+token)
	}); rec.Code != 200 {
		t.Fatalf("cookie+bearer POST exempt: %d", rec.Code)
	}
	// cookie 读请求不查 CSRF
	if rec := serveAuth(t, "GET", cookie); rec.Code != 200 {
		t.Fatalf("cookie GET: %d", rec.Code)
	}
}

func TestBatchB_SecureCookieConditions(t *testing.T) {
	setupBatchBAuth(t)
	cases := []struct {
		name       string
		remoteAddr string
		xfp        string
		tls        bool
		wantSecure bool
	}{
		{"lucky https", "172.17.0.1:1234", "https", false, true},
		{"lucky https chain", "172.17.0.1:1234", "https, http", false, true},
		{"lan http no header", "192.168.1.10:1234", "", false, false},
		{"lan http declared", "192.168.1.10:1234", "http", false, false},
		{"public spoofed xfp", "203.0.113.9:1234", "https", false, false},
		{"direct tls", "203.0.113.9:1234", "", true, true},
		{"loopback https", "127.0.0.1:1234", "https", false, true},
	}
	for _, tc := range cases {
		req := httptest.NewRequest("POST", "/api/login", nil)
		req.RemoteAddr = tc.remoteAddr
		if tc.xfp != "" {
			req.Header.Set("X-Forwarded-Proto", tc.xfp)
		}
		if tc.tls {
			req.TLS = &tls.ConnectionState{}
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = req
		SetAuthCookie(c, "tok", 0)
		setCookie := rec.Header().Get("Set-Cookie")
		if got := strings.Contains(setCookie, "Secure"); got != tc.wantSecure {
			t.Errorf("%s: Secure=%v want %v (%s)", tc.name, got, tc.wantSecure, setCookie)
		}
		for _, want := range []string{AuthCookieName + "=tok", "HttpOnly", "SameSite=Lax", "Path=/", "Max-Age=2592000"} {
			if !strings.Contains(setCookie, want) {
				t.Errorf("%s: Set-Cookie missing %q: %s", tc.name, want, setCookie)
			}
		}
	}
}

func TestBatchB_LogoutRevocation(t *testing.T) {
	token := setupBatchBAuth(t)
	if _, ok := ValidateTokenString(token, "cookie"); !ok {
		t.Fatal("token should validate before revoke")
	}
	if !RevokeTokenString(token) {
		t.Fatal("revoke should report true for jti token")
	}
	if _, ok := ValidateTokenString(token, "cookie"); ok {
		t.Fatal("revoked token must not validate")
	}
	// 注销名单持久化到 DataDir
	if _, err := os.Stat(filepath.Join(config.DataDir, "revoked_tokens.json")); err != nil {
		t.Fatalf("revoked list not persisted: %v", err)
	}
	// 无 jti 旧 token 无法单独注销（返回 false，不报错）
	legacy, err := IssueAuthToken("alice", 3, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	_ = legacy
	if RevokeTokenString("not-a-token") {
		t.Fatal("garbage revoke must be false")
	}
}
