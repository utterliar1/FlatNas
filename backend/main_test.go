package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestResolvePublicFileRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	publicDir := filepath.Join(root, "server", "public")
	dataDir := filepath.Join(root, "server", "data")
	if err := os.MkdirAll(filepath.Join(publicDir, "assets"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publicDir, "index.html"), []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "secret.key"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}

	blocked := []string{
		"/../data/secret.key",
		"/../../etc/passwd",
		"/assets/../../data/secret.key",
		"/assets/%2e%2e/%2e%2e/data/secret.key", // 进入解析前已被 url 解码为 ../，此处模拟解码后形态见下
		"/..\\data\\secret.key",
		"/assets/..\\..\\data\\secret.key",
	}
	// %2e%2e 在真实请求中由 net/url 解码为 ..，等价于第一条；这里直接验证解码后形态。
	blocked[3] = "/assets/../../data/system.json"
	for _, reqPath := range blocked {
		if got, ok := resolvePublicFile(publicDir, reqPath); ok {
			t.Fatalf("expected traversal %q to be rejected, got %q", reqPath, got)
		}
	}

	allowed := map[string]string{
		"/index.html":      filepath.Join(publicDir, "index.html"),
		"/assets/app.js":   filepath.Join(publicDir, "assets", "app.js"),
		"/some/spa/route":  filepath.Join(publicDir, "some", "spa", "route"),
		"/":                publicDir,
		"/icons/logo..png": filepath.Join(publicDir, "icons", "logo..png"),
		"/data/secret.key": filepath.Join(publicDir, "data", "secret.key"), // public 内的同名路径与真实 data 无关
		"/./index.html":    filepath.Join(publicDir, "index.html"),
		"//assets//app.js": filepath.Join(publicDir, "assets", "app.js"),
	}
	for reqPath, want := range allowed {
		got, ok := resolvePublicFile(publicDir, reqPath)
		if !ok {
			t.Fatalf("expected %q to be allowed", reqPath)
		}
		// EvalSymlinks 可能解析出 /private 等真实路径前缀，只校验后缀与不逃逸语义：
		// 与期望路径同尾且不指向真实 data 目录。
		if filepath.Base(got) != filepath.Base(want) {
			t.Fatalf("resolvePublicFile(%q) = %q, want suffix of %q", reqPath, got, want)
		}
		if got == filepath.Join(dataDir, "secret.key") {
			t.Fatalf("resolvePublicFile(%q) escaped to real data dir", reqPath)
		}
	}
}

func TestResolvePublicFileRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	publicDir := filepath.Join(root, "public")
	outside := filepath.Join(root, "outside.txt")
	if err := os.MkdirAll(publicDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(publicDir, "link.txt")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if got, ok := resolvePublicFile(publicDir, "/link.txt"); ok {
		t.Fatalf("expected symlink escape to be rejected, got %q", got)
	}
}

func TestTrustedProxiesClientIP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	configureTrustedProxies(r)
	r.GET("/ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })

	cases := []struct {
		name       string
		remoteAddr string
		xff        string
		want       string
	}{
		// 公网直连伪造 XFF：对端不在信任列表，伪造头被忽略
		{"public spoof ignored", "203.0.113.9:1234", "1.2.3.4", "203.0.113.9"},
		// 经同网桥反代（lucky，私网对端）：取 XFF 中的真实客户端
		{"via private proxy", "192.168.3.10:1234", "1.2.3.4", "1.2.3.4"},
		// 伪造链前缀：只认最右侧未受信任地址
		{"spoofed chain prefix", "192.168.3.10:1234", "9.9.9.9, 1.2.3.4", "1.2.3.4"},
		// 无 XFF 时回退对端地址
		{"no xff", "192.168.3.10:1234", "", "192.168.3.10"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/ip", nil)
		req.RemoteAddr = tc.remoteAddr
		if tc.xff != "" {
			req.Header.Set("X-Forwarded-For", tc.xff)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Body.String() != tc.want {
			t.Fatalf("%s: ClientIP = %q, want %q", tc.name, rec.Body.String(), tc.want)
		}
	}
}

func TestTrustedProxiesEnvOverride(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "none")
	if got := trustedProxiesFromEnv(); got != nil {
		t.Fatalf("expected nil for none, got %v", got)
	}
	t.Setenv("TRUSTED_PROXIES", "192.168.3.0/24, 10.0.0.1")
	got := trustedProxiesFromEnv()
	if len(got) != 2 || got[0] != "192.168.3.0/24" || got[1] != "10.0.0.1" {
		t.Fatalf("unexpected override parse: %v", got)
	}
}
