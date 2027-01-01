package handlers

import (
	"net"
	"strings"
	"sync"
	"time"
)

// H7：force/refresh 参数可绕过缓存触发出站抓取，未授权可反复刷。
// 服务端冷却：同一键在冷却期内再次 force 时降级为缓存响应（不报错、
// 不打扰正常前端的手动刷新语义——第一次 force 仍生效）。
// 管理员登录请求不受冷却限制（调用方判断）。

type forceCooldown struct {
	mu   sync.Mutex
	last map[string]time.Time
}

var sharedForceCooldown = &forceCooldown{last: make(map[string]time.Time)}

// allow 记录并判断本次 force 是否放行。
func (f *forceCooldown) allow(key string, cooldown time.Duration, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if prev, ok := f.last[key]; ok && now.Sub(prev) < cooldown {
		return false
	}
	f.last[key] = now
	// 顺手回收过期键，避免 map 只增不减
	if len(f.last) > 1024 {
		for k, t := range f.last {
			if now.Sub(t) >= cooldown {
				delete(f.last, k)
			}
		}
	}
	return true
}

func allowForceRefresh(key string, cooldown time.Duration) bool {
	return sharedForceCooldown.allow(key, cooldown, time.Now())
}

// Socket.IO 的 rss/weather/hot fetch 事件同样是未授权出站入口（H7），
// HTTP 限流覆盖不到。给「缓存未命中触发真实抓取」加每连接 IP 令牌桶：
// 突发 30、2 次/秒，与 HTTP PublicFetch 访客桶同量级；命中缓存不计。
type socketFetchLimiter struct {
	mu      sync.Mutex
	buckets map[string]*socketBucket
}

type socketBucket struct {
	tokens   float64
	lastSeen time.Time
}

var sharedSocketFetchLimiter = &socketFetchLimiter{buckets: make(map[string]*socketBucket)}

func (l *socketFetchLimiter) allow(key string, now time.Time) bool {
	const burst = 30.0
	const refillPerSecond = 2.0
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) > 4096 {
			for k, v := range l.buckets {
				if now.Sub(v.lastSeen) > 10*time.Minute {
					delete(l.buckets, k)
				}
			}
		}
		b = &socketBucket{tokens: burst, lastSeen: now}
		l.buckets[key] = b
	}
	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * refillPerSecond
		if b.tokens > burst {
			b.tokens = burst
		}
		b.lastSeen = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// socketRateLimitKey N6：限流键只取 IP、去掉源端口，否则每次重连
// 换端口即重置令牌桶。解析失败时退回原串（仍有界）。
func socketRateLimitKey(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return strings.Trim(remoteAddr, "[]")
}

func allowSocketFetch(remoteAddr string) bool {
	return sharedSocketFetchLimiter.allow(socketRateLimitKey(remoteAddr), time.Now())
}
