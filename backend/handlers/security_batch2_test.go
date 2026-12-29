package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"flatnasgo-backend/config"
	"flatnasgo-backend/models"
	"flatnasgo-backend/utils"

	"github.com/gin-gonic/gin"
)

// serveAs 以指定登录用户身份调用 handler（username 为空即访客）。
func serveAs(handler gin.HandlerFunc, method, path, body, username string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	wrap := func(c *gin.Context) {
		if username != "" {
			c.Set("username", username)
		}
		handler(c)
	}
	routePath := path
	if idx := strings.Index(routePath, "?"); idx >= 0 {
		routePath = routePath[:idx]
	}
	r.Handle(method, routePath, wrap)
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

const richAdminData = `{
	"username":"admin","password":"$2a$10$hashhashhash","authVersion":3,"version":9,
	"unknownTop":"should-not-leak",
	"appConfig":{
		"customTitle":"MyNav","background":"/backgrounds/bg.jpg","customCss":"body{}",
		"customJs":"alert(1)","customJsList":[{"id":"j1","content":"evil()","enable":true}],
		"customJsDisclaimerAgreed":true,
		"amapKey":"AMAP-SECRET","qweatherPrivateKey":"QW-PRIVATE","qweatherProjectId":"proj",
		"qweatherKeyId":"kid","hefengJwt":"JWT-SECRET","weatherSource":"qweather",
		"weatherApiUrl":"https://example.com/?key=SECRET","internalDomains":"192.168.1.0/24",
		"unknownAppField":"should-not-leak",
		"searchEngines":[{"id":"g","key":"google","label":"Google","urlTemplate":"https://g/?q={q}"}]
	},
	"groups":[
		{"id":"g1","title":"Public","mobileColumns":5,"mobileGridGap":8,"mobileCardSize":82,"mobileIconSize":40,"items":[
			{"id":"i1","title":"Site","url":"https://example.com","lanUrl":"http://192.168.1.5","isPublic":true},
			{"id":"i2","title":"Private","url":"https://private.example.com","isPublic":false}
		]},
		{"id":"g2","title":"Hidden","protected":true,"items":[
			{"id":"i3","title":"SecretSite","url":"https://secret.example.com","isPublic":true}
		]},
		{"id":"g3","title":"Shared","shared":true,"items":[
			{"id":"i4","title":"SharedSite","url":"https://shared.example.com","isPublic":true}
		]}
	],
	"widgets":[
		{"id":"w1","type":"clock","isPublic":true,"enable":true,"data":{"city":"Shanghai"}},
		{"id":"w2","type":"memo","isPublic":true,"enable":true,"data":{"content":"my private memo"}},
		{"id":"w3","type":"music","isPublic":true,"enable":true,"data":{"username":"u","password":"MUSIC-PWD","token":"MUSIC-TOKEN"}},
		{"id":"w4","type":"customCss","isPublic":true,"enable":true,"data":{"html":"<script>evil()</script>"}},
		{"id":"w5","type":"clock","isPublic":false,"enable":true,"data":{"city":"Beijing"}}
	],
	"rssFeeds":[
		{"id":"f1","url":"https://example.com/feed.xml","title":"PublicFeed","enable":true,"isPublic":true},
		{"id":"f2","url":"https://example.com/private.xml?token=RSS-TOKEN","title":"PrivateFeed","enable":true,"isPublic":false}
	],
	"rssCategories":[{"id":"c1","name":"Cat","feeds":[]}],
	"groupOrder":["g1","g2","g3"]
}`

func assertNotContains(t *testing.T, body string, forbidden ...string) {
	t.Helper()
	for _, f := range forbidden {
		if strings.Contains(body, f) {
			t.Fatalf("response/file must not contain %q: %s", f, body)
		}
	}
}

func TestSaveDefaultSanitizesTemplate(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	adminFile := filepath.Join(dataDir, "users", "admin.json")
	if err := os.WriteFile(adminFile, []byte(richAdminData), 0600); err != nil {
		t.Fatal(err)
	}
	rec := serveAs(SaveDefault, http.MethodPost, "/api/default/save", "", "admin")
	if rec.Code != http.StatusOK {
		t.Fatalf("SaveDefault expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	raw, err := os.ReadFile(config.DefaultFile)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	assertNotContains(t, body,
		"AMAP-SECRET", "QW-PRIVATE", "JWT-SECRET", "alert(1)", "evil()",
		"SecretSite", "SharedSite", "192.168.1.5", "MUSIC-PWD", "MUSIC-TOKEN",
		"my private memo", "authVersion", "password", "should-not-leak", "RSS-TOKEN")
	for _, want := range []string{"MyNav", "Public", "Site", "PublicFeed"} {
		if !strings.Contains(body, want) {
			t.Fatalf("template should keep %q: %s", want, body)
		}
	}
}

func TestInitUserFileSanitizesLegacyTemplate(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	// 存量模板（修复前保存）含密钥与 protected 分组
	if err := os.WriteFile(config.DefaultFile, []byte(richAdminData), 0600); err != nil {
		t.Fatal(err)
	}
	if err := initUserFile("newbie", "$2a$10$somehash"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "users", "newbie.json"))
	if err != nil {
		t.Fatal(err)
	}
	assertNotContains(t, string(raw),
		"AMAP-SECRET", "QW-PRIVATE", "SecretSite", "SharedSite", "alert(1)", "MUSIC-PWD", "RSS-TOKEN")
	if !strings.Contains(string(raw), "MyNav") {
		t.Fatalf("new user should inherit sanitized template appearance: %s", raw)
	}
	// 独占创建：重复 init 应报已存在而非覆盖
	if err := initUserFile("newbie", "$2a$10$otherhash"); err == nil {
		t.Fatal("second initUserFile must fail instead of overwriting")
	}
}

func TestGuestGetDataWhitelist(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	adminFile := filepath.Join(dataDir, "users", "admin.json")
	if err := os.WriteFile(adminFile, []byte(richAdminData), 0600); err != nil {
		t.Fatal(err)
	}
	rec := serveAs(GetData, http.MethodGet, "/api/data", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("guest GetData expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	assertNotContains(t, body,
		"AMAP-SECRET", "QW-PRIVATE", "JWT-SECRET", "alert(1)", "evil()",
		"SecretSite", "Private", "192.168.1.5", "MUSIC-PWD", "MUSIC-TOKEN",
		"my private memo", "authVersion", "should-not-leak", "RSS-TOKEN",
		"PrivateFeed", "Beijing", "internalDomains", "weatherApiUrl")
	var resp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// 前端角色判定依赖 username+version，必须保留
	if resp["username"] != "admin" || resp["version"] == nil {
		t.Fatalf("guest view must keep username/version for frontend role detection: %v", resp)
	}
	appConfig, _ := resp["appConfig"].(map[string]interface{})
	if appConfig["customTitle"] != "MyNav" || appConfig["background"] != "/backgrounds/bg.jpg" {
		t.Fatalf("guest appConfig lost rendering fields: %v", appConfig)
	}
	if appConfig["customJs"] != "" || appConfig["customCss"] != "" {
		t.Fatalf("guest customJs/customCss must be explicitly emptied: %v", appConfig)
	}
	if _, ok := appConfig["searchEngines"]; !ok {
		t.Fatal("guest appConfig should keep searchEngines")
	}
	groups, _ := resp["groups"].([]interface{})
	// g1（公开条目）+ g3（shared 但条目公开，访客读 admin 文件可见公开条目）
	if len(groups) != 2 {
		t.Fatalf("expected 2 guest groups, got %d: %s", len(groups), body)
	}
	g1, _ := groups[0].(map[string]interface{})
	if g1["mobileColumns"] != float64(5) || g1["mobileCardSize"] != float64(82) {
		t.Fatalf("guest group should keep mobile layout fields: %v", g1)
	}
	feeds, _ := resp["rssFeeds"].([]interface{})
	if len(feeds) != 1 {
		t.Fatalf("guest should only get public enabled rss feeds, got %v", feeds)
	}
	widgets, _ := resp["widgets"].([]interface{})
	if len(widgets) != 4 {
		t.Fatalf("guest should get 4 public widgets, got %d", len(widgets))
	}
}

func TestGuestGetWidgetSanitized(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	if err := os.WriteFile(filepath.Join(dataDir, "users", "admin.json"), []byte(richAdminData), 0600); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/widgets/:id", GetWidget)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/widgets/w3", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	assertNotContains(t, rec.Body.String(), "MUSIC-PWD", "MUSIC-TOKEN")
}

func setupTransferTest(t *testing.T) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	tempDir := t.TempDir()
	oldDoc := config.DocDir
	config.DocDir = filepath.Join(tempDir, "doc")
	t.Cleanup(func() { config.DocDir = oldDoc })
	ensureDir(getUploadsDir())
	return tempDir
}

func writeTransferIndex(t *testing.T, items []models.TransferItem) {
	t.Helper()
	ensureDir(getTransferDir())
	if err := utils.WriteJSON(getTransferIndexFile(), models.TransferData{Items: items}); err != nil {
		t.Fatal(err)
	}
}

func TestTransferStoredExtAndServeHeaders(t *testing.T) {
	for name, want := range map[string]string{
		"x.html": ".bin", "x.SVG": ".bin", "x.js": ".bin", "noext": ".bin",
		"photo.PNG": ".png", "archive.tar.gz": ".gz", "doc.pdf": ".pdf",
		"weird.verylongext": ".bin",
	} {
		if got := storedTransferExt(name); got != want {
			t.Fatalf("storedTransferExt(%q)=%q want %q", name, got, want)
		}
	}

	setupTransferTest(t)
	// 存量危险文件（修复前上传的 .html）
	if err := os.WriteFile(filepath.Join(getUploadsDir(), "abc123.html"), []byte("<script>alert(1)</script>"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(getUploadsDir(), "def456.png"), []byte{0x89, 'P', 'N', 'G'}, 0644); err != nil {
		t.Fatal(err)
	}
	writeTransferIndex(t, []models.TransferItem{
		{ID: "1", Type: "file", Sender: "admin", File: &models.TransferFile{Name: "evil.html", Size: 25, Type: "text/html", Url: "/api/transfer/file/abc123.html"}},
		{ID: "2", Type: "file", Sender: "admin", File: &models.TransferFile{Name: "pic.png", Size: 4, Type: "image/png", Url: "/api/transfer/file/def456.png"}},
	})

	serve := func(path string) *httptest.ResponseRecorder {
		r := gin.New()
		r.GET("/api/transfer/file/:filename", func(c *gin.Context) {
			c.Set("username", "admin")
			ServeFile(c)
		})
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	rec := serve("/api/transfer/file/abc123.html")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("html must be attachment, got %q", cd)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("html content-type must be octet-stream, got %q", ct)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("missing nosniff/CSP sandbox: %v", rec.Header())
	}

	rec = serve("/api/transfer/file/def456.png")
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
		t.Fatalf("png preview should be inline, got %q", cd)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("png content-type wrong: %q", ct)
	}
	rec = serve("/api/transfer/file/def456.png?download=1")
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("download=1 must be attachment, got %q", cd)
	}
}

func TestTransferQuota(t *testing.T) {
	setupTransferTest(t)
	oldBytes, oldItems := maxTransferBytesPerUser, maxTransferItemsPerUser
	maxTransferBytesPerUser = 1000
	maxTransferItemsPerUser = 2
	t.Cleanup(func() { maxTransferBytesPerUser, maxTransferItemsPerUser = oldBytes, oldItems })

	writeTransferIndex(t, []models.TransferItem{
		{ID: "1", Type: "file", Sender: "wlup", File: &models.TransferFile{Name: "a.bin", Size: 900, Url: "/api/transfer/file/a.bin"}},
	})
	if checkTransferQuota("wlup", 200) {
		t.Fatal("900+200 over 1000 quota must be rejected")
	}
	if !checkTransferQuota("wlup", 100) {
		t.Fatal("900+100 within quota must pass")
	}
	if !checkTransferQuota("admin", 4000) {
		t.Fatal("admin quota is 5x, 4000 must pass")
	}
	// UploadInit 超配额直接 413
	rec := serveAs(UploadInit, http.MethodPost, "/api/transfer/upload/init",
		`{"fileName":"big.bin","size":200,"mime":"application/octet-stream","chunkSize":200}`, "wlup")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("UploadInit over quota expected 413, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestIconCacheQuotaAndDataURLPrecheck(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tempDir := t.TempDir()
	oldDir := config.IconCacheDir
	config.IconCacheDir = filepath.Join(tempDir, "icon-cache")
	t.Cleanup(func() { config.IconCacheDir = oldDir })
	if err := os.MkdirAll(config.IconCacheDir, 0755); err != nil {
		t.Fatal(err)
	}
	oldTotal, oldFiles := maxIconCacheTotalBytes, maxIconCacheFiles
	t.Cleanup(func() { maxIconCacheTotalBytes, maxIconCacheFiles = oldTotal, oldFiles })

	content := []byte(strings.Repeat("x", 200))
	maxIconCacheTotalBytes = 100
	if _, _, iconErr := cacheNormalizedIconContent(content, "image/png"); iconErr == nil ||
		iconErr.Status != http.StatusInsufficientStorage {
		t.Fatalf("expected 507 quota error, got %v", iconErr)
	}
	maxIconCacheTotalBytes = 1 << 20
	path, hit, iconErr := cacheNormalizedIconContent(content, "image/png")
	if iconErr != nil || hit || !strings.HasPrefix(path, "/icon-cache/") {
		t.Fatalf("first cache failed: path=%q hit=%v err=%v", path, hit, iconErr)
	}
	if _, hit, _ := cacheNormalizedIconContent(content, "image/png"); !hit {
		t.Fatal("second cache of same content must be cache hit")
	}

	// dataUrl 解码前大小检查：编码长度超限直接 413
	huge := "data:image/png;base64," + strings.Repeat("A", ((maxIconCacheSize+2)/3)*4+4)
	if _, _, iconErr := decodeIconDataURL(huge); iconErr == nil ||
		iconErr.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized dataUrl, got %v", iconErr)
	}
}

func TestIconCacheGC(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	tempDir := t.TempDir()
	oldIcon, oldVersions := config.IconCacheDir, config.ConfigVersionsDir
	config.IconCacheDir = filepath.Join(tempDir, "icon-cache")
	config.ConfigVersionsDir = filepath.Join(dataDir, "config_versions")
	t.Cleanup(func() { config.IconCacheDir, config.ConfigVersionsDir = oldIcon, oldVersions })
	if err := os.MkdirAll(config.IconCacheDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(config.ConfigVersionsDir, 0755); err != nil {
		t.Fatal(err)
	}
	// admin 配置引用 used.png
	admin := `{"groups":[{"id":"g","items":[{"id":"i","icon":"/icon-cache/used.png"}]}]}`
	if err := os.WriteFile(filepath.Join(dataDir, "users", "admin.json"), []byte(admin), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for name, mtime := range map[string]time.Time{
		"used.png":   old,
		"orphan.png": old,
		"recent.png": time.Now(),
	} {
		p := filepath.Join(config.IconCacheDir, name)
		if err := os.WriteFile(p, []byte("12345"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	resp, err := runIconCacheGC(true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if resp.DeletedCount != 1 || resp.SkippedRecentCount != 1 || resp.ReferencedCount != 1 {
		t.Fatalf("dryRun stats wrong: %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(config.IconCacheDir, "orphan.png")); err != nil {
		t.Fatal("dryRun must not delete")
	}
	resp, err = runIconCacheGC(false, time.Now())
	if err != nil || resp.DeletedCount != 1 || resp.FreedBytes != 5 {
		t.Fatalf("gc stats wrong: %+v err=%v", resp, err)
	}
	if _, err := os.Stat(filepath.Join(config.IconCacheDir, "orphan.png")); !os.IsNotExist(err) {
		t.Fatal("orphan old file must be deleted")
	}
	for _, keep := range []string{"used.png", "recent.png"} {
		if _, err := os.Stat(filepath.Join(config.IconCacheDir, keep)); err != nil {
			t.Fatalf("%s must be kept", keep)
		}
	}
	// 非管理员接口拒绝
	rec := serveAs(CleanUnusedIconCache, http.MethodPost, "/api/admin/icon-cache/cleanup", `{"dryRun":true}`, "wlup")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin GC expected 403, got %d", rec.Code)
	}
}

func TestWeatherCacheKeyHashedAndPostBody(t *testing.T) {
	payload := WeatherPayload{City: "Shanghai", Source: "qweather", ProjectId: "proj", KeyId: "kid", PrivateKey: "QW-PRIVATE-KEY"}
	key := buildWeatherCacheKey(payload)
	assertNotContains(t, key, "QW-PRIVATE-KEY", "proj", "kid")
	if key != buildWeatherCacheKey(payload) {
		t.Fatal("cache key must be deterministic")
	}
	other := payload
	other.PrivateKey = "different"
	if buildWeatherCacheKey(other) == key {
		t.Fatal("different private key must produce different cache key")
	}

	// POST body 优先于 query：预置 body 对应缓存，query 给别的城市
	oldPath := sharedWidgetCache.filePath
	sharedWidgetCache.filePath = ""
	t.Cleanup(func() { sharedWidgetCache.filePath = oldPath })
	_ = sharedWidgetCache.Set(widgetCacheKindWeather, key,
		&WeatherData{City: "Shanghai", Temp: "20", Text: "晴"}, 0, "ok")
	t.Cleanup(func() {
		sharedWidgetCache.mu.Lock()
		delete(sharedWidgetCache.cache[widgetCacheKindWeather], key)
		sharedWidgetCache.mu.Unlock()
	})

	rec := serveAs(GetWeather, http.MethodPost, "/api/weather?city=Beijing",
		`{"city":"Shanghai","source":"qweather","projectId":"proj","keyId":"kid","privateKey":"QW-PRIVATE-KEY"}`, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"temp":"20"`) {
		t.Fatalf("POST body weather expected cached 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// 别名字段
	rec = serveAs(GetWeather, http.MethodPost, "/api/weather",
		`{"city":"Shanghai","source":"qweather","qweatherProjectId":"proj","qweatherKeyId":"kid","qweatherPrivateKey":"QW-PRIVATE-KEY"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST alias fields expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// GET 兼容
	rec = serveAs(GetWeather, http.MethodGet,
		"/api/weather?city=Shanghai&source=qweather&projectId=proj&keyId=kid&privateKey=QW-PRIVATE-KEY", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET weather compat expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestWidgetCacheAtomic0600AndLegacyPurge(t *testing.T) {
	tempDir := t.TempDir()
	file := filepath.Join(tempDir, "widget_cache.json")
	legacy := `{"weather":{"Shanghai|qweather||proj|kid|QW-PRIVATE":{"data":{},"updatedAt":1,"ttl":0,"sourceStatus":"ok"}},` +
		`"rss":{"https://example.com/feed?token=RSS-TOKEN":{"data":[],"updatedAt":1,"ttl":900,"sourceStatus":"ok"}},` +
		`"hot":{"weibo":{"data":[],"updatedAt":1,"ttl":180,"sourceStatus":"ok"}}}`
	if err := os.WriteFile(file, []byte(legacy), 0644); err != nil {
		t.Fatal(err)
	}
	cache := &WidgetCache{
		filePath:   file,
		cache:      make(map[string]map[string]*WidgetCacheItem),
		refreshing: make(map[string]bool),
	}
	cache.load()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	assertNotContains(t, string(raw), "QW-PRIVATE", "RSS-TOKEN")
	if !strings.Contains(string(raw), "weibo") {
		t.Fatal("hot cache should survive purge")
	}
	info, _ := os.Stat(file)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("widget_cache perm must be 0600, got %o", info.Mode().Perm())
	}
	_ = cache.Set(widgetCacheKindWeather, "v2:Shanghai|uapi|abc", &WeatherData{City: "Shanghai"}, time.Minute, "ok")
	cache.flushSave()
	info, _ = os.Stat(file)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("after save perm must stay 0600, got %o", info.Mode().Perm())
	}
}

func TestVisitorMergeWrite(t *testing.T) {
	tempDir := t.TempDir()
	tracker := &visitorTracker{filePathOverride: filepath.Join(tempDir, "visitors.json")}
	for i := 0; i < 3; i++ {
		stats := tracker.track(time.Now())
		if stats.TotalVisitors != int64(i+1) {
			t.Fatalf("total=%d want %d", stats.TotalVisitors, i+1)
		}
	}
	if _, err := os.Stat(tracker.filePath()); !os.IsNotExist(err) {
		t.Fatal("visitor stats must be merged in memory, not written per request")
	}
	tracker.flushNow()
	raw, err := os.ReadFile(tracker.filePath())
	if err != nil || !strings.Contains(string(raw), `"totalVisitors":3`) {
		t.Fatalf("flushed stats wrong: %s err=%v", raw, err)
	}
}

func TestForceCooldownAndRssKey(t *testing.T) {
	fc := &forceCooldown{last: make(map[string]time.Time)}
	now := time.Now()
	if !fc.allow("k", time.Minute, now) {
		t.Fatal("first force must pass")
	}
	if fc.allow("k", time.Minute, now.Add(10*time.Second)) {
		t.Fatal("second force within cooldown must be denied")
	}
	if !fc.allow("k", time.Minute, now.Add(61*time.Second)) {
		t.Fatal("force after cooldown must pass")
	}
	assertNotContains(t, rssCacheKey("https://example.com/feed?token=SECRET"), "SECRET", "example.com")
	if rssURLHost("https://example.com/feed?token=SECRET") != "example.com" {
		t.Fatal("rssURLHost must strip path/query")
	}
}

func TestRegisterPasswordLengthAndRace(t *testing.T) {
	setupAuthTestDirs(t, `{"authMode":"multi","allowRegister":true}`)
	rec := postJSON(t, Register, "/api/register", `{"username":"shorty","password":"short"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("short password expected 400, got %d", rec.Code)
	}
	rec = postJSON(t, Register, "/api/register", `{"username":"Admin","password":"longenough1"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("register Admin (case variant) expected 400, got %d", rec.Code)
	}

	// 并发同名注册只有一个成功
	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := serveAs(Register, http.MethodPost, "/api/register",
				fmt.Sprintf(`{"username":"racer","password":"password-%d-long"}`, idx), "")
			codes[idx] = rec.Code
		}(i)
	}
	wg.Wait()
	ok, conflict := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		}
	}
	if ok != 1 || conflict != n-1 {
		t.Fatalf("concurrent register: ok=%d conflict=%d codes=%v", ok, conflict, codes)
	}
	// 大小写变体视为已占用
	rec = postJSON(t, Register, "/api/register", `{"username":"RACER","password":"longenough1"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("case-variant duplicate expected 409, got %d", rec.Code)
	}
}

func TestAssetQuotaCheck(t *testing.T) {
	tempDir := t.TempDir()
	owner := "wlup"
	meta := map[string]assetMetaEntry{}
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("song%d.mp3", i)
		if err := os.WriteFile(filepath.Join(tempDir, name), []byte("1234567890"), 0644); err != nil {
			t.Fatal(err)
		}
		meta[name] = assetMetaEntry{Owner: &owner}
	}
	if checkAssetQuota(meta, tempDir, "wlup", 1, 10, 3, 1<<30) {
		t.Fatal("file count quota must reject 4th file")
	}
	if checkAssetQuota(meta, tempDir, "wlup", 1, 100, 10, 50) {
		t.Fatal("byte quota must reject")
	}
	if !checkAssetQuota(meta, tempDir, "admin", 1, 10, 3, 1<<30) {
		t.Fatal("admin 5x quota must pass (no admin-owned files)")
	}
}

func TestDeployScriptsNoRecursiveChmod(t *testing.T) {
	for _, name := range []string{"deploy_debian.sh", filepath.Join("debian", "deploy.sh")} {
		raw, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Skipf("script not found from test cwd: %v", err)
		}
		body := string(raw)
		if strings.Contains(body, "chmod -R") {
			t.Fatalf("%s must not recursive chmod data dirs", name)
		}
		if !strings.Contains(body, "chmod 600") || !strings.Contains(body, "secret.key") {
			t.Fatalf("%s must tighten secret.key to 600", name)
		}
	}
}

func TestGuestUnlockedSeesProtectedPublicItems(t *testing.T) {
	var data map[string]interface{}
	if err := json.Unmarshal([]byte(richAdminData), &data); err != nil {
		t.Fatal(err)
	}
	locked := buildGuestDataView(data, false)
	raw, _ := json.Marshal(locked)
	assertNotContains(t, string(raw), "SecretSite")
	unlocked := buildGuestDataView(data, true)
	raw, _ = json.Marshal(unlocked)
	if !strings.Contains(string(raw), "SecretSite") {
		t.Fatalf("unlocked guest should see protected public items: %s", raw)
	}
	assertNotContains(t, string(raw), "AMAP-SECRET", "alert(1)", "192.168.1.5")
}

func TestSanitizeSharedGroups(t *testing.T) {
	raw := []interface{}{
		map[string]interface{}{
			"id": "g3", "title": "Shared", "shared": true, "protected": true,
			"unknown": "leak",
			"items": []interface{}{
				map[string]interface{}{"id": "i4", "title": "S", "url": "https://s.example.com",
					"lanUrl": "http://192.168.1.9", "isPublic": false},
			},
		},
	}
	out := sanitizeSharedGroups(raw)
	encoded, _ := json.Marshal(out)
	assertNotContains(t, string(encoded), "192.168.1.9", "leak")
	for _, want := range []string{`"shared":true`, `"protected":true`, `"readonly":true`, "https://s.example.com"} {
		if !strings.Contains(string(encoded), want) {
			t.Fatalf("shared group missing %s: %s", want, encoded)
		}
	}
}

func TestSocketFetchLimiter(t *testing.T) {
	limiter := &socketFetchLimiter{buckets: make(map[string]*socketBucket)}
	now := time.Now()
	for i := 0; i < 30; i++ {
		if !limiter.allow("1.2.3.4:1", now) {
			t.Fatalf("burst token %d must pass", i)
		}
	}
	if limiter.allow("1.2.3.4:1", now) {
		t.Fatal("over burst must be denied")
	}
	if !limiter.allow("5.6.7.8:1", now) {
		t.Fatal("other IP must have own bucket")
	}
	if !limiter.allow("1.2.3.4:1", now.Add(time.Second)) {
		t.Fatal("refill after 1s must pass")
	}
}
