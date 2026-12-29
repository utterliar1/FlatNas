package middleware

import (
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"
)

// ipRateLimiter 基于客户端 IP 的令牌桶限流器。
// 用于保护探测类接口（如 /api/ping）防止被滥用为内网扫描工具。
type ipRateLimiter struct {
	mu       sync.Mutex
	visitors map[string]*visitor
	r        rate.Limit
	b        int
	ttl      time.Duration
}

type visitor struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

func newIPRateLimiter(r rate.Limit, b int, ttl time.Duration) *ipRateLimiter {
	l := &ipRateLimiter{
		visitors: make(map[string]*visitor),
		r:        r,
		b:        b,
		ttl:      ttl,
	}
	go l.cleanup()
	return l
}

func (l *ipRateLimiter) cleanup() {
	for {
		time.Sleep(l.ttl)
		l.mu.Lock()
		now := time.Now()
		for ip, v := range l.visitors {
			if now.Sub(v.lastSeen) > l.ttl {
				delete(l.visitors, ip)
			}
		}
		l.mu.Unlock()
	}
}

func (l *ipRateLimiter) get(ip string) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()
	v, ok := l.visitors[ip]
	if !ok {
		lim := rate.NewLimiter(l.r, l.b)
		l.visitors[ip] = &visitor{limiter: lim, lastSeen: time.Now()}
		return lim
	}
	v.lastSeen = time.Now()
	return v.limiter
}

// pingLimiter 每 IP 限速：稳定速率 2 次/秒，突发上限 10 次。
// 对正常用户的延迟检测完全无感，但能有效阻断高频内网扫描。
var pingLimiter = newIPRateLimiter(rate.Limit(2), 10, 10*time.Minute)
var loginLimiter = newIPRateLimiter(rate.Limit(0.2), 5, 10*time.Minute)
var registerLimiter = newIPRateLimiter(rate.Limit(0.05), 3, 10*time.Minute)

func rateLimit(limiter *ipRateLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !limiter.get(c.ClientIP()).Allow() {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate limited"})
			return
		}
		c.Next()
	}
}

func LoginRateLimit() gin.HandlerFunc { return rateLimit(loginLimiter) }

func RegisterRateLimit() gin.HandlerFunc { return rateLimit(registerLimiter) }

// PingRateLimit 给探测类接口加速率限制。
func PingRateLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := c.ClientIP()
		if !pingLimiter.get(ip).Allow() {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"success": false,
				"error":   "rate limited",
			})
			return
		}
		c.Next()
	}
}

// --- H7：未授权写盘/出站接口限流 ---
// 限流键用 c.ClientIP()：main.go 已 SetTrustedProxies 只信任私网/回环
// 反代（第一批修复），公网直连伪造 X-Forwarded-For 不会被采信，
// 经 lucky 反代时取到真实客户端 IP。登录用户（OptionalAuth 已写入
// username）走独立的更高额度桶，避免正常使用被访客限额误伤。

type tieredRateLimiter struct {
	guest  *ipRateLimiter
	authed *ipRateLimiter
}

func (t *tieredRateLimiter) handler() gin.HandlerFunc {
	return func(c *gin.Context) {
		if username := c.GetString("username"); username != "" {
			if !t.authed.get("user:" + username).Allow() {
				c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate limited"})
				return
			}
		} else if !t.guest.get(c.ClientIP()).Allow() {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate limited"})
			return
		}
		c.Next()
	}
}

var (
	// icon-cache：未授权写盘。访客 1 次/秒、突发 60（足够首屏批量预加载
	// 一批远程图标），登录用户 5 次/秒、突发 120。总量另有磁盘配额兜底。
	iconCacheLimiter = &tieredRateLimiter{
		guest:  newIPRateLimiter(rate.Limit(1), 60, 10*time.Minute),
		authed: newIPRateLimiter(rate.Limit(5), 120, 10*time.Minute),
	}
	// visitor/track：未授权写盘。正常访客每页一次，0.2 次/秒、突发 5 足够。
	visitorLimiter = &tieredRateLimiter{
		guest:  newIPRateLimiter(rate.Limit(0.2), 5, 10*time.Minute),
		authed: newIPRateLimiter(rate.Limit(1), 10, 10*time.Minute),
	}
	// 未授权出站抓取类（weather/hot/rss/ip/ali-icons/get-icon-base64/amap）：
	// 共享一桶，访客 2 次/秒、突发 30（首屏多组件并发拉取不误伤），
	// 登录用户 5 次/秒、突发 60。force/refresh 绕缓存另有服务端冷却。
	publicFetchLimiter = &tieredRateLimiter{
		guest:  newIPRateLimiter(rate.Limit(2), 30, 10*time.Minute),
		authed: newIPRateLimiter(rate.Limit(5), 60, 10*time.Minute),
	}
)

func IconCacheRateLimit() gin.HandlerFunc   { return iconCacheLimiter.handler() }
func VisitorRateLimit() gin.HandlerFunc     { return visitorLimiter.handler() }
func PublicFetchRateLimit() gin.HandlerFunc { return publicFetchLimiter.handler() }
