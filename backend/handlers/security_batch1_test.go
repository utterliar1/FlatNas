package handlers

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flatnasgo-backend/config"
	"flatnasgo-backend/models"

	"github.com/gin-gonic/gin"
)

// setupAuthTestDirs 把 config 目录指向临时目录并写入 system.json，返回 dataDir。
func setupAuthTestDirs(t *testing.T, systemJSON string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	tempDir := t.TempDir()
	dataDir := filepath.Join(tempDir, "data")
	usersDir := filepath.Join(dataDir, "users")
	if err := os.MkdirAll(usersDir, 0755); err != nil {
		t.Fatal(err)
	}
	systemFile := filepath.Join(dataDir, "system.json")
	if err := os.WriteFile(systemFile, []byte(systemJSON), 0644); err != nil {
		t.Fatal(err)
	}
	oldDataDir, oldUsersDir, oldSystemFile := config.DataDir, config.UsersDir, config.SystemConfigFile
	oldDefaultFile, oldSecret := config.DefaultFile, config.SecretKey
	oldCache, oldCacheMod := sysConfigCache, sysConfigCacheMod
	config.DataDir = dataDir
	config.UsersDir = usersDir
	config.SystemConfigFile = systemFile
	config.DefaultFile = filepath.Join(dataDir, "default.json")
	config.SecretKey = []byte("test-secret-key-for-unit-tests-only")
	sysConfigCache = models.SystemConfig{}
	sysConfigCacheMod = time.Time{}
	t.Cleanup(func() {
		config.DataDir, config.UsersDir, config.SystemConfigFile = oldDataDir, oldUsersDir, oldSystemFile
		config.DefaultFile, config.SecretKey = oldDefaultFile, oldSecret
		sysConfigCache, sysConfigCacheMod = oldCache, oldCacheMod
	})
	return dataDir
}

func postJSON(t *testing.T, handler gin.HandlerFunc, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.POST(path, handler)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestRegisterDisabledByDefault(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	rec := postJSON(t, Register, "/api/register", `{"username":"newbie","password":"secret123"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allowRegister absent, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "users", "newbie.json")); !os.IsNotExist(err) {
		t.Fatalf("user file must not be created when registration disabled, stat err=%v", err)
	}
}

func TestRegisterEnabledExplicitly(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi","allowRegister":true}`)
	rec := postJSON(t, Register, "/api/register", `{"username":"newbie","password":"secret123"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when allowRegister=true, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "users", "newbie.json")); err != nil {
		t.Fatalf("user file should exist: %v", err)
	}
}

func TestLoginCorruptedAdminFileNotOverwritten(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	adminFile := filepath.Join(dataDir, "users", "admin.json")
	corrupted := []byte(`{"username":"admin","password":"$2a$10$broken`)
	if err := os.WriteFile(adminFile, corrupted, 0644); err != nil {
		t.Fatal(err)
	}
	rec := postJSON(t, Login, "/api/login", `{"username":"admin","password":"admin"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for corrupted user file, got %d: %s", rec.Code, rec.Body.String())
	}
	after, err := os.ReadFile(adminFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(corrupted) {
		t.Fatalf("corrupted file must be preserved untouched, got %s", after)
	}
}

func TestLoginMissingAdminFirstInit(t *testing.T) {
	// N2（批次 A）：multi 下 admin.json 缺失不再建默认号；
	// single 首启建号见 security_batchA_test.go。
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	rec := postJSON(t, Login, "/api/login", `{"username":"admin","password":"admin"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected multi missing admin login 401, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "users", "admin.json")); !os.IsNotExist(err) {
		t.Fatalf("default admin file must not be created in multi mode, stat err=%v", err)
	}
	// 非 admin 用户不存在时不建号
	rec = postJSON(t, Login, "/api/login", `{"username":"ghost","password":"whatever"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing non-admin user, got %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "users", "ghost.json")); !os.IsNotExist(err) {
		t.Fatal("missing non-admin user must not be auto-created")
	}
}

func TestLoginPlaintextMigrationPreservesFields(t *testing.T) {
	dataDir := setupAuthTestDirs(t, `{"authMode":"multi"}`)
	userFile := filepath.Join(dataDir, "users", "wlup.json")
	original := `{"username":"wlup","password":"plainpass","groups":[{"id":"g1"}],"appConfig":{"theme":"dark"},"version":7}`
	if err := os.WriteFile(userFile, []byte(original), 0644); err != nil {
		t.Fatal(err)
	}
	rec := postJSON(t, Login, "/api/login", `{"username":"wlup","password":"plainpass"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected plaintext login 200, got %d: %s", rec.Code, rec.Body.String())
	}
	after, err := os.ReadFile(userFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"groups"`, `"g1"`, `"theme"`, `"dark"`, `"$2`} {
		if !strings.Contains(string(after), want) {
			t.Fatalf("migrated file missing %s: %s", want, after)
		}
	}
	if strings.Contains(string(after), "plainpass") {
		t.Fatalf("plaintext password must be gone after migration: %s", after)
	}
}

func TestIsBlockedIPSpecialRanges(t *testing.T) {
	blocked := []string{
		"0.0.0.0", "0.0.0.1", "0.1.2.3", // 0.0.0.0/8 本机语义
		"127.0.0.1", "::1", "::", // loopback / unspecified
		"10.0.0.5", "172.16.0.5", "192.168.3.7", // 私网（含容器网桥邻居）
		"100.64.0.1", "100.74.26.27", // CGNAT / Tailscale
		"169.254.1.1", "fe80::1", // link-local
		"192.0.2.1", "198.51.100.1", "203.0.113.1", // 文档段
		"198.18.0.1", "240.0.0.1", "255.255.255.255", // 基准/保留/广播
		"::ffff:127.0.0.1", "::ffff:192.168.1.1", // v4-mapped 绕过
		"64:ff9b::a9fe:1", "2001:db8::1", "fec0::1", // NAT64/文档/站点本地
		"224.0.0.1", "ff02::1", // 组播
	}
	for _, s := range blocked {
		if !isBlockedIP(net.ParseIP(s)) {
			t.Fatalf("expected %s to be blocked", s)
		}
	}
	allowed := []string{
		"8.8.8.8", "223.5.5.5", "1.1.1.1", // 公网 DNS
		"93.184.216.34",        // example.com 类公网地址
		"2606:4700:4700::1111", // 公网 IPv6
	}
	for _, s := range allowed {
		if isBlockedIP(net.ParseIP(s)) {
			t.Fatalf("expected public %s to be allowed", s)
		}
	}
	if !isBlockedIP(nil) {
		t.Fatal("nil IP must be blocked")
	}
}

func TestGuestPingTargetRestriction(t *testing.T) {
	for _, target := range []string{"127.0.0.1", "192.168.3.7", "10.0.0.1", "0.0.0.0", "::1", "100.74.26.27", "localhost"} {
		if _, ok := resolvePublicPingTarget(target); ok {
			t.Fatalf("guest ping target %q must be rejected", target)
		}
	}
	if resolved, ok := resolvePublicPingTarget("223.5.5.5"); !ok || resolved != "223.5.5.5" {
		t.Fatalf("public target should pass, got %q ok=%v", resolved, ok)
	}

	gin.SetMode(gin.TestMode)
	// 访客打私网 -> 403
	r := gin.New()
	r.GET("/api/ping", Ping)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ping?target=192.168.3.7", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("guest private ping expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	// 登录用户打私网 -> 不被访客限制拦截（200，存活与否取决于本机端口）
	r2 := gin.New()
	r2.GET("/api/ping", func(c *gin.Context) { c.Set("username", "admin"); c.Next() }, Ping)
	rec2 := httptest.NewRecorder()
	r2.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/ping?target=127.0.0.1", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("logged-in private ping expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}
}
