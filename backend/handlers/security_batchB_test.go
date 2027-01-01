package handlers

// 批次 B 后端回归：登录 cookie、存量 token 迁移、登出清 cookie+注销、
// 助手一次性短码、proxy CSP sandbox 头与兼容开关门控。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flatnasgo-backend/middleware"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func writeBatchBUser(t *testing.T, dataDir, username, password string) {
	t.Helper()
	hashed, err := bcrypt.GenerateFromPassword([]byte(password), 4)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]interface{}{
		"username": username, "password": string(hashed), "authVersion": 1,
		"groups": []interface{}{}, "widgets": []interface{}{}, "appConfig": map[string]interface{}{},
	})
	if err := os.WriteFile(filepath.Join(dataDir, "users", username+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func batchBRouter() *gin.Engine {
	r := gin.New()
	r.POST("/api/login", Login)
	r.POST("/api/logout", middleware.OptionalAuthMiddleware(), Logout)
	r.GET("/api/auth/me", middleware.OptionalAuthMiddleware(), AuthMe)
	r.POST("/api/auth/session", middleware.AuthMiddleware(), AuthSession)
	r.POST("/api/helper/code", middleware.AuthMiddleware(), HelperCode)
	r.POST("/api/helper/exchange", HelperExchange)
	r.GET("/api/data", middleware.AuthMiddleware(), func(c *gin.Context) {
		c.JSON(200, gin.H{"username": c.GetString("username")})
	})
	r.POST("/api/save", middleware.AuthMiddleware(), func(c *gin.Context) {
		c.JSON(200, gin.H{"ok": true})
	})
	return r
}

func doReq(r *gin.Engine, method, path, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.RemoteAddr = "192.168.1.10:12345"
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func authCookieFrom(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == middleware.AuthCookieName {
			return ck
		}
	}
	t.Fatalf("no %s cookie in response: %v", middleware.AuthCookieName, rec.Header())
	return nil
}

func TestBatchB_LoginCookieSessionLogout(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	writeBatchBUser(t, dataDir, "alice", "secret123")
	r := batchBRouter()

	// 登录：种 HttpOnly cookie，响应体仍带 token（双接受过渡）
	rec := doReq(r, "POST", "/api/login", `{"username":"alice","password":"secret123"}`, nil)
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	ck := authCookieFrom(t, rec)
	if !ck.HttpOnly || ck.Path != "/" || ck.SameSite != http.SameSiteLaxMode || ck.Secure {
		t.Fatalf("cookie attrs wrong (LAN http must not be Secure): %+v", ck)
	}
	if ck.MaxAge != 30*24*3600 {
		t.Fatalf("cookie MaxAge=%d want 30d", ck.MaxAge)
	}
	var loginBody map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &loginBody); err != nil || loginBody["token"] == "" {
		t.Fatalf("login body must still carry token: %s", rec.Body.String())
	}
	token := loginBody["token"].(string)

	// cookie 访问受保护接口
	rec = doReq(r, "GET", "/api/data", "", func(req *http.Request) { req.AddCookie(ck) })
	if rec.Code != 200 {
		t.Fatalf("cookie /api/data: %d", rec.Code)
	}
	// Bearer 仍可用
	rec = doReq(r, "GET", "/api/data", "", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
	})
	if rec.Code != 200 {
		t.Fatalf("bearer /api/data: %d", rec.Code)
	}
	// cookie 写请求无 CSRF 头被拒，带头放行
	rec = doReq(r, "POST", "/api/save", `{}`, func(req *http.Request) { req.AddCookie(ck) })
	if rec.Code != 403 {
		t.Fatalf("cookie POST no CSRF header: %d", rec.Code)
	}
	rec = doReq(r, "POST", "/api/save", `{}`, func(req *http.Request) {
		req.AddCookie(ck)
		req.Header.Set(middleware.CSRFHeader, "XMLHttpRequest")
	})
	if rec.Code != 200 {
		t.Fatalf("cookie POST with CSRF header: %d", rec.Code)
	}
	// me 端点
	rec = doReq(r, "GET", "/api/auth/me", "", func(req *http.Request) { req.AddCookie(ck) })
	if !strings.Contains(rec.Body.String(), `"loggedIn":true`) {
		t.Fatalf("me loggedIn: %s", rec.Body.String())
	}
	rec = doReq(r, "GET", "/api/auth/me", "", nil)
	if !strings.Contains(rec.Body.String(), `"loggedIn":false`) {
		t.Fatalf("me guest: %s", rec.Body.String())
	}

	// 登出：清 cookie + 注销 token，旧 cookie/Bearer 均失效
	rec = doReq(r, "POST", "/api/logout", "", func(req *http.Request) {
		req.AddCookie(ck)
		req.Header.Set(middleware.CSRFHeader, "XMLHttpRequest")
	})
	if rec.Code != 200 {
		t.Fatalf("logout: %d %s", rec.Code, rec.Body.String())
	}
	cleared := authCookieFrom(t, rec)
	if cleared.Value != "" || cleared.MaxAge >= 0 {
		t.Fatalf("logout must clear cookie: %+v", cleared)
	}
	rec = doReq(r, "GET", "/api/data", "", func(req *http.Request) { req.AddCookie(ck) })
	if rec.Code != 401 {
		t.Fatalf("revoked cookie must fail: %d", rec.Code)
	}
	rec = doReq(r, "GET", "/api/data", "", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
	})
	if rec.Code != 401 {
		t.Fatalf("revoked bearer must fail: %d", rec.Code)
	}
}

func TestBatchB_SessionExchangeKeepsExpiry(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	writeBatchBUser(t, dataDir, "alice", "secret123")
	r := batchBRouter()

	// 存量 token 还剩 1 小时：换 cookie 后 MaxAge 应≈1 小时而非 30 天
	legacy, err := middleware.IssueAuthToken("alice", 1, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(r, "POST", "/api/auth/session", "", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+legacy)
	})
	if rec.Code != 200 {
		t.Fatalf("session exchange: %d %s", rec.Code, rec.Body.String())
	}
	ck := authCookieFrom(t, rec)
	if ck.MaxAge <= 0 || ck.MaxAge > 3600 {
		t.Fatalf("exchange must not renew expiry, MaxAge=%d", ck.MaxAge)
	}
	rec = doReq(r, "GET", "/api/data", "", func(req *http.Request) { req.AddCookie(ck) })
	if rec.Code != 200 {
		t.Fatalf("exchanged cookie usable: %d", rec.Code)
	}
	// 无凭据 exchange 拒绝
	rec = doReq(r, "POST", "/api/auth/session", "", nil)
	if rec.Code != 401 {
		t.Fatalf("exchange without credential: %d", rec.Code)
	}
}

func TestBatchB_HelperOneTimeCode(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	writeBatchBUser(t, dataDir, "alice", "secret123")
	r := batchBRouter()

	// 未登录不能 mint
	rec := doReq(r, "POST", "/api/helper/code", "", nil)
	if rec.Code != 401 {
		t.Fatalf("helper code unauthenticated: %d", rec.Code)
	}
	token, err := middleware.IssueAuthToken("alice", 1, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	rec = doReq(r, "POST", "/api/helper/code", "", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
	})
	if rec.Code != 200 {
		t.Fatalf("helper code: %d %s", rec.Code, rec.Body.String())
	}
	var codeBody map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &codeBody); err != nil {
		t.Fatal(err)
	}
	code, _ := codeBody["code"].(string)
	if len(code) < 32 {
		t.Fatalf("code too short: %q", code)
	}
	// 兑换成功拿 token 且可用
	rec = doReq(r, "POST", "/api/helper/exchange", `{"code":"`+code+`"}`, nil)
	if rec.Code != 200 {
		t.Fatalf("exchange: %d %s", rec.Code, rec.Body.String())
	}
	var exBody map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &exBody); err != nil || exBody["token"] == "" {
		t.Fatalf("exchange body: %s", rec.Body.String())
	}
	rec = doReq(r, "GET", "/api/data", "", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+exBody["token"].(string))
	})
	if rec.Code != 200 {
		t.Fatalf("helper token usable: %d", rec.Code)
	}
	// 重放同一短码必须失败（单次）
	rec = doReq(r, "POST", "/api/helper/exchange", `{"code":"`+code+`"}`, nil)
	if rec.Code != 401 {
		t.Fatalf("code replay must fail: %d", rec.Code)
	}
	// 伪造短码失败
	rec = doReq(r, "POST", "/api/helper/exchange", `{"code":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`, nil)
	if rec.Code != 401 {
		t.Fatalf("forged code: %d", rec.Code)
	}
}

func TestBatchB_ProxySecurityHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mkCtx := func(path string, headers map[string]string) (*gin.Context, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("GET", path, nil)
		for k, v := range headers {
			c.Request.Header.Set(k, v)
		}
		return c, rec
	}

	// 严格模式：sandbox CSP 不带 allow-same-origin
	c, rec := mkCtx("/proxy?url=https://example.com", nil)
	applyProxySecurityHeaders(c, proxyCompatSameOrigin(c))
	csp := rec.Header().Get("Content-Security-Policy")
	if csp != "sandbox allow-scripts allow-forms allow-popups" {
		t.Fatalf("strict CSP: %q", csp)
	}
	if strings.Contains(csp, "allow-same-origin") {
		t.Fatal("strict CSP must not contain allow-same-origin")
	}
	if rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("XFO: %q", rec.Header().Get("X-Frame-Options"))
	}
	if !strings.Contains(rec.Header().Get("Permissions-Policy"), "camera=()") {
		t.Fatalf("Permissions-Policy: %q", rec.Header().Get("Permissions-Policy"))
	}

	// 兼容参数但顶层导航（钓鱼链接）→ 不认账，仍严格隔离
	c, rec = mkCtx("/proxy?url=https://example.com&fn_same_origin=1", map[string]string{
		"Sec-Fetch-Dest": "document", "Sec-Fetch-Site": "cross-site",
	})
	if proxyCompatSameOrigin(c) {
		t.Fatal("top-level navigation must not get compat mode")
	}
	applyProxySecurityHeaders(c, proxyCompatSameOrigin(c))
	if rec.Header().Get("Content-Security-Policy") != proxySandboxCSP {
		t.Fatal("top-level compat attempt must keep sandbox CSP")
	}

	// 兼容参数 + iframe + 同源 → 认账，不下发 sandbox CSP
	c, rec = mkCtx("/proxy?url=https://example.com&fn_same_origin=1", map[string]string{
		"Sec-Fetch-Dest": "iframe", "Sec-Fetch-Site": "same-origin",
	})
	if !proxyCompatSameOrigin(c) {
		t.Fatal("iframe same-origin compat should be honored")
	}
	applyProxySecurityHeaders(c, true)
	if rec.Header().Get("Content-Security-Policy") != "" {
		t.Fatalf("compat mode must not send sandbox CSP: %q", rec.Header().Get("Content-Security-Policy"))
	}
	if rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatal("compat mode keeps XFO SAMEORIGIN")
	}

	// 无 Sec-Fetch 头（老浏览器）→ 降级严格
	c, _ = mkCtx("/proxy?url=https://example.com&fn_same_origin=1", nil)
	if proxyCompatSameOrigin(c) {
		t.Fatal("missing Sec-Fetch must degrade to strict")
	}
	// iframe 但跨站 embedding → 不认账
	c, _ = mkCtx("/proxy?url=https://example.com&fn_same_origin=1", map[string]string{
		"Sec-Fetch-Dest": "iframe", "Sec-Fetch-Site": "cross-site",
	})
	if proxyCompatSameOrigin(c) {
		t.Fatal("cross-site iframe must not get compat mode")
	}
}
