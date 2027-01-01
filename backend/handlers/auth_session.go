package handlers

// 批次 B（F-M5/F6）：cookie 会话端点与助手一次性短码。
//
//   POST /api/logout          清 cookie + 注销 presented token 的 jti
//   GET  /api/auth/me         前端确认 cookie 会话身份（刷新后恢复登录态）
//   POST /api/auth/session    存量 localStorage token 换 cookie（无感迁移，
//                             新 cookie token 沿用原 token 过期时间，不续期）
//   POST /api/helper/code     登录用户 mint 一次性短码（5 分钟、单次）
//   POST /api/helper/exchange 助手凭短码换 Bearer token（主 token 不再进
//                             URL hash/DOM/历史；旧助手需适配此协议）

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flatnasgo-backend/config"
	"flatnasgo-backend/middleware"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Logout POST /api/logout
// 清除 cookie 并把请求携带的 token（cookie/Bearer）jti 加入注销名单，
// 登出后旧凭据立即失效；不 bump authVersion，不踢其他设备。
// 带 cookie 的登出要求 CSRF 头/同源 Origin，防跨站登出骚扰。
func Logout(c *gin.Context) {
	cookieToken, _ := c.Cookie(middleware.AuthCookieName)
	bearer := strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
	if cookieToken != "" && bearer == "" && !middleware.CSRFOK(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "CSRF check failed"})
		return
	}
	middleware.RevokeTokenString(cookieToken)
	middleware.RevokeTokenString(bearer)
	middleware.ClearAuthCookie(c)
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// AuthMe GET /api/auth/me（OptionalAuth）
// 前端刷新后据此恢复登录态；访客返回 loggedIn=false（200，不报错，
// 避免访客页控制台 401 噪声）。
func AuthMe(c *gin.Context) {
	username := c.GetString("username")
	c.JSON(http.StatusOK, gin.H{
		"loggedIn": username != "",
		"username": username,
	})
}

// AuthSession POST /api/auth/session（AuthMiddleware：Bearer 或 cookie）
// 存量迁移：旧前端 localStorage 里的 token 换成 HttpOnly cookie，
// Silva 部署后首次打开页面无感保持登录，前端随即删掉 localStorage
// token。新 token 沿用 presented token 的过期时间，迁移不续期，
// 避免被盗 token 靠反复 exchange 无限续命。
func AuthSession(c *gin.Context) {
	username := c.GetString("username")
	version, exists := config.GetUserAuthVersion(username)
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	exp := time.Now().Add(middleware.AuthTokenTTL)
	if v, ok := c.Get("authExp"); ok {
		if unix, ok := v.(int64); ok && unix > 0 {
			exp = time.Unix(unix, 0)
		}
	}
	remaining := int(time.Until(exp) / time.Second)
	if remaining <= 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	token, err := middleware.IssueAuthToken(username, version, exp)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to sign token"})
		return
	}
	middleware.SetAuthCookie(c, token, remaining)
	c.JSON(http.StatusOK, gin.H{"success": true, "username": username})
}

// --- 浏览器助手一次性短码 ---

const helperCodeTTL = 5 * time.Minute

type helperCodeEntry struct {
	username    string
	authVersion int64
	expiresAt   time.Time
}

var (
	helperCodeMu    sync.Mutex
	helperCodes     = map[string]helperCodeEntry{} // sha256(code) hex → entry
	helperCodeSweep int
)

func helperCodeHash(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// HelperCode POST /api/helper/code（AuthMiddleware）
// mint 一次性短码供助手握手链接携带，替代旧协议把 30 天主 token
// 明文放进 URL hash（进 DOM/历史/剪贴板长期有效）。
func HelperCode(c *gin.Context) {
	username := c.GetString("username")
	version, exists := config.GetUserAuthVersion(username)
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate code"})
		return
	}
	code := base64.RawURLEncoding.EncodeToString(raw)

	helperCodeMu.Lock()
	helperCodeSweep++
	if helperCodeSweep%64 == 0 {
		now := time.Now()
		for h, e := range helperCodes {
			if now.After(e.expiresAt) {
				delete(helperCodes, h)
			}
		}
	}
	helperCodes[helperCodeHash(code)] = helperCodeEntry{
		username:    username,
		authVersion: version,
		expiresAt:   time.Now().Add(helperCodeTTL),
	}
	helperCodeMu.Unlock()

	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"code":      code,
		"expiresIn": int(helperCodeTTL / time.Second),
	})
}

// HelperExchange POST /api/helper/exchange {"code": "..."}
// 短码单次有效：无论成功失败（过期/authVersion 变化）都立即销毁，
// 防重放。成功返回与登录同规格的 Bearer token 供助手调用 API。
// 路由层挂登录限流，防在线枚举（短码本身 256-bit 随机）。
func HelperExchange(c *gin.Context) {
	var req struct {
		Code string `json:"code"`
	}
	if err := bindJSONLimited(c, &req, maxSmallBodyBytes); err != nil || strings.TrimSpace(req.Code) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}
	hash := helperCodeHash(strings.TrimSpace(req.Code))
	helperCodeMu.Lock()
	entry, ok := helperCodes[hash]
	if ok {
		delete(helperCodes, hash)
	}
	helperCodeMu.Unlock()
	if !ok || time.Now().After(entry.expiresAt) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired code"})
		return
	}
	version, exists := config.GetUserAuthVersion(entry.username)
	if !exists || version != entry.authVersion {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired code"})
		return
	}
	token, err := middleware.IssueAuthToken(entry.username, version, time.Now().Add(middleware.AuthTokenTTL))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to sign token"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "token": token, "username": entry.username})
}
