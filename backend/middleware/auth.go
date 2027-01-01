package middleware

// 批次 B（F-M5/F6）：cookie 认证双接受过渡。
//
// 鉴权凭据来源（优先级）：
//  1. HttpOnly cookie（flatnas_auth）——新前端登录/迁移后走这里，
//     token 不再进 localStorage，XSS 读不到。
//  2. Authorization: Bearer ——旧前端、浏览器助手、API 客户端过渡期
//     继续可用，不立刻坏。
//  3. ?token= 查询参数——仅 GET/HEAD（媒体/缩略图旧链接），写请求
//     不再接受，避免 token 进 URL 的同时被当 CSRF 载体。新前端已
//     不再拼接主 token，后续批次可整体移除。
//
// CSRF：cookie 是环境凭据，写请求（POST/PUT/PATCH/DELETE）若以
// cookie 鉴权，必须带自定义头 X-Requested-With（跨站表单/简单请求
// 带不了）或 Origin/Referer 与 Host 同源；Bearer 鉴权豁免（跨站
// 请求拿不到 token）。SameSite=Lax 是第一道，这里是第二道。
// 身份以 cookie 为准；若同时带了同用户的有效 Bearer，视为 Bearer
// 请求豁免 CSRF——过渡期旧前端（localStorage token + 新 cookie 并存）
// 的写请求不会被误伤。
//
// 登出注销：新签发 token 带 jti，登出把 jti 哈希写入注销名单
// （内存 + DataDir/revoked_tokens.json 持久化，过期自动清理），
// 被盗 cookie/token 在登出后即失效，不必 bump authVersion 踢掉
// 全部设备。旧 token 无 jti，无法单独注销，登出仅清 cookie。

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flatnasgo-backend/config"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

const (
	// AuthCookieName 登录 cookie 名。
	AuthCookieName = "flatnas_auth"
	// AuthTokenTTL token 与 cookie 有效期：与既有 JWT 30 天对齐，
	// 不让 Silva 频繁登录；登出注销 + HttpOnly 已大幅收窄暴露面。
	AuthTokenTTL = 30 * 24 * time.Hour
	// CSRFHeader cookie 鉴权写请求必须携带的自定义头。
	CSRFHeader = "X-Requested-With"
)

// AuthIdentity 一次鉴权解析出的身份。
type AuthIdentity struct {
	Username    string
	AuthVersion int64
	Source      string // "cookie" | "bearer" | "query"
	JTI         string
	ExpiresAt   time.Time
}

func parseJWTString(tokenString string) (*jwt.Token, error) {
	return jwt.Parse(
		tokenString,
		func(token *jwt.Token) (interface{}, error) {
			return []byte(config.GetSecretKeyString()), nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
	)
}

// parseToken 兼容旧调用/测试：按 cookie → Bearer → ?token= 取第一个
// 非空凭据做签名校验（不查 authVersion/注销名单）。
func parseToken(c *gin.Context) (*jwt.Token, error) {
	tokenString := bearerToken(c)
	if tokenString == "" {
		if ck, err := c.Cookie(AuthCookieName); err == nil {
			tokenString = ck
		}
	}
	if tokenString == "" {
		tokenString = c.Query("token")
	}
	if tokenString == "" {
		return nil, nil
	}
	return parseJWTString(tokenString)
}

func bearerToken(c *gin.Context) string {
	h := strings.TrimSpace(c.GetHeader("Authorization"))
	if h == "" {
		return ""
	}
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return h
}

// ValidateTokenString 校验单个 token（签名、过期、authVersion、注销
// 名单），供 HTTP 中间件、原生 WS、Socket.IO 共用同一判定。
func ValidateTokenString(tokenString, source string) (AuthIdentity, bool) {
	tokenString = strings.TrimSpace(strings.TrimPrefix(tokenString, "Bearer "))
	if tokenString == "" {
		return AuthIdentity{}, false
	}
	tok, err := parseJWTString(tokenString)
	if err != nil || tok == nil || !tok.Valid {
		return AuthIdentity{}, false
	}
	claims, ok := tok.Claims.(jwt.MapClaims)
	if !ok {
		return AuthIdentity{}, false
	}
	username, ok := claims["username"].(string)
	if !ok || username == "" {
		return AuthIdentity{}, false
	}
	currentVersion, exists := config.GetUserAuthVersion(username)
	if !exists {
		return AuthIdentity{}, false
	}
	tokenVersion, hasVersion := claims["authVersion"].(float64)
	if !hasVersion || int64(tokenVersion) != currentVersion {
		return AuthIdentity{}, false
	}
	jti, _ := claims["jti"].(string)
	if jti != "" && isRevoked(jti) {
		return AuthIdentity{}, false
	}
	id := AuthIdentity{
		Username:    username,
		AuthVersion: currentVersion,
		Source:      source,
		JTI:         jti,
	}
	if exp, err := claims.GetExpirationTime(); err == nil && exp != nil {
		id.ExpiresAt = exp.Time
	}
	return id, true
}

// IssueAuthToken 签发带 jti 的 token，exp 为绝对过期时间。
func IssueAuthToken(username string, authVersion int64, exp time.Time) (string, error) {
	jtiBytes := make([]byte, 16)
	if _, err := rand.Read(jtiBytes); err != nil {
		return "", err
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"username":    username,
		"authVersion": authVersion,
		"jti":         hex.EncodeToString(jtiBytes),
		"iat":         time.Now().Unix(),
		"exp":         exp.Unix(),
	})
	return token.SignedString([]byte(config.GetSecretKeyString()))
}

// --- 注销名单（jti 哈希 → 过期时间） ---

var (
	revokedMu     sync.Mutex
	revokedTokens = map[string]int64{}
	revokedLoaded bool
)

func revokedFilePath() string {
	if config.DataDir == "" {
		return ""
	}
	return filepath.Join(config.DataDir, "revoked_tokens.json")
}

func jtiHash(jti string) string {
	sum := sha256.Sum256([]byte(jti))
	return hex.EncodeToString(sum[:])
}

// loadRevokedLocked 首次使用时从磁盘载入；文件损坏时按空名单处理
// （登出注销是纵深防御，损坏不能锁死全体登录）。
func loadRevokedLocked() {
	if revokedLoaded {
		return
	}
	revokedLoaded = true
	p := revokedFilePath()
	if p == "" {
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var stored map[string]int64
	if json.Unmarshal(data, &stored) != nil {
		return
	}
	now := time.Now().Unix()
	for h, exp := range stored {
		if exp > now {
			revokedTokens[h] = exp
		}
	}
}

func persistRevokedLocked() {
	p := revokedFilePath()
	if p == "" {
		return
	}
	data, err := json.Marshal(revokedTokens)
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if os.WriteFile(tmp, data, 0600) != nil {
		return
	}
	_ = os.Rename(tmp, p)
}

func isRevoked(jti string) bool {
	revokedMu.Lock()
	defer revokedMu.Unlock()
	loadRevokedLocked()
	exp, ok := revokedTokens[jtiHash(jti)]
	if !ok {
		return false
	}
	if exp <= time.Now().Unix() {
		delete(revokedTokens, jtiHash(jti))
		return false
	}
	return true
}

// RevokeTokenString 把 token 的 jti 加入注销名单（登出时调用）。
// 签名无效或无 jti 的旧 token 无事可做，返回 false。
func RevokeTokenString(tokenString string) bool {
	tokenString = strings.TrimSpace(strings.TrimPrefix(tokenString, "Bearer "))
	if tokenString == "" {
		return false
	}
	tok, err := parseJWTString(tokenString)
	if err != nil || tok == nil || !tok.Valid {
		return false
	}
	claims, ok := tok.Claims.(jwt.MapClaims)
	if !ok {
		return false
	}
	jti, _ := claims["jti"].(string)
	if jti == "" {
		return false
	}
	exp := time.Now().Add(AuthTokenTTL).Unix()
	if e, err := claims.GetExpirationTime(); err == nil && e != nil {
		exp = e.Unix()
	}
	revokedMu.Lock()
	defer revokedMu.Unlock()
	loadRevokedLocked()
	now := time.Now().Unix()
	for h, e := range revokedTokens {
		if e <= now {
			delete(revokedTokens, h)
		}
	}
	revokedTokens[jtiHash(jti)] = exp
	persistRevokedLocked()
	return true
}

// --- Secure cookie 条件 ---

// trustedProxyNets 与 main.go defaultTrustedProxies 对齐的私网/回环段：
// 只有对端落在这些段（同网桥 lucky 反代、局域网反代）时才相信
// X-Forwarded-Proto。公网直连者伪造该头不会让 cookie 被标 Secure
// （否则浏览器在 HTTP 下拒发 cookie，自锁登录）；局域网 HTTP 直连
// 不带该头，cookie 不标 Secure，不锁死。TRUSTED_PROXIES 环境变量
// 语义与 main.go 一致（none=不信任任何对端，列表=只信任列表）。
var defaultTrustedProxyCIDRs = []string{
	"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12",
	"192.168.0.0/16", "100.64.0.0/10", "fc00::/7", "fe80::/10",
}

func peerIP(c *gin.Context) net.IP {
	addr := strings.TrimSpace(c.Request.RemoteAddr)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}
	return net.ParseIP(strings.Trim(addr, "[]"))
}

func peerIsTrustedProxy(c *gin.Context) bool {
	ip := peerIP(c)
	if ip == nil {
		return false
	}
	raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES"))
	if strings.EqualFold(raw, "none") {
		return false
	}
	cidrs := defaultTrustedProxyCIDRs
	if raw != "" {
		cidrs = nil
		for _, part := range strings.Split(raw, ",") {
			if part = strings.TrimSpace(part); part != "" {
				cidrs = append(cidrs, part)
			}
		}
	}
	for _, cidr := range cidrs {
		if !strings.Contains(cidr, "/") {
			if peer := net.ParseIP(cidr); peer != nil && peer.Equal(ip) {
				return true
			}
			continue
		}
		if _, n, err := net.ParseCIDR(cidr); err == nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

// RequestIsSecure 判断请求是否经 TLS 到达：直连 TLS，或可信私网
// 对端（lucky）声明 X-Forwarded-Proto: https（取链上第一跳）。
// lucky 转发头未实测，按保守设计：头缺失/对端不可信一律按 HTTP，
// cookie 不标 Secure，登录不锁死；代价是该场景 cookie 可经 HTTP
// 降级发送，部署说明中列为验证点。
func RequestIsSecure(c *gin.Context) bool {
	if c.Request.TLS != nil {
		return true
	}
	if !peerIsTrustedProxy(c) {
		return false
	}
	proto := c.GetHeader("X-Forwarded-Proto")
	if i := strings.Index(proto, ","); i >= 0 {
		proto = proto[:i]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// SetAuthCookie 种登录 cookie：HttpOnly + SameSite=Lax + Path=/，
// Secure 按 RequestIsSecure 条件。maxAge 秒，<=0 时用 AuthTokenTTL。
func SetAuthCookie(c *gin.Context, token string, maxAge int) {
	if maxAge <= 0 {
		maxAge = int(AuthTokenTTL / time.Second)
	}
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(AuthCookieName, token, maxAge, "/", "", RequestIsSecure(c), true)
}

// ClearAuthCookie 清除登录 cookie（登出）。属性与 Set 时一致，
// 浏览器才会真正删除（尤其 Secure 标记需匹配）。
func ClearAuthCookie(c *gin.Context) {
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(AuthCookieName, "", -1, "/", "", RequestIsSecure(c), true)
}

// --- CSRF ---

func isWriteMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// CSRFOK cookie 鉴权写请求的 CSRF 校验：自定义头存在，或
// Origin/Referer 与 Host 同源。跨站表单带不了自定义头，其 Origin
// 也不会与 Host 一致。
func CSRFOK(c *gin.Context) bool {
	if strings.TrimSpace(c.GetHeader(CSRFHeader)) != "" {
		return true
	}
	for _, h := range []string{"Origin", "Referer"} {
		v := strings.TrimSpace(c.GetHeader(h))
		if v == "" || v == "null" {
			continue
		}
		if u, err := url.Parse(v); err == nil && u.Host != "" &&
			strings.EqualFold(u.Host, c.Request.Host) {
			return true
		}
	}
	return false
}

// authenticate 解析请求身份。csrfFailed=true 表示身份有效但 cookie
// 鉴权写请求未过 CSRF 校验（AuthMiddleware 拒绝、Optional 降级访客）。
func authenticate(c *gin.Context) (id AuthIdentity, ok bool, csrfFailed bool) {
	var cookieID, bearerID AuthIdentity
	var cookieOK, bearerOK bool
	if ck, err := c.Cookie(AuthCookieName); err == nil && ck != "" {
		cookieID, cookieOK = ValidateTokenString(ck, "cookie")
	}
	if bt := bearerToken(c); bt != "" {
		bearerID, bearerOK = ValidateTokenString(bt, "bearer")
	}

	switch {
	case cookieOK:
		id, ok = cookieID, true
	case bearerOK:
		id, ok = bearerID, true
	default:
		// ?token= 仅限只读方法（旧媒体/缩略图链接过渡）。
		if !isWriteMethod(c.Request.Method) {
			if qt := c.Query("token"); qt != "" {
				id, ok = ValidateTokenString(qt, "query")
			}
		}
	}
	if !ok {
		return AuthIdentity{}, false, false
	}
	if id.Source == "cookie" && isWriteMethod(c.Request.Method) {
		// 同用户有效 Bearer 并存（过渡期旧前端）视为 Bearer 请求豁免。
		if bearerOK && bearerID.Username == id.Username {
			return id, true, false
		}
		if !CSRFOK(c) {
			return id, true, true
		}
	}
	return id, true, false
}

func setIdentity(c *gin.Context, id AuthIdentity) {
	c.Set("username", id.Username)
	c.Set("authSource", id.Source)
	c.Set("authVersion", id.AuthVersion)
	if !id.ExpiresAt.IsZero() {
		c.Set("authExp", id.ExpiresAt.Unix())
	}
}

func AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok, csrfFailed := authenticate(c)
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}
		if csrfFailed {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "CSRF check failed"})
			return
		}
		setIdentity(c, id)
		c.Next()
	}
}

func OptionalAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// CSRF 未过的 cookie 写请求降级为访客身份：端点本身访客可用
		// （天气/图标缓存等），但不得借 cookie 身份记账/归属。
		if id, ok, csrfFailed := authenticate(c); ok && !csrfFailed {
			setIdentity(c, id)
		}
		c.Next()
	}
}
