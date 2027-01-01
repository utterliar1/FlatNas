package main

import (
	"flatnasgo-backend/config"
	"flatnasgo-backend/handlers"
	"flatnasgo-backend/middleware"
	"flatnasgo-backend/ws"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	socketio "github.com/googollee/go-socket.io"
	"github.com/googollee/go-socket.io/engineio"
	"github.com/googollee/go-socket.io/engineio/transport"
	"github.com/googollee/go-socket.io/engineio/transport/polling"
	"github.com/googollee/go-socket.io/engineio/transport/websocket"
)

func init() {
	mime.AddExtensionType(".gif", "image/gif")
	mime.AddExtensionType(".webp", "image/webp")
	mime.AddExtensionType(".svg", "image/svg+xml")
	mime.AddExtensionType(".ico", "image/x-icon")
	mime.AddExtensionType(".jpeg", "image/jpeg")
	mime.AddExtensionType(".mp3", "audio/mpeg")
	mime.AddExtensionType(".flac", "audio/flac")
	mime.AddExtensionType(".wav", "audio/wav")
	mime.AddExtensionType(".m4a", "audio/mp4")
	mime.AddExtensionType(".ogg", "audio/ogg")
}

func staticCacheControlForPath(reqPath string) string {
	switch {
	case strings.HasPrefix(reqPath, "/assets/"):
		return "public, max-age=31536000, immutable"
	case strings.HasPrefix(reqPath, "/icons/"),
		strings.HasPrefix(reqPath, "/backgrounds/"),
		strings.HasPrefix(reqPath, "/mobile_backgrounds/"),
		strings.HasPrefix(reqPath, "/icon-cache/"),
		strings.HasPrefix(reqPath, "/public/"),
		reqPath == "/favicon.ico":
		return "public, max-age=604800, stale-while-revalidate=86400"
	case reqPath != "/" && reqPath != "/index.html" && path.Ext(reqPath) != "":
		return "public, max-age=604800, stale-while-revalidate=86400"
	default:
		return ""
	}
}

func normalizeBasePath(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" || value == "/" {
		return ""
	}
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	value = strings.TrimRight(value, "/")
	if value == "/" {
		return ""
	}
	return value
}

func mountPath(basePath, reqPath string) string {
	if basePath == "" {
		return reqPath
	}
	if reqPath == "/" {
		return basePath
	}
	return basePath + reqPath
}

func hasMountedPrefix(reqPath, prefix string) bool {
	return reqPath == prefix || strings.HasPrefix(reqPath, prefix+"/")
}

func trimBasePath(basePath, reqPath string) string {
	if basePath == "" {
		return reqPath
	}
	if reqPath == basePath {
		return "/"
	}
	if strings.HasPrefix(reqPath, basePath+"/") {
		return strings.TrimPrefix(reqPath, basePath)
	}
	return reqPath
}

// defaultTrustedProxies 默认只信任回环与私网/链路本地代理（如同网桥上的 lucky 反代、
// 局域网反代、Tailscale 网段）。公网直连时对端是公网 IP，不在信任列表内，
// 其伪造的 X-Forwarded-For / X-Real-IP 会被 Gin 忽略，限流无法靠轮换伪造头绕过；
// 经 lucky 转发时对端是私网地址，Gin 会从 XFF 链中取真实客户端 IP 供限流使用。
// 可用环境变量 TRUSTED_PROXIES 覆盖（逗号分隔 CIDR/IP；设为 "none" 表示不信任任何代理）。
// 注意：局域网内设备本身落在私网段内，直连时仍可伪造 XFF——这是「信任私网反代」的
// 固有取舍，公网面已封堵；如需更严，可用 TRUSTED_PROXIES 收窄到反代容器所在网段。
var defaultTrustedProxies = []string{
	"127.0.0.0/8",
	"::1/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
	"fc00::/7",
	"fe80::/10",
}

func trustedProxiesFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES"))
	if raw == "" {
		return defaultTrustedProxies
	}
	if strings.EqualFold(raw, "none") {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func configureTrustedProxies(r *gin.Engine) {
	if err := r.SetTrustedProxies(trustedProxiesFromEnv()); err != nil {
		log.Printf("SetTrustedProxies failed, falling back to trusting no proxies: %v", err)
		_ = r.SetTrustedProxies(nil)
	}
}

// resolvePublicFile 把请求路径解析为 PublicDir 内的文件路径。
// 安全要求（H1 路径穿越修复）：
//   - 拒绝任何 ".." 路径段（含反斜杠分隔的变体，兼容 Windows 构建）；
//     URL 中的 %2e%2e、%2f 等编码在进入这里之前已被 net/url 解码进 URL.Path。
//   - Join 后做 Clean + 前缀校验，拼接结果必须仍位于 PublicDir 内
//     （与 handlers.ServeOwnedAsset / userFilePath 的既有写法一致）。
//   - 若目标存在且为符号链接，解析真实路径后再校验一次，防止链接逃逸。
//
// 返回 ok=false 表示路径非法（穿越尝试），调用方应直接 404，不要走 SPA 回退。
func resolvePublicFile(publicDir, reqPath string) (string, bool) {
	if strings.Contains(reqPath, "\x00") {
		return "", false
	}
	for _, seg := range strings.FieldsFunc(reqPath, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", false
		}
	}
	root := filepath.Clean(publicDir)
	candidate := filepath.Clean(filepath.Join(root, filepath.FromSlash(reqPath)))
	if candidate != root && !strings.HasPrefix(candidate, root+string(os.PathSeparator)) {
		return "", false
	}
	if realRoot, err := filepath.EvalSymlinks(root); err == nil {
		if realCandidate, err := filepath.EvalSymlinks(candidate); err == nil {
			if realCandidate != realRoot && !strings.HasPrefix(realCandidate, realRoot+string(os.PathSeparator)) {
				return "", false
			}
			candidate = realCandidate
		}
	}
	return candidate, true
}

func main() {
	fmt.Println("Backend process started")
	gin.SetMode(gin.ReleaseMode)
	config.Init()
	handlers.InitWidgetCache()
	handlers.InitGeocodingCache()
	handlers.StartIPFetcher()
	handlers.StartDataWarmup()
	handlers.StartThumbSync()
	handlers.StartTransferJanitor()
	handlers.NewWeatherPoller().Start()

	r := gin.New()
	configureTrustedProxies(r)
	r.Use(func(c *gin.Context) {
		c.Next()
	})
	if gin.Mode() != gin.ReleaseMode {
		r.Use(gin.Logger())
	}
	r.Use(middleware.RecoveryMiddleware())
	r.Use(middleware.GzipDecompressMiddleware())
	// F-M6：全站 Referrer-Policy，防内网地址/路径经 Referer 外泄给
	// 第三方图标/壁纸源；nosniff 防内容嗅探升级。下游 handler 可
	// 覆盖同名头（如 /proxy 的 sandbox CSP、SVG 静态头）。
	r.Use(func(c *gin.Context) {
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Next()
	})

	basePath := normalizeBasePath(os.Getenv("BASE_PATH"))
	wsPath := mountPath(basePath, "/ws")
	socketIOPath := mountPath(basePath, "/socket.io")
	apiPath := mountPath(basePath, "/api")
	proxyPath := mountPath(basePath, "/proxy")

	// Native WebSocket upgrade must happen before middleware that may wrap
	// the response writer and break Hijack semantics (for example gzip).
	wsManager := ws.NewManager()
	r.GET(wsPath, ws.WSHandler(wsManager))
	ws.SetBroadcaster(&ws.WSBroadcaster{Manager: wsManager})

	// Gzip 压缩中间件 - 大幅减少网络传输量，适应内网穿透/慢速网络环境
	// 排除 /ws 路径，避免破坏 WebSocket 升级
	r.Use(gzip.Gzip(gzip.DefaultCompression, gzip.WithExcludedPaths([]string{wsPath})))

	// 设置请求体大小限制（增加到 50MB，适应大配置文件）
	r.MaxMultipartMemory = 50 << 20 // 50 MB

	allowedOrigins := map[string]struct{}{}
	rawAllowed := strings.TrimSpace(os.Getenv("CORS_ALLOW_ORIGINS"))
	if rawAllowed != "" {
		for _, origin := range strings.Split(rawAllowed, ",") {
			o := strings.TrimSpace(origin)
			if o != "" {
				allowedOrigins[o] = struct{}{}
			}
		}
	}
	allowOriginFunc := func(origin string) bool {
		_, ok := allowedOrigins[origin]
		return ok
	}

	// CORS is disabled by default. Cross-origin access must be explicitly allowlisted.
	if len(allowedOrigins) > 0 {
		r.Use(cors.New(cors.Config{
			AllowOriginFunc:  allowOriginFunc,
			AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "HEAD"},
			AllowHeaders:     []string{"Origin", "Content-Type", "Authorization", "Accept", "X-Requested-With"},
			ExposeHeaders:    []string{"Content-Length"},
			AllowCredentials: true,
			MaxAge:           12 * time.Hour,
		}))
	}

	// Socket.IO
	server := socketio.NewServer(&engineio.Options{
		Transports: []transport.Transport{
			&polling.Transport{
				CheckOrigin: func(r *http.Request) bool {
					origin := r.Header.Get("Origin")
					return isSocketOriginAllowed(r, origin, allowedOrigins)
				},
			},
			&websocket.Transport{
				CheckOrigin: func(r *http.Request) bool {
					origin := r.Header.Get("Origin")
					return isSocketOriginAllowed(r, origin, allowedOrigins)
				},
			},
		},
	})
	server.OnConnect("/", func(s socketio.Conn) error {
		s.SetContext("")
		// 批次 B：握手 cookie 优先（浏览器自动携带），query token /
		// Authorization 头仅作旧客户端过渡。
		token := ""
		if cookieHeader := s.RemoteHeader().Get("Cookie"); cookieHeader != "" {
			if req, err := http.NewRequest(http.MethodGet, "/", nil); err == nil {
				req.Header.Set("Cookie", cookieHeader)
				if ck, err := req.Cookie(middleware.AuthCookieName); err == nil {
					token = ck.Value
				}
			}
		}
		if token == "" {
			u := s.URL()
			token = strings.TrimSpace(u.Query().Get("token"))
		}
		if token == "" {
			token = strings.TrimSpace(s.RemoteHeader().Get("Authorization"))
		}
		if token != "" {
			handlers.AuthorizeSocketConn(s, token)
		}
		return nil
	})
	server.OnDisconnect("/", func(s socketio.Conn, reason string) {
	})
	server.OnEvent("/", "join", func(s socketio.Conn, room string) {
		room = strings.TrimSpace(room)
		if room == "" {
			return
		}
		// res: 资源房间只能由服务端在 fetch 时加入，客户端不得冒充加入收听（N5）。
		if strings.HasPrefix(room, "res:") {
			return
		}
		if strings.HasPrefix(room, "user:") {
			username, _ := s.Context().(string)
			if username == "" || handlers.SocketUserRoom(username) != room {
				return
			}
		}
		s.Join(room)
	})
	handlers.BindHotHandlers(server)
	handlers.BindWeatherHandlers(server)
	handlers.BindRssHandlers(server) // Added RSS handlers
	handlers.BindMemoHandlers(server)
	handlers.BindTodoHandlers(server)
	handlers.BindNetworkHandlers(server)
	handlers.SetSocketServer(server)
	go server.Serve()
	defer server.Close()

	r.GET(socketIOPath+"/*any", gin.WrapH(server))
	r.POST(socketIOPath+"/*any", gin.WrapH(server))

	// WebSocket (原生) - 与 Socket.IO 并行运行，逐步迁移
	// Static Files
	r.Use(func(c *gin.Context) {
		reqPath := trimBasePath(basePath, c.Request.URL.Path)
		if strings.HasPrefix(reqPath, "/api") || strings.HasPrefix(reqPath, "/socket.io") || strings.HasPrefix(reqPath, "/ws") || reqPath == "/proxy" {
			c.Next()
			return
		}
		if cc := staticCacheControlForPath(reqPath); cc != "" {
			c.Header("Cache-Control", cc)
		}
		// 上传的 SVG 可内嵌 <script>，若被浏览器直接打开将在同源执行（存储型 XSS）。
		// 用户上传的壁纸本身是合法 SVG，无法简单拒收，故在「服务端响应」侧加固：
		// 通过 CSP sandbox 禁用其脚本执行能力，并禁止 MIME 嗅探。
		if strings.HasSuffix(strings.ToLower(reqPath), ".svg") {
			c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
			c.Header("X-Content-Type-Options", "nosniff")
		}
		c.Next()
	})
	r.Static(mountPath(basePath, "/assets"), filepath.Join(config.PublicDir, "assets"))
	r.Static(mountPath(basePath, "/icons"), filepath.Join(config.PublicDir, "icons"))
	// index.html 禁止强缓存，避免部署新版本后浏览器仍用旧页面引用已不存在的 chunk（如 LoginModal-xxx.js）导致白屏/加载失败
	indexPath := filepath.Join(config.PublicDir, "index.html")
	r.GET(mountPath(basePath, "/"), func(c *gin.Context) {
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		c.File(indexPath)
	})
	r.GET(mountPath(basePath, "/index.html"), func(c *gin.Context) {
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		c.File(indexPath)
	})
	r.StaticFile(mountPath(basePath, "/favicon.ico"), filepath.Join(config.PublicDir, "favicon.ico"))
	r.GET(mountPath(basePath, "/music/*name"), middleware.OptionalAuthMiddleware(), func(c *gin.Context) {
		c.Params = append(c.Params, gin.Param{Key: "type", Value: "music"})
		handlers.ServeOwnedAsset(c)
	})
	r.GET(mountPath(basePath, "/backgrounds/*name"), middleware.OptionalAuthMiddleware(), func(c *gin.Context) {
		c.Params = append(c.Params, gin.Param{Key: "type", Value: "backgrounds"})
		handlers.ServeOwnedAsset(c)
	})
	r.GET(mountPath(basePath, "/mobile_backgrounds/*name"), middleware.OptionalAuthMiddleware(), func(c *gin.Context) {
		c.Params = append(c.Params, gin.Param{Key: "type", Value: "mobile_backgrounds"})
		handlers.ServeOwnedAsset(c)
	})
	r.Static(mountPath(basePath, "/icon-cache"), config.IconCacheDir)
	r.Static(mountPath(basePath, "/public"), config.PublicDir)
	r.Any(proxyPath, middleware.AuthMiddleware(), handlers.ProxyRequest)

	// Middleware to serve static files from config.PublicDir if they exist
	r.Use(func(c *gin.Context) {
		reqPath := trimBasePath(basePath, c.Request.URL.Path)
		if strings.HasPrefix(reqPath, "/api") || strings.HasPrefix(reqPath, "/socket.io") || strings.HasPrefix(reqPath, "/ws") {
			c.Next()
			return
		}

		// Check if file exists in PublicDir（H1：先做路径穿越校验，非法路径直接 404）
		filePath, ok := resolvePublicFile(config.PublicDir, reqPath)
		if !ok {
			c.Status(http.StatusNotFound)
			c.Abort()
			return
		}
		info, err := os.Stat(filePath)
		if err == nil && !info.IsDir() {
			c.File(filePath)
			c.Abort()
			return
		}

		c.Next()
	})

	// NoRoute handler for SPA（与上面 index 一致：不缓存，避免引用旧 chunk）
	r.NoRoute(func(c *gin.Context) {
		reqPath := trimBasePath(basePath, c.Request.URL.Path)
		if basePath != "" && !hasMountedPrefix(c.Request.URL.Path, basePath) {
			c.Status(http.StatusNotFound)
			return
		}
		// 安全加固：对源码/调试类资源（.map / .ts / .tsx / .vue / .scss 等）
		// 不再走 SPA fallback，避免自动化扫描器误报“源码泄露”。
		// 这些扩展名不属于 SPA 路由的合法 URL，理应直接返回 404。
		lowerReq := strings.ToLower(reqPath)
		debugSuffixes := []string{".map", ".ts", ".tsx", ".vue", ".scss", ".sass", ".less"}
		for _, suf := range debugSuffixes {
			if strings.HasSuffix(lowerReq, suf) {
				c.Status(http.StatusNotFound)
				return
			}
		}
		if !strings.HasPrefix(reqPath, "/api") && !strings.HasPrefix(reqPath, "/socket.io") && !strings.HasPrefix(reqPath, "/ws") {
			c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
			c.File(filepath.Join(config.PublicDir, "index.html"))
			return
		}
		c.Status(http.StatusNotFound)
	})

	// API Routes
	api := r.Group(apiPath)
	{
		api.POST("/login", middleware.LoginRateLimit(), handlers.Login)
		api.POST("/logout", middleware.OptionalAuthMiddleware(), handlers.Logout)
		api.GET("/auth/me", middleware.OptionalAuthMiddleware(), handlers.AuthMe)
		api.POST("/auth/session", middleware.AuthMiddleware(), handlers.AuthSession)
		api.POST("/helper/code", middleware.AuthMiddleware(), handlers.HelperCode)
		api.POST("/helper/exchange", middleware.LoginRateLimit(), handlers.HelperExchange)
		api.POST("/register", middleware.RegisterRateLimit(), handlers.Register)
		api.POST("/access/unlock", handlers.UnlockAccess) // 访问码解锁（隐藏分组），公开端点，内置限流
		api.POST("/access/lock", handlers.LockAccess)     // 重新上锁，清除解锁 Cookie
		api.GET("/data", middleware.OptionalAuthMiddleware(), handlers.GetData)
		api.GET("/version", middleware.OptionalAuthMiddleware(), handlers.GetVersion)
		api.GET("/system-config", handlers.GetSystemConfig)
		api.GET("/ip", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetIP)
		api.GET("/hot", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetHot)
		api.GET("/rss", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetRss)
		api.GET("/rss/meta", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetRssMeta)
		api.GET("/weather", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetWeather)
		// H8：POST body 传天气私钥（字段 city/source/key/projectId/keyId/privateKey），GET 保留兼容
		api.POST("/weather", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetWeather)
		api.GET("/custom-scripts", middleware.OptionalAuthMiddleware(), handlers.GetCustomScripts) // Added Custom Scripts
		api.GET("/config/proxy-status", handlers.GetProxyStatus)
		api.GET("/widgets/:id", middleware.OptionalAuthMiddleware(), handlers.GetWidget) // Added Widget Data
		api.GET("/memo/:id", middleware.AuthMiddleware(), handlers.GetMemo)

		// Icon Routes
		api.GET("/ali-icons", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetAliIcons)
		api.GET("/get-icon-base64", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetIconBase64)
		api.POST("/icon-cache", middleware.OptionalAuthMiddleware(), middleware.IconCacheRateLimit(), handlers.CacheIcon)

		// Amap Proxy Routes
		api.GET("/amap/weather", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetAmapWeather)
		api.POST("/amap/weather", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.GetAmapWeather)
		api.GET("/amap/ip", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.ProxyAmapIP)
		api.POST("/amap/ip", middleware.OptionalAuthMiddleware(), middleware.PublicFetchRateLimit(), handlers.ProxyAmapIP)

		api.GET("/ping", middleware.OptionalAuthMiddleware(), middleware.PingRateLimit(), handlers.Ping) // Hardened: input validation + rate limit
		api.GET("/rtt", handlers.RTT)                                                                    // Added RTT for frontend latency check
		api.POST("/visitor/track", middleware.OptionalAuthMiddleware(), middleware.VisitorRateLimit(), handlers.TrackVisitor)
		api.GET("/transfer/file/:filename", middleware.OptionalAuthMiddleware(), handlers.ServeFile)
		api.GET("/transfer/thumb/:filename/:size", middleware.OptionalAuthMiddleware(), handlers.ServeThumb)
		api.GET("/music-list", middleware.OptionalAuthMiddleware(), handlers.GetMusicList) // Added Music List
		api.GET("/backgrounds", middleware.OptionalAuthMiddleware(), handlers.ListBackgrounds)
		api.GET("/mobile_backgrounds", middleware.OptionalAuthMiddleware(), handlers.ListMobileBackgrounds)

		// Protected Routes
		authorized := api.Group("/")
		authorized.Use(middleware.AuthMiddleware())
		{
			// User Management
			authorized.GET("/admin/users", handlers.GetUsers)
			authorized.POST("/admin/users", handlers.AddUser)
			authorized.DELETE("/admin/users/:usr", handlers.DeleteUser)
			authorized.POST("/admin/license", handlers.UploadLicense)
			authorized.POST("/admin/icon-cache/cleanup", handlers.CleanUnusedIconCache) // 图标缓存回收，body {"dryRun":bool}

			authorized.POST("/save", handlers.SaveData) // Added SaveData
			authorized.PUT("/memo/:id", handlers.SaveMemo)
			authorized.PUT("/widgets/:id", handlers.SaveSingleWidget)      // Phase 3: Fine-grained widget save
			authorized.POST("/widgets/batch", handlers.GetWidgetsBatch)    // Delta Push: batch widget query
			authorized.POST("/system-config", handlers.UpdateSystemConfig) // Added SystemConfig Update
			authorized.POST("/data/import", handlers.ImportData)           // Added ImportData
			authorized.POST("/default/save", handlers.SaveDefault)
			authorized.POST("/reset", handlers.ResetData)
			authorized.POST("/custom-scripts", handlers.SaveCustomScripts)

			// Wallpaper
			authorized.GET("/wallpaper/proxy", handlers.ProxyWallpaper)
			authorized.POST("/wallpaper/resolve", handlers.ResolveWallpaper)
			authorized.POST("/wallpaper/fetch", handlers.FetchWallpaper)

			// Backgrounds Management
			authorized.DELETE("/backgrounds/:name", handlers.DeleteBackground)
			authorized.DELETE("/mobile_backgrounds/:name", handlers.DeleteMobileBackground)
			authorized.POST("/backgrounds/upload", handlers.UploadBackground)
			authorized.POST("/mobile_backgrounds/upload", handlers.UploadMobileBackground)
			authorized.POST("/music/upload", handlers.UploadMusic) // Added Music Upload
			authorized.DELETE("/music", handlers.DeleteMusic)      // Added Music Delete

			// Transfer
			authorized.GET("/transfer/items", handlers.GetTransferItems)
			authorized.POST("/transfer/text", handlers.SendText)
			authorized.POST("/transfer/upload/init", handlers.UploadInit)
			authorized.POST("/transfer/upload/chunk", handlers.UploadChunk)
			authorized.POST("/transfer/upload/complete", handlers.UploadComplete)
			authorized.GET("/transfer/upload/status", handlers.UploadStatus)
			authorized.POST("/transfer/upload/cancel", handlers.UploadCancel)
			authorized.POST("/transfer/download-token", handlers.DownloadToken)
			authorized.DELETE("/transfer/items/:id", handlers.DeleteItem)
			authorized.POST("/transfer/generate-thumb/:filename/:size", handlers.GenerateThumb)
			authorized.POST("/transfer/regenerate-thumbs", handlers.RegenerateThumbs)

			// Config Versions
			authorized.GET("/config-versions", handlers.GetConfigVersions)
			authorized.POST("/config-versions", handlers.SaveConfigVersion)
			authorized.POST("/config-versions/restore", handlers.RestoreConfigVersion)
			authorized.DELETE("/config-versions/:id", handlers.DeleteConfigVersion)
		}
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}
	host := strings.TrimSpace(os.Getenv("HOST"))
	if host == "" {
		host = "0.0.0.0"
	}
	addr := host + ":" + port
	log.Printf("Server starting on %s (basePath=%s)", addr, func() string {
		if basePath == "" {
			return "/"
		}
		return basePath
	}())
	if err := r.Run(addr); err != nil {
		log.Fatal("Server failed to start: ", err)
	}
	log.Println("Server stopped")
	select {}
}

func isSocketOriginAllowed(r *http.Request, origin string, allowedOrigins map[string]struct{}) bool {
	if origin == "" {
		return true
	}
	if _, ok := allowedOrigins[origin]; ok {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}
