package config

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

//go:embed default.json
var defaultJson []byte

var (
	BaseDir              string
	DataDir              string
	UsersDir             string
	SystemConfigFile     string
	DefaultFile          string
	SecretFile           string
	DocDir               string
	MusicDir             string
	BackgroundsDir       string
	MobileBackgroundsDir string
	IconCacheDir         string
	PublicDir            string
	ConfigVersionsDir    string
	SecretKey            []byte
)

func Init() {
	cwd, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	baseDirFromEnv := strings.TrimSpace(os.Getenv("BASE_DIR"))
	if baseDirFromEnv != "" {
		BaseDir = baseDirFromEnv
	} else {
		cwdBase := filepath.Base(cwd)
		switch cwdBase {
		case "backend", "frontend":
			repoRoot := filepath.Dir(cwd)
			if dirExists(filepath.Join(repoRoot, "server")) {
				BaseDir = repoRoot
			} else if dirExists(filepath.Join(repoRoot, "win", "server")) {
				BaseDir = filepath.Join(repoRoot, "win")
			} else {
				BaseDir = repoRoot
			}
		case "win":
			BaseDir = cwd
		default:
			if dirExists(filepath.Join(cwd, "server")) {
				BaseDir = cwd
			} else if dirExists(filepath.Join(cwd, "win", "server")) {
				BaseDir = filepath.Join(cwd, "win")
			} else {
				BaseDir = cwd
			}
		}
	}

	DataDir = filepath.Join(BaseDir, "server", "data")
	UsersDir = filepath.Join(DataDir, "users")
	SystemConfigFile = filepath.Join(DataDir, "system.json")
	DefaultFile = filepath.Join(DataDir, "default.json")
	SecretFile = filepath.Join(DataDir, "secret.key")
	DocDir = filepath.Join(BaseDir, "server", "doc")
	MusicDir = filepath.Join(BaseDir, "server", "music")
	BackgroundsDir = filepath.Join(BaseDir, "server", "PC")
	MobileBackgroundsDir = filepath.Join(BaseDir, "server", "APP")
	IconCacheDir = filepath.Join(DataDir, "icon-cache")
	// PublicDir 是后端对外提供前端静态文件的运行目录。
	// 源素材请维护在 frontend/public，构建时会复制到这里；不要直接把这里当素材源目录编辑。
	PublicDir = filepath.Join(BaseDir, "server", "public")
	ConfigVersionsDir = filepath.Join(DataDir, "config_versions")

	ensureDirs()
	ensureSystemConfig()
	ensureDefaultTemplateFile()
	ensureDataFile()
	ensureAdditionalDataFiles()
	loadSecretKey()
}

// init 去掉内嵌 default.json 的 UTF-8 BOM。
// 模板文件曾被 Windows 编辑器保存为带 BOM，而 ensureDataFile 会把字节原样写入
// 新装实例的 data.json —— 之后 utils.ReadJSON 解析失败，首启直接读不到数据。
func init() {
	defaultJson = bytes.TrimPrefix(defaultJson, []byte{0xEF, 0xBB, 0xBF})
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info != nil && info.IsDir()
}

func ensureDirs() {
	dirs := []string{DataDir, UsersDir, DocDir, MusicDir, BackgroundsDir, MobileBackgroundsDir, IconCacheDir, PublicDir, ConfigVersionsDir}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			log.Printf("Failed to create dir %s: %v", dir, err)
		}
	}
}

func ensureSystemConfig() {
	if _, err := os.Stat(SystemConfigFile); err == nil {
		data, err := os.ReadFile(SystemConfigFile)
		if err != nil {
			log.Printf("Failed to read system config: %v", err)
			return
		}
		var current map[string]interface{}
		if err := json.Unmarshal(data, &current); err != nil {
			log.Printf("Failed to parse system config: %v", err)
			return
		}
		changed := false
		if v, ok := current["authMode"].(string); !ok || strings.TrimSpace(v) == "" {
			current["authMode"] = "single"
			changed = true
		}
		if !changed {
			return
		}
		updated, err := json.MarshalIndent(current, "", "  ")
		if err != nil {
			log.Printf("Failed to marshal system config: %v", err)
			return
		}
		if err := os.WriteFile(SystemConfigFile, updated, 0600); err != nil {
			log.Printf("Failed to write system config: %v", err)
		}
		return
	} else if !os.IsNotExist(err) {
		log.Printf("Failed to check system config: %v", err)
		return
	}
	defaultConfig := map[string]interface{}{
		"authMode": "single",
	}
	data, err := json.MarshalIndent(defaultConfig, "", "  ")
	if err != nil {
		log.Printf("Failed to marshal system config: %v", err)
		return
	}
	if err := os.WriteFile(SystemConfigFile, data, 0600); err != nil {
		log.Printf("Failed to write system config: %v", err)
	}
}

func ensureDataFile() {
	dataFile := filepath.Join(DataDir, "data.json")
	if _, err := os.Stat(dataFile); err == nil {
		return
	} else if !os.IsNotExist(err) {
		log.Printf("Failed to check data file: %v", err)
		return
	}

	if len(defaultJson) == 0 {
		log.Printf("Embedded default.json is empty!")
		// Fallback to reading from file if embed fails (shouldn't happen)
		var err error
		defaultJson, err = os.ReadFile(DefaultFile)
		if err != nil {
			if os.IsNotExist(err) {
				log.Printf("Default template not found: %s", DefaultFile)
				return
			}
			log.Printf("Failed to read default template: %v", err)
			return
		}
	}

	if err := os.WriteFile(dataFile, defaultJson, 0600); err != nil {
		log.Printf("Failed to initialize data file: %v", err)
	}
}

func ensureDefaultTemplateFile() {
	if _, err := os.Stat(DefaultFile); err == nil {
		return
	} else if !os.IsNotExist(err) {
		log.Printf("Failed to check default template file: %v", err)
		return
	}

	if len(defaultJson) == 0 {
		log.Printf("Embedded default.json is empty, cannot initialize default template file")
		return
	}

	if err := os.WriteFile(DefaultFile, defaultJson, 0600); err != nil {
		log.Printf("Failed to initialize default template file: %v", err)
	}
}

func loadSecretKey() {
	if _, err := os.Stat(SecretFile); err == nil {
		// 存量实例的 secret.key 可能曾被 deploy 脚本 chmod -R 755 放大（H11），
		// 启动时收紧回 0600。
		_ = os.Chmod(SecretFile, 0600)
		keyHex, err := os.ReadFile(SecretFile)
		if err == nil {
			trimmed := strings.TrimSpace(string(keyHex))
			if trimmed != "" {
				SecretKey = []byte(trimmed)
				return
			}
		}
	}
	if len(SecretKey) == 0 {
		bytes := make([]byte, 32)
		if _, err := rand.Read(bytes); err != nil {
			log.Fatal(err)
		}
		keyHex := hex.EncodeToString(bytes)
		if err := os.WriteFile(SecretFile, []byte(keyHex), 0600); err != nil {
			log.Fatal(err)
		}
		SecretKey = []byte(keyHex)
	}
}

func GetSecretKeyString() string {
	return string(SecretKey)
}

var authUsernamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// GetUserAuthVersion returns the current credential generation for a user.
// Missing users are rejected so tokens cannot survive account deletion.
func GetUserAuthVersion(username string) (int64, bool) {
	if !authUsernamePattern.MatchString(username) {
		return 0, false
	}
	authMode := "single"
	if data, err := os.ReadFile(SystemConfigFile); err == nil {
		var system struct {
			AuthMode string `json:"authMode"`
		}
		if json.Unmarshal(data, &system) == nil && (system.AuthMode == "single" || system.AuthMode == "multi") {
			authMode = system.AuthMode
		}
	}
	userFile := filepath.Join(UsersDir, username+".json")
	if username == "admin" && authMode == "single" {
		userFile = filepath.Join(DataDir, "data.json")
	}
	data, err := os.ReadFile(userFile)
	if err != nil {
		return 0, false
	}
	var user struct {
		AuthVersion int64 `json:"authVersion"`
	}
	if err := json.Unmarshal(data, &user); err != nil {
		return 0, false
	}
	return user.AuthVersion, true
}

func ensureAdditionalDataFiles() {
	// Ensure amap_stats.json
	amapStatsFile := filepath.Join(DataDir, "amap_stats.json")
	if _, err := os.Stat(amapStatsFile); os.IsNotExist(err) {
		initialStats := map[string]interface{}{
			"total":    0,
			"today":    0,
			"lastDate": time.Now().Format("2006-01-02"),
		}
		if data, err := json.MarshalIndent(initialStats, "", "  "); err == nil {
			if err := os.WriteFile(amapStatsFile, data, 0600); err != nil {
				log.Printf("Failed to create amap_stats.json: %v", err)
			}
		}
	}

	// Ensure visitors.json
	visitorsFile := filepath.Join(DataDir, "visitors.json")
	if _, err := os.Stat(visitorsFile); os.IsNotExist(err) {
		initialVisitors := map[string]interface{}{
			"totalVisitors": 0,
			"todayVisitors": 0,
			"lastVisitDate": time.Now().Format("2006-01-02"),
		}
		if data, err := json.MarshalIndent(initialVisitors, "", "  "); err == nil {
			if err := os.WriteFile(visitorsFile, data, 0600); err != nil {
				log.Printf("Failed to create visitors.json: %v", err)
			}
		}
	}

	// Ensure custom_scripts.json
	customScriptsFile := filepath.Join(DataDir, "custom_scripts.json")
	if _, err := os.Stat(customScriptsFile); os.IsNotExist(err) {
		if err := os.WriteFile(customScriptsFile, []byte("{}"), 0600); err != nil {
			log.Printf("Failed to create custom_scripts.json: %v", err)
		}
	}

	// Ensure widget_cache.json
	widgetCacheFile := filepath.Join(DataDir, "widget_cache.json")
	if _, err := os.Stat(widgetCacheFile); os.IsNotExist(err) {
		if err := os.WriteFile(widgetCacheFile, []byte("{}"), 0600); err != nil {
			log.Printf("Failed to create widget_cache.json: %v", err)
		}
	}

	// Ensure asset_meta.json
	assetMetaFile := filepath.Join(DataDir, "asset_meta.json")
	if _, err := os.Stat(assetMetaFile); os.IsNotExist(err) {
		if err := os.WriteFile(assetMetaFile, []byte("{\"music\":{},\"backgrounds\":{},\"mobileBackgrounds\":{}}"), 0600); err != nil {
			log.Printf("Failed to create asset_meta.json: %v", err)
		}
	}
}
