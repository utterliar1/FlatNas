package handlers

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flatnasgo-backend/config"
	"flatnasgo-backend/models"
	"flatnasgo-backend/utils"
	"flatnasgo-backend/ws"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	socketio "github.com/googollee/go-socket.io"
)

var socketServer *socketio.Server

type getDataCacheEntry struct {
	dataMod    time.Time
	sysMod     time.Time
	sharedMod  time.Time
	response   map[string]interface{}
	accessTime time.Time
}

var getDataCache = map[string]getDataCacheEntry{}
var getDataCacheMu sync.RWMutex
var memoFileMu sync.Mutex

// saveDataMu 串行化「读-改-写」保存流程：SaveData 会先读既有文件做版本校验/字段合并，
// 再整体写回。并发保存（多标签页 / 自动保存与手动保存交叠）会让两个请求读到同一
// 旧版本，各自 +1 后互相覆盖，造成「版本乒乓」与数据丢失。用全局互斥锁保证
// 校验与写入的原子性（保存频率低，串行化代价可忽略）。
var saveDataMu sync.Mutex

// N4：请求体上限。现有 data.json 约 813KB，正常保存 16MB 足够宽裕；
// 导入允许更大的历史备份但仍有界 32MB。gzip 解压中间件的 100MB 上限
// 在此被进一步收紧（MaxBytesReader 作用于解压后的流）。
const (
	maxSaveDataBodyBytes = 16 << 20
	maxImportBodyBytes   = 32 << 20
	maxMemoBodyBytes     = 8 << 20
	maxWidgetBodyBytes   = 8 << 20
	maxSmallBodyBytes    = 64 << 10
)

// bindJSONLimited 给请求体套 MaxBytesReader 后再绑定 JSON。
func bindJSONLimited(c *gin.Context, v interface{}, maxBytes int64) error {
	if c.Request != nil && c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	}
	return c.ShouldBindJSON(v)
}

func isBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

var memoSaveIdempotencyCache = map[string]memoSaveIdempotencyEntry{}
var memoSaveIdempotencyMu sync.Mutex

const maxCacheEntries = 20

func getDataCacheEvictIfNeeded() {
	for len(getDataCache) > maxCacheEntries {
		oldestKey := ""
		oldestTime := time.Now()
		for k, v := range getDataCache {
			if v.accessTime.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.accessTime
			}
		}
		if oldestKey != "" {
			delete(getDataCache, oldestKey)
		}
	}
}

const memoSaveIdempotencyTTL = 10 * time.Minute

var (
	sysConfigCache    models.SystemConfig
	sysConfigCacheMu  sync.RWMutex
	sysConfigCacheMod time.Time
)

func getCachedSystemConfig() models.SystemConfig {
	info, err := os.Stat(config.SystemConfigFile)
	if err != nil {
		return loadSystemConfigFromDisk()
	}
	sysConfigCacheMu.RLock()
	if sysConfigCacheMod.Equal(info.ModTime()) {
		cached := sysConfigCache
		sysConfigCacheMu.RUnlock()
		return cached
	}
	sysConfigCacheMu.RUnlock()
	return loadSystemConfigFromDisk()
}

func loadSystemConfigFromDisk() models.SystemConfig {
	var cfg models.SystemConfig
	if err := utils.ReadJSON(config.SystemConfigFile, &cfg); err != nil {
		return cfg
	}
	info, err := os.Stat(config.SystemConfigFile)
	if err == nil {
		sysConfigCacheMu.Lock()
		sysConfigCache = cfg
		sysConfigCacheMod = info.ModTime()
		sysConfigCacheMu.Unlock()
	}
	return cfg
}

type MemoFileData struct {
	Content  string `json:"content"`
	ServerTS int64  `json:"server_ts"`
	Mode     string `json:"mode,omitempty"`
}

type SaveMemoPayload struct {
	Content         string  `json:"content"`
	ServerTS        *int64  `json:"server_ts"`
	Mode            *string `json:"mode"`
	ClientRequestID *string `json:"client_request_id,omitempty"`
}

type memoSaveIdempotencyEntry struct {
	Status    int
	Body      gin.H
	CreatedAt time.Time
}

func normalizeMemoRequestID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) > 128 {
		s = s[:128]
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == ':' || r == '.' {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func memoSaveIdempotencyGet(cacheKey string) (memoSaveIdempotencyEntry, bool) {
	if cacheKey == "" {
		return memoSaveIdempotencyEntry{}, false
	}
	now := time.Now()
	memoSaveIdempotencyMu.Lock()
	defer memoSaveIdempotencyMu.Unlock()
	for k, v := range memoSaveIdempotencyCache {
		if now.Sub(v.CreatedAt) > memoSaveIdempotencyTTL {
			delete(memoSaveIdempotencyCache, k)
		}
	}
	entry, ok := memoSaveIdempotencyCache[cacheKey]
	if !ok {
		return memoSaveIdempotencyEntry{}, false
	}
	return memoSaveIdempotencyEntry{
		Status:    entry.Status,
		Body:      cloneGinH(entry.Body),
		CreatedAt: entry.CreatedAt,
	}, true
}

func memoSaveIdempotencySet(cacheKey string, status int, body gin.H) {
	if cacheKey == "" {
		return
	}
	now := time.Now()
	memoSaveIdempotencyMu.Lock()
	defer memoSaveIdempotencyMu.Unlock()
	for k, v := range memoSaveIdempotencyCache {
		if now.Sub(v.CreatedAt) > memoSaveIdempotencyTTL {
			delete(memoSaveIdempotencyCache, k)
		}
	}
	memoSaveIdempotencyCache[cacheKey] = memoSaveIdempotencyEntry{
		Status:    status,
		Body:      cloneGinH(body),
		CreatedAt: now,
	}
}

func cloneGinH(src gin.H) gin.H {
	out := gin.H{}
	for k, v := range src {
		out[k] = v
	}
	return out
}

func normalizeVersion(v interface{}) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case int:
		return int64(t)
	case int64:
		return t
	case string:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return n
		}
	}
	return 0
}

func normalizeEmbeddedAssetString(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "data:image/") {
		return raw, false
	}
	path, _, err := cacheIconDataURLValue(trimmed)
	if err != nil {
		log.Printf("[data-normalize] failed to cache embedded image: code=%s", err.Code)
		return raw, false
	}
	return path, true
}

func normalizeEmbeddedAssetRefs(value interface{}) bool {
	changed := false
	switch v := value.(type) {
	case map[string]interface{}:
		for key, item := range v {
			switch typed := item.(type) {
			case string:
				if key != "icon" && key != "backgroundImage" {
					continue
				}
				if next, ok := normalizeEmbeddedAssetString(typed); ok {
					v[key] = next
					changed = true
				}
			case map[string]interface{}, []interface{}:
				if normalizeEmbeddedAssetRefs(typed) {
					changed = true
				}
			}
		}
	case []interface{}:
		for _, item := range v {
			switch typed := item.(type) {
			case map[string]interface{}, []interface{}:
				if normalizeEmbeddedAssetRefs(typed) {
					changed = true
				}
			}
		}
	}
	return changed
}

func SetSocketServer(server *socketio.Server) {
	socketServer = server
}

func latestModTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func buildGetDataETag(username, userFile string, isGuest bool, dataMod, sysMod, sharedMod time.Time, dataSize int64, accessUnlocked bool) string {
	payload := fmt.Sprintf(
		"%s|%s|%t|%d|%d|%d|%d|%t",
		username,
		userFile,
		isGuest,
		dataMod.UnixNano(),
		sysMod.UnixNano(),
		sharedMod.UnixNano(),
		dataSize,
		accessUnlocked,
	)
	sum := sha256.Sum256([]byte(payload))
	return fmt.Sprintf("\"%x\"", sum[:])
}

func normalizeETagToken(raw string) string {
	token := strings.TrimSpace(raw)
	token = strings.TrimPrefix(token, "W/")
	return token
}

func requestHasMatchingETag(c *gin.Context, etag string) bool {
	if etag == "" {
		return false
	}
	raw := strings.TrimSpace(c.GetHeader("If-None-Match"))
	if raw == "" {
		return false
	}
	if raw == "*" {
		return true
	}
	want := normalizeETagToken(etag)
	for _, candidate := range strings.Split(raw, ",") {
		if normalizeETagToken(candidate) == want {
			return true
		}
	}
	return false
}

func setGetDataCacheHeaders(c *gin.Context, etag string, dataMod, sysMod time.Time) {
	c.Header("Cache-Control", "private, no-cache, must-revalidate")
	c.Header("Vary", "Authorization")
	if etag != "" {
		c.Header("ETag", etag)
	}
	if latest := latestModTime(dataMod, sysMod); !latest.IsZero() {
		c.Header("Last-Modified", latest.UTC().Format(http.TimeFormat))
	}
}

func GetData(c *gin.Context) {
	start := time.Now()
	username := c.GetString("username")
	isGuest := false
	if username == "" {
		username = "admin"
		isGuest = true
	}
	// 防御性校验：JWT 中的用户名也须合法，杜绝历史遗留/伪造的非法用户名造成路径穿越
	if !isGuest && !validUsername(username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid username"})
		return
	}

	sysConfig := getCachedSystemConfig()
	sysInfo, sysStatErr := os.Stat(config.SystemConfigFile)
	sysMod := time.Time{}
	if sysStatErr == nil {
		sysMod = sysInfo.ModTime()
	}

	// 共享分组（多用户共同的书签分组）来自管理员数据文件，其修改时间同样参与缓存与 ETag 失效判断
	sharedMod := sharedGroupsModTime()

	// 访问码保护（隐藏分组）：解锁状态参与 ETag 与缓存键，避免锁定/解锁响应互相污染
	accessUnlocked := accessProtectionActive() && requestUnlocked(c)

	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}

	userStatStart := time.Now()
	userInfo, userStatErr := os.Stat(userFile)
	userStatMs := time.Since(userStatStart).Milliseconds()
	dataMod := time.Time{}
	dataSize := int64(0)
	if userStatErr == nil {
		dataMod = userInfo.ModTime()
		dataSize = userInfo.Size()
	}
	etag := ""
	if userStatErr == nil {
		etag = buildGetDataETag(username, userFile, isGuest, dataMod, sysMod, sharedMod, dataSize, accessUnlocked)
	}
	setGetDataCacheHeaders(c, etag, dataMod, sysMod)
	if requestHasMatchingETag(c, etag) {
		c.Status(http.StatusNotModified)
		return
	}

	cacheKey := userFile
	if isGuest {
		cacheKey += "|guest"
	} else {
		cacheKey += "|auth"
	}
	if accessUnlocked {
		cacheKey += "|unlocked"
	}
	if userStatErr == nil && !sysMod.IsZero() {
		getDataCacheMu.RLock()
		entry, ok := getDataCache[cacheKey]
		getDataCacheMu.RUnlock()
		if ok && entry.dataMod.Equal(dataMod) && entry.sysMod.Equal(sysMod) && entry.sharedMod.Equal(sharedMod) {
			getDataCacheMu.Lock()
			entry.accessTime = time.Now()
			getDataCache[cacheKey] = entry
			getDataCacheMu.Unlock()
			totalMs := time.Since(start).Milliseconds()
			log.Printf("GetData cache hit user=%s guest=%v userStatMs=%d totalMs=%d", username, isGuest, userStatMs, totalMs)
			c.JSON(http.StatusOK, entry.response)
			return
		}
	}

	// Use map[string]interface{} to preserve all fields
	var userData map[string]interface{}
	userReadStart := time.Now()
	if err := utils.ReadJSON(userFile, &userData); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "User data not found"})
		return
	}
	userReadMs := time.Since(userReadStart).Milliseconds()
	// 访客请求不触发写盘：normalize 会把内嵌 data: 图片写入 icon-cache 并
	// 回写用户文件，未授权请求不应能驱动写盘（H7）；访客直接拿到原样引用。
	if !isGuest && normalizeEmbeddedAssetRefs(userData) {
		if err := utils.WriteJSON(userFile, userData); err != nil {
			log.Printf("GetData normalize write failed user=%s file=%s err=%v", username, userFile, err)
		} else {
			if refreshedInfo, statErr := os.Stat(userFile); statErr == nil {
				dataMod = refreshedInfo.ModTime()
				dataSize = refreshedInfo.Size()
				etag = buildGetDataETag(username, userFile, isGuest, dataMod, sysMod, sharedMod, dataSize, accessUnlocked)
				setGetDataCacheHeaders(c, etag, dataMod, sysMod)
			}
		}
	}

	// Remove password from response
	delete(userData, "password")

	filterStart := time.Now()
	if isGuest {
		// H9：访客响应改白名单构造（见 buildGuestDataView），不再是
		// 「全量下发后删几个敏感键」的黑名单——appConfig 的
		// customJs/customCss/密钥、rssFeeds、authVersion 等默认不下发。
		userData = buildGuestDataView(userData, accessUnlocked)
	}
	filterMs := time.Since(filterStart).Milliseconds()

	// Inject system config（脱敏：绝不包含访问码本身，仅暴露 hasAccessCode /
	// accessUnlockTTL / accessUnlocked——后者依据请求 Cookie 实时判定）
	userData["systemConfig"] = sanitizedSystemConfig(c, sysConfig)
	// Single-user mode must always present as admin, even if old data files carry stale usernames.
	if sysConfig.AuthMode == "single" && username == "admin" {
		userData["username"] = "admin"
	} else if _, ok := userData["username"]; !ok {
		// Inject username if missing (for consistency)
		userData["username"] = username
	}
	if _, ok := userData["version"]; !ok {
		userData["version"] = int64(0)
	}

	// 注入共享分组（多用户共同的书签分组）：仅对「非管理员且已登录」的请求注入，
	// 作为独立顶层键 sharedGroups，前端只读渲染，绝不写入用户自己的数据文件。
	if sharedGroupsInjectedFor(username, isGuest) {
		userData["sharedGroups"] = sanitizeSharedGroups(loadSharedGroups())
	} else {
		delete(userData, "sharedGroups")
	}

	// 访问码保护：未解锁时整体剔除 protected 分组（对所有人生效，含访客与管理员），
	// 数据不下发而非仅前端隐藏。⚠️ 必须在 sharedGroups 注入「之后」执行：注入会
	// 用 loadSharedGroups() 整体覆盖 sharedGroups，若过滤发生在前，则「共享 + 隐藏」
	// 的分组会被注入重新带回，造成保护绕过。同时必须发生在写缓存之前。
	if accessProtectionActive() && !accessUnlocked {
		if groups, ok := userData["groups"].([]interface{}); ok {
			userData["groups"] = filterProtectedGroups(groups)
		}
		if sgs, ok := userData["sharedGroups"].([]interface{}); ok {
			userData["sharedGroups"] = filterProtectedGroups(sgs)
		}
	}

	// Align memo widget data with memo files to avoid rollback on full refresh
	// 访客跳过：备忘正文已在白名单构造时清空，这里对齐会把真实备忘重新填回。
	if widgets, ok := userData["widgets"].([]interface{}); ok && !isGuest {
		for _, w := range widgets {
			widgetMap, ok := w.(map[string]interface{})
			if !ok {
				continue
			}
			wType, _ := widgetMap["type"].(string)
			if wType != "memo" {
				continue
			}
			widgetID, _ := widgetMap["id"].(string)
			if widgetID == "" {
				continue
			}
			memoFileMu.Lock()
			data, err := ensureMemoFile(userFile, username, widgetID, widgetMap["data"], userData)
			memoFileMu.Unlock()
			if err != nil {
				continue
			}
			widgetMap["data"] = data
		}
	}

	if userStatErr == nil && !sysMod.IsZero() {
		getDataCacheMu.Lock()
		getDataCacheEvictIfNeeded()
		getDataCache[cacheKey] = getDataCacheEntry{
			dataMod:    dataMod,
			sysMod:     sysMod,
			sharedMod:  sharedMod,
			response:   userData,
			accessTime: time.Now(),
		}
		getDataCacheMu.Unlock()
	}
	totalMs := time.Since(start).Milliseconds()
	log.Printf("GetData cache miss user=%s guest=%v userStatMs=%d userReadMs=%d filterMs=%d totalMs=%d", username, isGuest, userStatMs, userReadMs, filterMs, totalMs)

	c.JSON(http.StatusOK, userData)
}

// GetVersion 返回当前用户数据的版本号，用于前端激活时轻量检查是否需同步
func GetVersion(c *gin.Context) {
	username := c.GetString("username")
	if username == "" {
		username = "admin"
	}
	sysConfig := getCachedSystemConfig()
	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}

	// 先查缓存
	getDataCacheMu.RLock()
	entry, ok := getDataCache[userFile+"|auth"]
	getDataCacheMu.RUnlock()
	if ok {
		if v, exists := entry.response["version"]; exists {
			c.JSON(http.StatusOK, gin.H{"version": normalizeVersion(v)})
			return
		}
	}

	// 缓存未命中才读文件
	var userData map[string]interface{}
	if err := utils.ReadJSON(userFile, &userData); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "User data not found"})
		return
	}
	v := normalizeVersion(userData["version"])
	c.JSON(http.StatusOK, gin.H{"version": v})
}

func GetWidget(c *gin.Context) {
	username := c.GetString("username")
	isGuest := false
	if username == "" {
		username = "admin"
		isGuest = true
	}

	sysConfig := getCachedSystemConfig()

	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}

	var userData map[string]interface{}
	if err := utils.ReadJSON(userFile, &userData); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "User data not found"})
		return
	}

	widgets, ok := userData["widgets"].([]interface{})
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "Widgets not found"})
		return
	}

	id := c.Param("id")
	for _, w := range widgets {
		if widgetMap, ok := w.(map[string]interface{}); ok {
			if wId, ok := widgetMap["id"].(string); ok && wId == id {
				// 访客仅可取公开组件，避免未认证枚举私有组件数据
				if isGuest {
					if isPublic, _ := widgetMap["isPublic"].(bool); !isPublic {
						continue
					}
				}
				data, _ := widgetMap["data"]
				if isGuest {
					// 与 /api/data 访客视图一致地脱敏（密钥/备忘/脚本内容不下发）
					data = sanitizeWidgetForGuest(widgetMap)["data"]
				}
				c.JSON(http.StatusOK, gin.H{"success": true, "data": data})
				return
			}
		}
	}

	c.JSON(http.StatusNotFound, gin.H{"error": "Widget not found"})
}

// GetWidgetsBatch 批量查询 widget（POST /api/widgets/batch）
func GetWidgetsBatch(c *gin.Context) {
	username := c.GetString("username")
	if username == "" {
		username = "admin"
	}

	sysConfig := getCachedSystemConfig()
	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}

	var userData map[string]interface{}
	if err := utils.ReadJSON(userFile, &userData); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "User data not found"})
		return
	}

	var req struct {
		IDs []string `json:"ids"`
	}
	if err := bindJSONLimited(c, &req, 1<<20); err != nil || len(req.IDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ids required"})
		return
	}

	widgets, ok := userData["widgets"].([]interface{})
	if !ok {
		c.JSON(http.StatusOK, gin.H{"success": true, "widgets": []interface{}{}})
		return
	}

	idSet := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		idSet[id] = true
	}

	result := make([]interface{}, 0)
	for _, w := range widgets {
		if wm, ok := w.(map[string]interface{}); ok {
			if wId, ok := wm["id"].(string); ok && idSet[wId] {
				result = append(result, w)
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "widgets": result})
}

func sanitizeMemoID(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	s := strings.Trim(b.String(), "_")
	if s == "" {
		return "memo"
	}
	return s
}

// memoFilePath N1：memo 文件名改无歧义编码——用户名长度前缀 +
// widgetID 的 SHA-256 前缀。旧命名 memo_<清洗用户>_<清洗widget>.json
// 存在 admin/admin_ 碰撞与 a+b_c / a_b+c 歧义；旧文件在首次访问时迁移。
func memoFilePath(username, widgetID string) string {
	sum := sha256.Sum256([]byte(widgetID))
	return filepath.Join(config.DataDir,
		"memo_"+encodedUserComponent(username)+"_"+fmt.Sprintf("%x", sum[:12])+".json")
}

func legacyMemoFilePath(username, widgetID string) string {
	safeUser := sanitizeMemoID(username)
	safeWidget := sanitizeMemoID(widgetID)
	return filepath.Join(config.DataDir, "memo_"+safeUser+"_"+safeWidget+".json")
}

func extractMemoContentFromWidgetData(data interface{}) string {
	if text, ok := data.(string); ok {
		return text
	}
	obj, ok := data.(map[string]interface{})
	if !ok {
		return ""
	}
	if content, ok := obj["content"].(string); ok {
		return content
	}
	if rich, ok := obj["rich"].(string); ok {
		return rich
	}
	if simple, ok := obj["simple"].(string); ok {
		return simple
	}
	return ""
}

func loadMemoFallbackContent(userFile, widgetID string) string {
	var userData map[string]interface{}
	if err := utils.ReadJSON(userFile, &userData); err != nil {
		return ""
	}
	return extractMemoFromUserData(userData, widgetID)
}

// extractMemoFromUserData 从已解析的 data.json 中查找 memo 内容，避免对每个 memo 重复读盘解析整份配置。
func extractMemoFromUserData(userData map[string]interface{}, widgetID string) string {
	if userData == nil || widgetID == "" {
		return ""
	}
	widgets, ok := userData["widgets"].([]interface{})
	if !ok {
		return ""
	}
	for _, w := range widgets {
		widgetMap, ok := w.(map[string]interface{})
		if !ok {
			continue
		}
		wID, ok := widgetMap["id"].(string)
		if !ok || wID != widgetID {
			continue
		}
		return extractMemoContentFromWidgetData(widgetMap["data"])
	}
	return ""
}

func ensureMemoFile(userFile, username, widgetID string, preloadedData interface{}, userData map[string]interface{}) (MemoFileData, error) {
	memoFile := memoFilePath(username, widgetID)
	if legacyMigrationSafe(username) {
		migrateLegacyFile(legacyMemoFilePath(username, widgetID), memoFile)
	}
	var data MemoFileData
	if err := utils.ReadJSON(memoFile, &data); err == nil {
		if data.Mode != "simple" && data.Mode != "rich" {
			if strings.Contains(data.Content, "<") && strings.Contains(data.Content, ">") {
				data.Mode = "rich"
			} else {
				data.Mode = "simple"
			}
		}
		return data, nil
	}
	if _, err := os.Stat(memoFile); err == nil {
		return data, nil
	} else if !os.IsNotExist(err) {
		return data, err
	}
	content := ""
	if preloadedData != nil {
		content = extractMemoContentFromWidgetData(preloadedData)
	}
	if content == "" && userData != nil {
		content = extractMemoFromUserData(userData, widgetID)
	}
	if content == "" {
		content = loadMemoFallbackContent(userFile, widgetID)
	}
	serverTS := int64(0)
	if content != "" {
		serverTS = time.Now().UnixMilli()
	}
	initial := MemoFileData{
		Content:  content,
		ServerTS: serverTS,
		Mode: func() string {
			if strings.Contains(content, "<") && strings.Contains(content, ">") {
				return "rich"
			}
			return "simple"
		}(),
	}
	if err := utils.WriteJSON(memoFile, initial); err != nil {
		return MemoFileData{}, err
	}
	return initial, nil
}

func GetMemo(c *gin.Context) {
	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	widgetID := c.Param("id")
	if widgetID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Widget ID is required"})
		return
	}

	sysConfig := getCachedSystemConfig()
	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}
	memoFileMu.Lock()
	defer memoFileMu.Unlock()
	data, err := ensureMemoFile(userFile, username, widgetID, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read memo"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": data})
}

func SaveMemo(c *gin.Context) {
	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	widgetID := c.Param("id")
	if widgetID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Widget ID is required"})
		return
	}

	var payload SaveMemoPayload
	if err := bindJSONLimited(c, &payload, maxMemoBodyBytes); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON"})
		return
	}

	requestID := normalizeMemoRequestID(c.GetHeader("X-Idempotency-Key"))
	if requestID == "" && payload.ClientRequestID != nil {
		requestID = normalizeMemoRequestID(*payload.ClientRequestID)
	}
	idempotencyKey := ""
	if requestID != "" {
		idempotencyKey = username + "|" + widgetID + "|" + requestID
		if cached, ok := memoSaveIdempotencyGet(idempotencyKey); ok {
			c.JSON(cached.Status, cached.Body)
			return
		}
	}

	if payload.ServerTS == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "server_ts is required"})
		return
	}
	if payload.Mode != nil && *payload.Mode != "simple" && *payload.Mode != "rich" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "mode must be simple or rich"})
		return
	}

	sysConfig := getCachedSystemConfig()
	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}
	memoFileMu.Lock()
	defer memoFileMu.Unlock()

	current, err := ensureMemoFile(userFile, username, widgetID, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read memo"})
		return
	}
	if *payload.ServerTS != current.ServerTS {
		body := gin.H{
			"error": "Version conflict",
			"data":  current,
		}
		memoSaveIdempotencySet(idempotencyKey, http.StatusConflict, body)
		c.JSON(http.StatusConflict, body)
		return
	}

	nextTS := time.Now().UnixMilli()
	if nextTS <= current.ServerTS {
		nextTS = current.ServerTS + 1
	}
	nextMode := current.Mode
	if payload.Mode != nil {
		nextMode = *payload.Mode
	}
	if nextMode != "simple" && nextMode != "rich" {
		if strings.Contains(payload.Content, "<") && strings.Contains(payload.Content, ">") {
			nextMode = "rich"
		} else {
			nextMode = "simple"
		}
	}
	next := MemoFileData{
		Content:  payload.Content,
		ServerTS: nextTS,
		Mode:     nextMode,
	}
	if err := utils.WriteJSON(memoFilePath(username, widgetID), next); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save memo"})
		return
	}

	if socketServer != nil {
		socketServer.BroadcastToRoom("/", SocketUserRoom(username), "memo:updated", map[string]interface{}{
			"widgetId": widgetID,
			"content":  next,
			"username": username,
		})
	}
	if b := ws.GetBroadcaster(); b != nil {
		ws.BroadcastMemoUpdated(b.Manager, username, widgetID, next)
	}

	body := gin.H{"success": true, "data": next}
	memoSaveIdempotencySet(idempotencyKey, http.StatusOK, body)
	c.JSON(http.StatusOK, body)
}

// computeWidgetDiff 比对新旧 widgets，返回变化的 ID、删除的 ID 和结构是否变化
func computeWidgetDiff(oldData, newData map[string]interface{}) (changed []string, deleted []string, structureChanged bool) {
	extractWidgets := func(data map[string]interface{}) map[string]interface{} {
		result := make(map[string]interface{})
		if ws, ok := data["widgets"].([]interface{}); ok {
			for _, w := range ws {
				if wm, ok := w.(map[string]interface{}); ok {
					if id, ok := wm["id"].(string); ok {
						result[id] = w
					}
				}
			}
		}
		return result
	}

	oldWidgets := extractWidgets(oldData)
	newWidgets := extractWidgets(newData)

	// 找出变化和新增的 widget
	for id, nw := range newWidgets {
		ow, exists := oldWidgets[id]
		if !exists {
			changed = append(changed, id)
			continue
		}
		oldJSON, _ := json.Marshal(ow)
		newJSON, _ := json.Marshal(nw)
		if string(oldJSON) != string(newJSON) {
			changed = append(changed, id)
		}
	}

	// 找出删除的 widget
	for id := range oldWidgets {
		if _, exists := newWidgets[id]; !exists {
			deleted = append(deleted, id)
		}
	}

	// 结构变化：groups 变化 或 widget ID 集合变化（有新增或删除）
	oldGroupsJSON, _ := json.Marshal(oldData["groups"])
	newGroupsJSON, _ := json.Marshal(newData["groups"])
	structureChanged = string(oldGroupsJSON) != string(newGroupsJSON) || len(deleted) > 0 ||
		len(newWidgets) != len(oldWidgets)

	return changed, deleted, structureChanged
}

func SaveData(c *gin.Context) { saveData(c, false) }

// saveData 是 SaveData/ImportData 共用实现。importMode=true 时为用户显式
// 导入覆盖：不要求 version、不做三方合并、不接受 payload 里的 password
// （导入永不改密），请求体上限放宽到 32MB。
func saveData(c *gin.Context, importMode bool) {
	start := time.Now() // 记录开始时间，监控慢请求
	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	if !validUsername(username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid username"})
		return
	}

	// 1. Bind to map to capture EVERYTHING sent by frontend
	bodyLimit := int64(maxSaveDataBodyBytes)
	if importMode {
		bodyLimit = maxImportBodyBytes
	}
	var payload map[string]interface{}
	if err := bindJSONLimited(c, &payload, bodyLimit); err != nil {
		log.Printf("SaveData 解析 JSON 失败 user=%s err=%v elapsed=%dms", username, err, time.Since(start).Milliseconds())
		if isBodyTooLarge(err) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Request body too large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON"})
		return
	}
	if payload == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON"})
		return
	}

	sysConfig := getCachedSystemConfig()

	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}

	// 串行化整个读-改-写流程（详见 saveDataMu 注释）
	saveDataMu.Lock()
	defer saveDataMu.Unlock()

	// 2. Read existing data to map to preserve EVERYTHING in file
	// N4：既有文件损坏/不可读（非 NotExist）时拒绝保存，绝不以空 existing
	// 覆盖——旧逻辑会抹掉全部配置且 password 缺失回落默认口令。
	// 文件缺失同样拒绝：登录态用户的文件本应存在，缺失属异常状态，
	// 在此新建无 password 文件只会制造回落/锁死面。
	var existingData map[string]interface{}
	if err := utils.ReadJSON(userFile, &existingData); err != nil {
		log.Printf("SaveData 拒绝保存：既有用户文件不可读 user=%s err=%v", username, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Existing user data is corrupted or missing; refusing to overwrite"})
		return
	}
	if existingData == nil {
		existingData = make(map[string]interface{})
	}
	existingVersion := normalizeVersion(existingData["version"])
	clientVersion := int64(0)
	hasClientVersion := false
	if v, ok := payload["version"]; ok {
		clientVersion = normalizeVersion(v)
		hasClientVersion = true
	}

	// 三方合并模式：前端携带 base 基线时，不再以「版本号不一致」直接 409，
	// 而是基于 base(上次同步基线) / local(本次提交) / server(服务端最新) 逐字段合并，
	// 从根上消除多端「整份文档全量覆盖」造成的互相清空。
	// N4：普通保存 version 必填，省略即拒绝，杜绝绕乐观锁整表覆盖。
	// 前端全部保存路径（save.ts 主保存/冲突重试/离线队列、sync.ts）均带
	// version；导入是显式覆盖动作，豁免 version 要求（见 saveData 注释）。
	if !importMode && !hasClientVersion {
		c.JSON(http.StatusBadRequest, gin.H{"error": "version is required", "currentVersion": existingVersion})
		return
	}

	var baseDoc map[string]interface{}
	mergeMode := false
	if raw, ok := payload["base"]; ok && !importMode {
		if bm, ok := raw.(map[string]interface{}); ok {
			baseDoc = bm
			mergeMode = true
		}
	}

	if !importMode && hasClientVersion && clientVersion != existingVersion && !mergeMode {
		c.JSON(http.StatusConflict, gin.H{"error": "Version conflict", "currentVersion": existingVersion})
		return
	}
	newVersion := existingVersion + 1
	payload["version"] = newVersion

	// 3. Handle Password Hashing
	// 导入永不改密：payload 里的 password 一律丢弃、保留现有。
	if importMode {
		delete(payload, "password")
	}
	// Check if payload has a password string
	if pwd, ok := payload["password"].(string); ok && pwd != "" {
		if msg := validateNewPassword(pwd); msg != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": msg})
			return
		}
		// Hash new password
		hashed, err := utils.HashPassword(pwd)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to hash password"})
			return
		}
		payload["password"] = hashed
		payload["authVersion"] = normalizeVersion(existingData["authVersion"]) + 1
	} else {
		// N4：payload 无 password（或为空/非字符串）时保留现有 password，
		// 绝不写出无 password 文件导致登录回落默认口令。
		if existingPwd, ok := existingData["password"]; ok {
			payload["password"] = existingPwd
		} else {
			delete(payload, "password")
		}
		// authVersion 只由改密路径递增，payload 里写什么都不采信，
		// 防止回滚 authVersion 复活已吊销的旧 JWT。
		if existingAV, ok := existingData["authVersion"]; ok {
			payload["authVersion"] = existingAV
		} else {
			delete(payload, "authVersion")
		}
	}

	// 4. Merge other fields?
	// Actually, payload contains the full state of groups, widgets, appConfig etc.
	// So we can just use payload as the new state, but we should preserve top-level keys
	// that might be missing in payload but present in existingData (if any).
	// Frontend sends: groups, widgets, appConfig, rssFeeds, rssCategories.
	// If there are other top-level keys in existingData (like "created_at"?), we might want to keep them.
	for k, v := range existingData {
		if _, exists := payload[k]; !exists {
			payload[k] = v
		}
	}

	// 三方合并：以 base 为基线，逐字段协调 local(payload) 与 server(existingData)。
	// 放在「补齐缺失顶层键」之后，使合并阶段的显式删除（双方都删）不会被上一循环复活。
	var mergeConflicts []Conflict
	needsResync := false
	if mergeMode {
		localDoc := map[string]interface{}{}
		serverDoc := map[string]interface{}{}
		for _, k := range mergeableKeys {
			if v, ok := payload[k]; ok {
				localDoc[k] = v
			}
			if v, ok := existingData[k]; ok {
				serverDoc[k] = v
			}
		}
		merged, cfs := mergeDocument(baseDoc, localDoc, serverDoc)
		for _, k := range mergeableKeys {
			if v, ok := merged[k]; ok {
				payload[k] = v
			} else {
				delete(payload, k)
			}
		}
		mergeConflicts = cfs

		// 判断合并是否引入了本端之外的改动，需要前端回拉以收敛视图。
		// 锁定态下服务端独有（本端不可见）的 protected 分组不算「变化」，需先剔除再比对，
		// 否则每次保存都会误触发一次回拉。
		mergedSnap := comparableSnapshot(merged)
		localSnap := comparableSnapshot(localDoc)
		if accessProtectionActive() && !requestUnlocked(c) {
			if g, ok := mergedSnap["groups"].([]interface{}); ok {
				mergedSnap["groups"] = filterProtectedGroups(g)
			}
		}
		needsResync = !jsonEqual(mergedSnap, localSnap)
	}
	delete(payload, "base")

	// Clean up legacy "items" field if "groups" is present in payload
	// This prevents the issue where deleting all groups causes legacy items to reappear as a "Default Group"
	if _, hasGroups := payload["groups"]; hasGroups {
		delete(payload, "items")
	}

	// 共享分组是由管理员数据派生的只读视图，不属于任何用户可持久化的字段，
	// 显式剔除以免被误写入用户自己的数据文件。
	delete(payload, "sharedGroups")

	// 访问码保护：未解锁时前端看不到 protected 分组，其提交的 groups 必然缺少这些组。
	// 从既有文件按「原始位置」补回，避免锁定状态下的一次普通保存把隐藏分组静默删除、
	// 或将其顺序漂移到末尾。以 payload 顺序为主干，双指针沿既有文件顺序推进，
	// 在每个缺失 protected 分组原先所在的位置插回。
	if accessProtectionActive() && !requestUnlocked(c) {
		if _, hasGroups := payload["groups"]; hasGroups {
			if existingGroups, ok := existingData["groups"].([]interface{}); ok {
				payloadGroups, _ := payload["groups"].([]interface{})
				present := make(map[string]bool, len(payloadGroups))
				for _, g := range payloadGroups {
					if gm, ok := g.(map[string]interface{}); ok {
						if id, _ := gm["id"].(string); id != "" {
							present[id] = true
						}
					}
				}
				idOf := func(g interface{}) string {
					if gm, ok := g.(map[string]interface{}); ok {
						id, _ := gm["id"].(string)
						return id
					}
					return ""
				}
				rebuilt := make([]interface{}, 0, len(existingGroups)+len(payloadGroups))
				ei := 0
				for _, g := range payloadGroups {
					pid := idOf(g)
					// 沿既有文件推进到当前 payload 分组的位置，途中把缺失的 protected 原位插回
					for ei < len(existingGroups) {
						egm, ok := existingGroups[ei].(map[string]interface{})
						if !ok {
							ei++
							continue
						}
						eid, _ := egm["id"].(string)
						if eid == pid && pid != "" {
							break
						}
						if p, _ := egm["protected"].(bool); p && eid != "" && !present[eid] {
							rebuilt = append(rebuilt, egm)
						}
						ei++
					}
					rebuilt = append(rebuilt, g)
				}
				// 既有文件尾部剩余的缺失 protected 分组同样补回
				for ; ei < len(existingGroups); ei++ {
					egm, ok := existingGroups[ei].(map[string]interface{})
					if !ok {
						continue
					}
					if p, _ := egm["protected"].(bool); p {
						if eid, _ := egm["id"].(string); eid != "" && !present[eid] {
							rebuilt = append(rebuilt, egm)
						}
					}
				}
				payload["groups"] = rebuilt
			}
		}
	}

	// groupOrder 是用户个人对分组（含只读共享分组）展示顺序的偏好，
	// 只允许保存为字符串 id 列表（上限 500 条）；类型非法时直接丢弃。
	// 旧文件里已有的 groupOrder 在前端未提交该键时会按原样保留。
	if raw, exists := payload["groupOrder"]; exists {
		if list, ok := raw.([]interface{}); ok {
			cleaned := make([]interface{}, 0, len(list))
			for _, v := range list {
				if s, ok := v.(string); ok && s != "" && len(cleaned) < 500 {
					cleaned = append(cleaned, s)
				}
			}
			payload["groupOrder"] = cleaned
		} else if old, ok := existingData["groupOrder"]; ok {
			// 类型非法时回退为文件中的既有偏好，避免一次脏提交丢失用户的排序设置。
			payload["groupOrder"] = old
		} else {
			delete(payload, "groupOrder")
		}
	}

	// username 恒为当前登录用户，payload/导入文件里的 username 不采信，
	// 避免陈旧或伪造的 username 写回数据文件。
	payload["username"] = username
	normalizeEmbeddedAssetRefs(payload)

	if err := utils.WriteJSON(userFile, payload); err != nil {
		log.Printf("SaveData 写入文件失败 user=%s file=%s err=%v elapsed=%dms", username, userFile, err, time.Since(start).Milliseconds())
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save data"})
		return
	}

	// Trigger weather poll for new cities
	oldCities := GetCitiesFromPayload(existingData)
	newCities := GetCitiesFromPayload(payload)
	sharedWeatherPoller.TriggerPollForNewCities(oldCities, newCities)

	elapsed := time.Since(start).Milliseconds()
	// 慢请求告警（超过 5 秒）
	if elapsed > 5000 {
		log.Printf("SaveData 慢请求告警 user=%s elapsed=%dms version=%d", username, elapsed, newVersion)
	} else {
		log.Printf("SaveData 成功 user=%s elapsed=%dms version=%d", username, elapsed, newVersion)
	}

	if socketServer != nil {
		socketServer.BroadcastToRoom("/", SocketUserRoom(username), "data-updated", map[string]interface{}{
			"username": username,
			"version":  newVersion,
		})
	}
	if b := ws.GetBroadcaster(); b != nil {
		changedWidgets, deletedWidgets, structureChanged := computeWidgetDiff(existingData, payload)
		ws.BroadcastDataUpdated(b.Manager, username, newVersion, changedWidgets, deletedWidgets, structureChanged)
		// 管理员保存时若共享分组发生变化，向全体在线用户广播，促使其重新拉取只读副本。
		if username == "admin" && sharedGroupsSignature(existingData) != sharedGroupsSignature(payload) {
			b.BroadcastSharedGroupsUpdated()
		}
	}

	resp := gin.H{"success": true, "version": newVersion}
	if mergeMode {
		resp["conflicts"] = mergeConflicts
		resp["resync"] = needsResync
	}
	c.JSON(http.StatusOK, resp)
}

// ImportData handles importing JSON configuration（显式覆盖语义，见 saveData）。
func ImportData(c *gin.Context) {
	saveData(c, true)
}

func SaveDefault(c *gin.Context) {
	username := c.GetString("username")
	// 保存全局默认模板会影响所有新用户，必须为管理员
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	if username != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}

	sysConfig := getCachedSystemConfig()

	// Identify current user's file
	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}

	// Read current data
	var userData map[string]interface{}
	if err := utils.ReadJSON(userFile, &userData); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "User data not found"})
		return
	}

	// H5：默认模板白名单脱敏（见 buildDefaultTemplate）——密钥、
	// customJs/customCss、protected/shared 分组、authVersion 等不进模板，
	// 否则每个新注册用户都会复制到管理员的和风私钥/高德 key 与隐藏分组。
	template := buildDefaultTemplate(userData)

	// Save to default.json
	if err := utils.WriteJSON(config.DefaultFile, template); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save default template"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

func ResetData(c *gin.Context) {
	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	// Load default data
	var rawDefault map[string]interface{}
	if err := utils.ReadJSON(config.DefaultFile, &rawDefault); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Default template not found"})
		return
	}
	// H5：存量模板可能仍含管理员密钥/protected 分组，重置前先脱敏，
	// 否则普通用户点「重置」即可把管理员密钥复制进自己账号。
	defaultData := buildDefaultTemplate(rawDefault)

	// Determine user file
	sysConfig := getCachedSystemConfig()

	userFile := filepath.Join(config.UsersDir, username+".json")
	if username == "admin" && sysConfig.AuthMode == "single" {
		userFile = filepath.Join(config.DataDir, "data.json")
	}

	// Read current data to preserve password/username
	// N4：当前文件损坏/缺失时拒绝重置，绝不写出无 password 的文件。
	var currentData map[string]interface{}
	if err := utils.ReadJSON(userFile, &currentData); err != nil {
		log.Printf("ResetData 拒绝重置：当前用户文件不可读 user=%s err=%v", username, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Current user data is corrupted or missing; refusing to reset"})
		return
	}

	// Merge: Use default data, but keep current password and username
	if currentData != nil {
		if pwd, ok := currentData["password"]; ok {
			defaultData["password"] = pwd
		}
		// 保留当前 authVersion，避免重置后改密吊销过的旧 JWT 复活
		if av, ok := currentData["authVersion"]; ok {
			defaultData["authVersion"] = av
		}
		if sysConfig.AuthMode == "single" && username == "admin" {
			defaultData["username"] = "admin"
		} else if usr, ok := currentData["username"]; ok {
			defaultData["username"] = usr
		}
	} else {
		// If current data is missing, ensure username is set
		if sysConfig.AuthMode == "single" && username == "admin" {
			defaultData["username"] = "admin"
		} else {
			defaultData["username"] = username
		}
		// Password might be missing if it was empty
	}
	// 版本号单调递增，避免重置后 version 回退使乐观锁失效。
	defaultData["version"] = normalizeVersion(currentData["version"]) + 1

	if err := utils.WriteJSON(userFile, defaultData); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to reset data"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

func GetSystemConfig(c *gin.Context) {
	sysConfig := getCachedSystemConfig()
	// 访问码属敏感信息，对外只暴露「是否已设置」，绝不回传访问码本身
	c.JSON(http.StatusOK, sanitizedSystemConfig(c, sysConfig))
}

func UpdateSystemConfig(c *gin.Context) {
	username := c.GetString("username")
	if username != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "Forbidden"})
		return
	}

	var payload map[string]interface{}
	if err := bindJSONLimited(c, &payload, maxSmallBodyBytes); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON"})
		return
	}

	sysConfig := getCachedSystemConfig()
	oldAuthMode := sysConfig.AuthMode

	if v, ok := payload["authMode"].(string); ok {
		if v != "single" && v != "multi" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid authMode"})
			return
		}
		sysConfig.AuthMode = v
	}

	// 全局访问码（隐藏分组保护）：仅管理员可设置/修改/清除（提交空字符串即清除）
	if raw, exists := payload["accessCode"]; exists {
		v, ok := raw.(string)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "accessCode must be a string"})
			return
		}
		v = strings.TrimSpace(v)
		if len(v) > 128 {
			v = v[:128]
		}
		sysConfig.AccessCode = v
	}

	// 解锁有效期（小时）：0 = 会话内有效；非法类型或越界值一律返回 400，避免静默忽略
	// 导致管理员误以为设置已生效。
	if raw, exists := payload["accessUnlockTTL"]; exists {
		f, ok := raw.(float64)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "accessUnlockTTL must be a number"})
			return
		}
		if f < 0 || f > 8760 || f != float64(int(f)) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "accessUnlockTTL must be an integer in [0, 8760]"})
			return
		}
		sysConfig.AccessUnlockTTL = int(f)
	}

	// 是否开放自助注册：缺省关闭，仅管理员可改；非法类型返回 400 避免静默忽略。
	if raw, exists := payload["allowRegister"]; exists {
		v, ok := raw.(bool)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "allowRegister must be a boolean"})
			return
		}
		sysConfig.AllowRegister = v
	}

	if sysConfig.AuthMode != oldAuthMode {
		if err := migrateAuthModeData(oldAuthMode, sysConfig.AuthMode); err != nil {
			log.Printf("UpdateSystemConfig: data migration failed: %v", err)
		}
	}

	if err := utils.WriteJSON(config.SystemConfigFile, sysConfig); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update system config"})
		return
	}

	c.JSON(http.StatusOK, sanitizedSystemConfig(c, sysConfig))
}

func migrateAuthModeData(from, to string) error {
	dataFile := filepath.Join(config.DataDir, "data.json")
	adminUserFile := filepath.Join(config.UsersDir, "admin.json")

	if from == "single" && to == "multi" {
		if _, err := os.Stat(dataFile); err != nil {
			return nil
		}
		if _, err := os.Stat(adminUserFile); err == nil {
			return nil
		}
		src, err := os.ReadFile(dataFile)
		if err != nil {
			return err
		}
		return utils.AtomicWriteFile(adminUserFile, src)
	}

	if from == "multi" && to == "single" {
		if _, err := os.Stat(adminUserFile); err != nil {
			return nil
		}
		src, err := os.ReadFile(adminUserFile)
		if err != nil {
			return err
		}
		return utils.AtomicWriteFile(dataFile, src)
	}

	return nil
}

func StartDataWarmup() {
	go func() {
		dataFile := filepath.Join(config.DataDir, "data.json")
		if _, err := os.Stat(dataFile); err != nil {
			if os.IsNotExist(err) {
				time.Sleep(5 * time.Second)
			} else {
				return
			}
		}

		var payload map[string]interface{}
		if err := utils.ReadJSON(dataFile, &payload); err != nil {
			return
		}

		rssUrls := extractRssUrls(payload)
		if len(rssUrls) > 0 {
			WarmRssCache(rssUrls)
		}

		weatherPayloads := extractWeatherPayloads(payload)
		if len(weatherPayloads) > 0 {
			WarmWeatherCache(weatherPayloads)
		}
	}()
}

func extractRssUrls(payload map[string]interface{}) []string {
	feeds, ok := payload["rssFeeds"].([]interface{})
	if !ok {
		return nil
	}
	urls := make([]string, 0)
	seen := make(map[string]struct{})
	for _, feed := range feeds {
		fm, ok := feed.(map[string]interface{})
		if !ok {
			continue
		}
		enabled, _ := fm["enable"].(bool)
		if !enabled {
			continue
		}
		url, _ := fm["url"].(string)
		url = strings.TrimSpace(url)
		if url == "" {
			continue
		}
		if _, exists := seen[url]; exists {
			continue
		}
		seen[url] = struct{}{}
		urls = append(urls, url)
	}
	return urls
}

type weatherKey struct {
	city       string
	source     string
	key        string
	projectId  string
	keyId      string
	privateKey string
}

func extractWeatherPayloads(payload map[string]interface{}) []WeatherPayload {
	appConfig, _ := payload["appConfig"].(map[string]interface{})
	source, _ := appConfig["weatherSource"].(string)
	key, _ := appConfig["amapKey"].(string)
	projectId, _ := appConfig["qweatherProjectId"].(string)
	keyId, _ := appConfig["qweatherKeyId"].(string)
	privateKey, _ := appConfig["qweatherPrivateKey"].(string)

	widgets, ok := payload["widgets"].([]interface{})
	if !ok {
		return nil
	}
	payloads := make([]WeatherPayload, 0)
	seen := make(map[weatherKey]struct{})
	for _, widget := range widgets {
		wm, ok := widget.(map[string]interface{})
		if !ok {
			continue
		}
		enabled, _ := wm["enable"].(bool)
		if !enabled {
			continue
		}
		wType, _ := wm["type"].(string)
		if wType != "weather" && wType != "clockweather" {
			continue
		}
		data, _ := wm["data"].(map[string]interface{})
		city, _ := data["city"].(string)
		city = strings.TrimSpace(city)
		if city == "" {
			continue
		}
		keyObj := weatherKey{
			city:       city,
			source:     source,
			key:        key,
			projectId:  projectId,
			keyId:      keyId,
			privateKey: privateKey,
		}
		if _, exists := seen[keyObj]; exists {
			continue
		}
		seen[keyObj] = struct{}{}
		payloads = append(payloads, WeatherPayload{
			City:       city,
			Source:     source,
			Key:        key,
			ProjectId:  projectId,
			KeyId:      keyId,
			PrivateKey: privateKey,
		})
	}
	return payloads
}
