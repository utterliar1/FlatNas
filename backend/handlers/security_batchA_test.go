package handlers

// 批次 A（2027-01-01）后端回归测试：N1 用户名碰撞/文件编码迁移、
// N2 multi 缺失不建默认号、N3 模板/访客脱敏、N4 body 上限/损坏拒绝/
// version 必填/敏感字段保留、N5/N6 Socket 房间与限流键、N13 图标 GC。

import (
	"encoding/json"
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

func serveAsRoute(handler gin.HandlerFunc, method, route, path, body, username string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Handle(method, route, func(c *gin.Context) {
		if username != "" {
			c.Set("username", username)
		}
		handler(c)
	})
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

func writeUserFile(t *testing.T, dataDir, name, content string) string {
	t.Helper()
	p := filepath.Join(dataDir, "users", name+".json")
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

// ---- N2 ----

func TestBatchA_MultiMissingAdminNotCreated(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	rec := postJSON(t, Login, "/api/login", `{"username":"admin","password":"admin"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("multi missing admin expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "users", "admin.json")); !os.IsNotExist(err) {
		t.Fatalf("multi mode must not create default admin, stat err=%v", err)
	}
}

func TestBatchA_SingleFirstInitStillWorks(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"single"}`)
	// data.json 缺失：single 首启建默认 admin 并可登录
	rec := postJSON(t, Login, "/api/login", `{"username":"admin","password":"admin"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("single first-init expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "data.json")); err != nil {
		t.Fatalf("single first-init should create data.json: %v", err)
	}
	// single 模板无 password：默认口令可登录且迁移为哈希
	dataDir2 := setupAuthTestDirs(t, `{"authMode":"single"}`)
	if err := os.WriteFile(filepath.Join(dataDir2, "data.json"),
		[]byte(`{"groups":[],"widgets":[],"appConfig":{},"version":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	rec = postJSON(t, Login, "/api/login", `{"username":"admin","password":"admin"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("single template default login expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	raw, _ := os.ReadFile(filepath.Join(dataDir2, "data.json"))
	if !strings.Contains(string(raw), `"$2`) {
		t.Fatalf("default password should be migrated to bcrypt hash: %s", raw)
	}
}

func TestBatchA_MultiNoPasswordNoFallback(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	writeUserFile(t, dataDir, "admin", `{"username":"admin","groups":[],"version":1}`)
	rec := postJSON(t, Login, "/api/login", `{"username":"admin","password":"admin"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("multi no-password fallback must be refused, got %d", rec.Code)
	}
}

// ---- N1 ----

func TestBatchA_RegisterCollisionNamesRejected(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi","allowRegister":true}`)
	writeUserFile(t, dataDir, "wlup", `{"username":"wlup","password":"x"}`)
	for _, name := range []string{"admin_", "_admin", "wlup_", "_wlup", "___"} {
		rec := postJSON(t, Register, "/api/register",
			`{"username":"`+name+`","password":"secret123"}`)
		if rec.Code == http.StatusOK {
			t.Fatalf("collision-prone username %q must be rejected", name)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "users", name+".json")); !os.IsNotExist(err) {
			t.Fatalf("collision-prone user file %q must not be created", name)
		}
	}
	// 正常名字仍可注册
	rec := postJSON(t, Register, "/api/register", `{"username":"alice_1","password":"secret123"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("normal username expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// 存量 wlup_ 存在时注册 wlup 冲突
	dataDir2 := setupAuthTestDirs(t, `{"authMode":"multi","allowRegister":true}`)
	writeUserFile(t, dataDir2, "wlup_", `{"username":"wlup_","password":"x"}`)
	rec = postJSON(t, Register, "/api/register", `{"username":"wlup","password":"secret123"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("register wlup with legacy wlup_ present expected 409, got %d", rec.Code)
	}
	// 管理员建号同样拒绝
	rec = serveAs(AddUser, http.MethodPost, "/api/admin/users",
		`{"username":"admin_","password":"secret123"}`, "admin")
	if rec.Code == http.StatusOK {
		t.Fatal("AddUser admin_ must be rejected")
	}
}

func TestBatchA_EncodedNamesUnambiguous(t *testing.T) {
	if encodedUserComponent("admin") == encodedUserComponent("admin_") {
		t.Fatal("admin and admin_ must encode differently")
	}
	if memoFilePath("a", "b_c") == memoFilePath("a_b", "c") {
		t.Fatal("memo a+b_c vs a_b+c must differ")
	}
	if versionFilePrefix("wlup") == versionFilePrefix("wlup_") {
		t.Fatal("version prefix wlup vs wlup_ must differ")
	}
}

func TestBatchA_MemoLegacyMigration(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	writeUserFile(t, dataDir, "admin", `{"username":"admin","password":"x","version":1,"widgets":[]}`)
	legacy := filepath.Join(dataDir, "memo_admin_w1.json")
	if err := os.WriteFile(legacy, []byte(`{"content":"old memo","server_ts":5,"mode":"simple"}`), 0600); err != nil {
		t.Fatal(err)
	}
	rec := serveAsRoute(GetMemo, http.MethodGet, "/api/memo/:id", "/api/memo/w1", "", "admin")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "old memo") {
		t.Fatalf("legacy memo should be readable after migration, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(memoFilePath("admin", "w1")); err != nil {
		t.Fatalf("memo should exist at new path: %v", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy memo file should be moved")
	}
	// 老文件不存在时不报错（新 widget 正常初始化）
	rec = serveAsRoute(GetMemo, http.MethodGet, "/api/memo/:id", "/api/memo/w2", "", "admin")
	if rec.Code != http.StatusOK {
		t.Fatalf("new memo expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBatchA_VersionLegacyMigrationAndClean(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	oldVersions, oldDoc := config.ConfigVersionsDir, config.DocDir
	config.ConfigVersionsDir = filepath.Join(dataDir, "config_versions")
	config.DocDir = filepath.Join(dataDir, "doc")
	t.Cleanup(func() { config.ConfigVersionsDir, config.DocDir = oldVersions, oldDoc })
	if err := os.MkdirAll(config.ConfigVersionsDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeUserFile(t, dataDir, "admin",
		`{"username":"admin","password":"$2a$10$hash","authVersion":4,"version":9,"groups":[]}`)
	legacy := filepath.Join(config.ConfigVersionsDir, "admin_123.json")
	vf := `{"id":"123","label":"old","createdAt":123,"data":{"username":"admin","password":"oldhash","authVersion":1,"version":3,"groups":[{"id":"g-old"}]}}`
	if err := os.WriteFile(legacy, []byte(vf), 0600); err != nil {
		t.Fatal(err)
	}
	rec := serveAs(GetConfigVersions, http.MethodGet, "/api/config-versions", "", "admin")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"123"`) {
		t.Fatalf("legacy version should be listed, got %d: %s", rec.Code, rec.Body.String())
	}
	newPath := filepath.Join(config.ConfigVersionsDir, versionFilePrefix("admin")+"123.json")
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("version file should be migrated to new name: %v", err)
	}
	// 还原：password/authVersion 保留当前值
	rec = serveAs(RestoreConfigVersion, http.MethodPost, "/api/config-versions/restore",
		`{"id":"123"}`, "admin")
	if rec.Code != http.StatusOK {
		t.Fatalf("restore expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	raw, _ := os.ReadFile(filepath.Join(dataDir, "users", "admin.json"))
	for _, want := range []string{"$2a$10$hash", `"authVersion":4`, "g-old"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("restored file missing %s: %s", want, raw)
		}
	}
	// 删 admin_ 的数据不得连带删 admin 的新命名文件
	cleanUserData("admin_")
	if _, err := os.Stat(newPath); err != nil {
		t.Fatal("cleanUserData(admin_) must not delete admin version files")
	}
}

// ---- N4 ----

func TestBatchA_SaveDataGuards(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	userFile := writeUserFile(t, dataDir, "wlup",
		`{"username":"wlup","password":"$2a$10$hashhash","authVersion":7,"version":3,"groups":[],"widgets":[],"appConfig":{}}`)

	// 省略 version 拒绝
	rec := serveAs(SaveData, http.MethodPost, "/api/save", `{"groups":[]}`, "wlup")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing version expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	// 正常保存：无 password 保留现有 password/authVersion，payload authVersion 不采信
	rec = serveAs(SaveData, http.MethodPost, "/api/save",
		`{"version":3,"authVersion":1,"username":"admin","groups":[{"id":"g1"}],"widgets":[],"appConfig":{}}`, "wlup")
	if rec.Code != http.StatusOK {
		t.Fatalf("normal save expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	raw, _ := os.ReadFile(userFile)
	for _, want := range []string{"$2a$10$hashhash", `"authVersion":7`, `"username":"wlup"`, `"version":4`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("saved file missing %s: %s", want, raw)
		}
	}
	// 超限 body 413
	big := `{"version":4,"groups":[],"pad":"` + strings.Repeat("x", maxSaveDataBodyBytes) + `"}`
	rec = serveAs(SaveData, http.MethodPost, "/api/save", big, "wlup")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized save expected 413, got %d", rec.Code)
	}
	// 损坏 existing 拒绝覆盖
	corrupted := []byte(`{"username":"wlup","password":"$2a$10$broken`)
	if err := os.WriteFile(userFile, corrupted, 0600); err != nil {
		t.Fatal(err)
	}
	rec = serveAs(SaveData, http.MethodPost, "/api/save", `{"version":0,"groups":[]}`, "wlup")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("corrupted existing expected 500, got %d", rec.Code)
	}
	after, _ := os.ReadFile(userFile)
	if string(after) != string(corrupted) {
		t.Fatal("corrupted file must not be overwritten")
	}
	// Reset 同样拒绝
	if err := os.WriteFile(config.DefaultFile, []byte(`{"groups":[],"widgets":[],"appConfig":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	rec = serveAs(ResetData, http.MethodPost, "/api/reset", "", "wlup")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("reset with corrupted current expected 500, got %d", rec.Code)
	}
	after, _ = os.ReadFile(userFile)
	if string(after) != string(corrupted) {
		t.Fatal("corrupted file must not be reset-overwritten")
	}
}

func TestBatchA_ImportSemantics(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	userFile := writeUserFile(t, dataDir, "wlup",
		`{"username":"wlup","password":"$2a$10$hashhash","authVersion":7,"version":3,"groups":[],"widgets":[],"appConfig":{}}`)
	// 导入无 version、带 password/authVersion：显式覆盖但不改密不回滚
	rec := serveAs(ImportData, http.MethodPost, "/api/data/import",
		`{"password":"newpassword123","authVersion":1,"groups":[{"id":"imp"}],"widgets":[],"appConfig":{}}`, "wlup")
	if rec.Code != http.StatusOK {
		t.Fatalf("import expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	raw, _ := os.ReadFile(userFile)
	for _, want := range []string{"$2a$10$hashhash", `"authVersion":7`, "imp"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("imported file missing %s: %s", want, raw)
		}
	}
	if strings.Contains(string(raw), "newpassword123") {
		t.Fatal("import must not change password")
	}
}

// ---- N3 ----

func TestBatchA_TemplateWidgetWhitelist(t *testing.T) {
	data := map[string]interface{}{
		"appConfig": map[string]interface{}{
			"searchEngines":   []interface{}{map[string]interface{}{"id": "g", "urlTemplate": "https://u:p@search.example/?q={q}&token=<redacted>"}},
			"wallpaperConfig": map[string]interface{}{"type": "api", "url": "https://u:p@wp.example/img?key=WPKEY", "enabled": true},
		},
		"groups": []interface{}{map[string]interface{}{
			"id": "g1", "title": "G",
			"items": []interface{}{map[string]interface{}{
				"id": "i1", "title": "S", "url": "https://user:pass@site.example/?token=<redacted>",
				"backupUrls": []interface{}{"https://u2:p2@bak.example/?sig=SIG1",
					map[string]interface{}{"name": "b", "url": "https://bak2.example/?api_key=AK1"}},
				"icon": "https://u3:p3@icon.example/i.png?token=<redacted>", "isPublic": true,
			}},
		}},
		"widgets": []interface{}{
			map[string]interface{}{"id": "w1", "type": "todo", "data": map[string]interface{}{"items": []interface{}{map[string]interface{}{"text": "SECRET-TODO"}}}},
			map[string]interface{}{"id": "w2", "type": "bookmarks", "data": map[string]interface{}{"categories": []interface{}{map[string]interface{}{"title": "SECRET-BM"}}}},
			map[string]interface{}{"id": "w3", "type": "iframe", "data": map[string]interface{}{"url": "https://secret.example/frame"}},
			map[string]interface{}{"id": "w4", "type": "music", "data": map[string]interface{}{"username": "alice", "queue": []interface{}{"SECRET-SONG"}}},
			map[string]interface{}{"id": "w5", "type": "clock", "data": map[string]interface{}{"style": "retro"}},
			map[string]interface{}{"id": "w6", "type": "unknown-thing", "data": map[string]interface{}{"x": "SECRET-UNKNOWN"}},
			map[string]interface{}{"id": "w7", "type": "weather", "data": map[string]interface{}{"city": "SECRET-CITY", "style": "card"}},
		},
		"rssFeeds": []interface{}{},
	}
	tpl := buildDefaultTemplate(data)
	raw := mustJSON(t, tpl)
	assertNotContains(t, raw,
		"SECRET-TODO", "SECRET-BM", "secret.example/frame", "alice", "SECRET-SONG",
		"SECRET-UNKNOWN", "SECRET-CITY",
		"user:pass@", "u2:p2@", "u3:p3@", "u:p@",
		"TOK1", "SIG1", "AK1", "ITOK", "STOK", "WPKEY")
	for _, want := range []string{"retro", "site.example", "search.example", "wp.example"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("template should keep %q: %s", want, raw)
		}
	}
}

func TestBatchA_GuestStripsCredentials(t *testing.T) {
	data := map[string]interface{}{
		"version":   float64(2),
		"appConfig": map[string]interface{}{"customTitle": "NAS"},
		"groups":    []interface{}{},
		"widgets": []interface{}{
			map[string]interface{}{"id": "w1", "type": "music", "isPublic": true,
				"data": map[string]interface{}{"username": "alice", "userProfile": map[string]interface{}{"id": 42, "displayName": "Alice"},
					"apiUrl": "https://u:p@music.example/?token=<redacted>"}},
			map[string]interface{}{"id": "w2", "type": "bookmarks", "isPublic": true,
				"data": map[string]interface{}{"categories": []interface{}{map[string]interface{}{
					"title": "C", "children": []interface{}{map[string]interface{}{
						"title": "L", "url": "https://u:p@link.example/?sig=SIG9"}}}}}},
		},
		"rssFeeds": []interface{}{
			map[string]interface{}{"id": "f1", "url": "https://feed.example/rss?token=<redacted>",
				"title": "F", "enable": true, "isPublic": true},
		},
	}
	guest := buildGuestDataView(data, false)
	raw := mustJSON(t, guest)
	assertNotContains(t, raw, "alice", "Alice", "userProfile", "u:p@", "MTOK", "SIG9", "RTOK")
	if !strings.Contains(raw, "feed.example/rss") || !strings.Contains(raw, "link.example") {
		t.Fatalf("guest should keep stripped public urls: %s", raw)
	}
}

func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// ---- N5/N6 ----

func TestBatchA_SocketRoomsAndRateKey(t *testing.T) {
	if socketRateLimitKey("1.2.3.4:5678") != "1.2.3.4" {
		t.Fatal("rate key must strip port")
	}
	if socketRateLimitKey("[2001:db8::1]:443") != "2001:db8::1" {
		t.Fatal("rate key must strip IPv6 port/brackets")
	}
	r1 := socketResourceRoom("rss", "https://feed.example/?token=<redacted>")
	r2 := socketResourceRoom("rss", "https://feed.example/?token=<redacted>")
	r3 := socketResourceRoom("rss", "https://other.example/")
	if r1 != r2 || r1 == r3 {
		t.Fatal("resource rooms must be stable per resource and distinct across resources")
	}
	if strings.Contains(r1, "token") || strings.Contains(r1, "feed.example") {
		t.Fatal("room name must not contain the subscription URL")
	}
	if !strings.HasPrefix(r1, "res:") {
		t.Fatal("resource room must carry res: prefix blocked from client join")
	}
	// hot force 冷却键与 HTTP 共用：同一键第二次被拒
	key := "hot:batcha-test-" + time.Now().Format("150405.000000")
	if !allowForceRefresh(key, 60*time.Second) {
		t.Fatal("first force should be allowed")
	}
	if allowForceRefresh(key, 60*time.Second) {
		t.Fatal("second force within cooldown must be denied")
	}
}

// ---- N13 ----

func TestBatchA_IconGCEncodedRefsAndFailClosed(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	oldIcon, oldVersions := config.IconCacheDir, config.ConfigVersionsDir
	config.IconCacheDir = filepath.Join(dataDir, "icon-cache")
	config.ConfigVersionsDir = filepath.Join(dataDir, "config_versions")
	t.Cleanup(func() { config.IconCacheDir, config.ConfigVersionsDir = oldIcon, oldVersions })
	if err := os.MkdirAll(config.IconCacheDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(config.ConfigVersionsDir, 0755); err != nil {
		t.Fatal(err)
	}
	admin := `{"groups":[{"id":"g","items":[` +
		`{"id":"i1","icon":"%2Ficon-cache%2Fenc.png"},` +
		`{"id":"i2","icon":"icon-cache/rel.png"},` +
		`{"id":"i3","icon":"/icon-cache/plain.png?t=123"}]}]}`
	writeUserFile(t, dataDir, "admin", admin)
	old := time.Now().Add(-48 * time.Hour)
	for _, name := range []string{"enc.png", "rel.png", "plain.png", "orphan.png"} {
		p := filepath.Join(config.IconCacheDir, name)
		if err := os.WriteFile(p, []byte("12345"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := runIconCacheGC(false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if resp.DeletedCount != 1 {
		t.Fatalf("only orphan should be deleted, got %+v", resp)
	}
	for _, keep := range []string{"enc.png", "rel.png", "plain.png"} {
		if _, err := os.Stat(filepath.Join(config.IconCacheDir, keep)); err != nil {
			t.Fatalf("referenced %s must be kept", keep)
		}
	}
	// 配置文件超限 -> GC 放弃、不删任何文件
	big := make([]byte, (32<<20)+1)
	if err := os.WriteFile(filepath.Join(dataDir, "users", "big.json"), big, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runIconCacheGC(false, time.Now()); err == nil {
		t.Fatal("GC must fail closed when a config file is too large to scan")
	}
}
