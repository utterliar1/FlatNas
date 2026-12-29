package handlers

import (
	"encoding/json"
	"errors"
	"flatnasgo-backend/config"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type assetMetaEntry struct {
	Owner *string `json:"owner"`
}

type assetMetaStore struct {
	Music             map[string]assetMetaEntry `json:"music"`
	Backgrounds       map[string]assetMetaEntry `json:"backgrounds"`
	MobileBackgrounds map[string]assetMetaEntry `json:"mobileBackgrounds"`
}

var assetMetaMu sync.Mutex

func assetMetaFilePath() string {
	return filepath.Join(config.DataDir, "asset_meta.json")
}

func ensureAssetMetaMaps(store *assetMetaStore) {
	if store.Music == nil {
		store.Music = map[string]assetMetaEntry{}
	}
	if store.Backgrounds == nil {
		store.Backgrounds = map[string]assetMetaEntry{}
	}
	if store.MobileBackgrounds == nil {
		store.MobileBackgrounds = map[string]assetMetaEntry{}
	}
}

func loadAssetMetaStoreUnlocked() (assetMetaStore, error) {
	store := assetMetaStore{
		Music:             map[string]assetMetaEntry{},
		Backgrounds:       map[string]assetMetaEntry{},
		MobileBackgrounds: map[string]assetMetaEntry{},
	}
	data, err := os.ReadFile(assetMetaFilePath())
	if err != nil {
		if os.IsNotExist(err) {
			return store, nil
		}
		return store, err
	}
	if len(data) == 0 {
		return store, nil
	}
	if err := json.Unmarshal(data, &store); err != nil {
		return store, err
	}
	ensureAssetMetaMaps(&store)
	return store, nil
}

func saveAssetMetaStoreUnlocked(store assetMetaStore) error {
	ensureAssetMetaMaps(&store)
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(assetMetaFilePath(), data, 0644)
}

func normalizeAssetKey(raw string) string {
	return strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"), "/")
}

func canAccessOwnedAsset(owner *string, username string) bool {
	if owner == nil {
		return true
	}
	trimmed := strings.TrimSpace(*owner)
	if trimmed == "" {
		return true
	}
	return username != "" && trimmed == username
}

func ServeOwnedAsset(c *gin.Context) {
	assetType := c.Param("type")
	root := ""
	metadata := map[string]assetMetaEntry(nil)
	rel := strings.TrimLeft(c.Param("name"), "/")
	if rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "\\") {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	switch assetType {
	case "backgrounds":
		root = config.BackgroundsDir
	case "mobile_backgrounds":
		root = config.MobileBackgroundsDir
	case "music":
		root = config.MusicDir
	default:
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	filePath := filepath.Join(root, clean)
	rootPath, err := filepath.Abs(root)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	fileAbs, err := filepath.Abs(filePath)
	if err != nil || !strings.HasPrefix(fileAbs, rootPath+string(os.PathSeparator)) {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if assetType == "music" {
		if !isSupportedMusicFile(clean) {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
	} else if filepath.Dir(clean) != "." || !isSupportedWallpaperFile(clean) {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	assetMetaMu.Lock()
	store, metaErr := loadAssetMetaStoreUnlocked()
	if metaErr == nil {
		switch assetType {
		case "music":
			metadata = store.Music
		case "backgrounds":
			metadata = store.Backgrounds
		case "mobile_backgrounds":
			metadata = store.MobileBackgrounds
		}
	}
	entry, known := metadata[normalizeAssetKey(clean)]
	assetMetaMu.Unlock()
	if metaErr != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	if known && !canAccessOwnedAsset(entry.Owner, c.GetString("username")) {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	info, err := os.Stat(fileAbs)
	if err != nil || info.IsDir() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if known && entry.Owner != nil && strings.TrimSpace(*entry.Owner) != "" {
		c.Header("Cache-Control", "private, no-store")
	}
	c.File(fileAbs)
}

func isSupportedWallpaperFile(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") ||
		strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".gif") ||
		strings.HasSuffix(lower, ".webp") || strings.HasSuffix(lower, ".svg")
}

// maxWallpaperUploadBytes 单张壁纸大小上限（含移动端壁纸）。
const maxWallpaperUploadBytes = 20 << 20 // 20 MB

// maxMusicUploadBytes 单个音乐文件大小上限。
const maxMusicUploadBytes = 200 << 20 // 200 MB

// --- H10：音乐/壁纸配额 ---
// 单文件上限已有（音乐 200MB/壁纸 20MB），但文件数与总量无上限。
// 按 asset_meta 的 owner 统计每用户用量（无主存量文件不计入任何人），
// admin 放宽 5 倍。变量形式便于测试调整。
var (
	maxMusicFilesPerUser     = 500
	maxMusicBytesPerUser     = int64(5 << 30)
	maxWallpaperFilesPerUser = 500
	maxWallpaperBytesPerUser = int64(2 << 30)
	maxUploadFilesPerRequest = 20
)

func assetQuotaFor(username string, maxFiles int, maxBytes int64) (int, int64) {
	if username == "admin" {
		return maxFiles * 5, maxBytes * 5
	}
	return maxFiles, maxBytes
}

// assetUsage 统计某用户在某资产目录下的文件数与总字节（按 meta owner）。
func assetUsage(meta map[string]assetMetaEntry, dir, username string) (count int, totalBytes int64) {
	for name, entry := range meta {
		if entry.Owner == nil || strings.TrimSpace(*entry.Owner) != username {
			continue
		}
		count++
		if info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name))); err == nil && !info.IsDir() {
			totalBytes += info.Size()
		}
	}
	return count, totalBytes
}

func checkAssetQuota(meta map[string]assetMetaEntry, dir, username string, incomingFiles int, incomingBytes int64, maxFiles int, maxBytes int64) bool {
	limitFiles, limitBytes := assetQuotaFor(username, maxFiles, maxBytes)
	count, used := assetUsage(meta, dir, username)
	return count+incomingFiles <= limitFiles && used+incomingBytes <= limitBytes
}

// limitMultipartBody 给 multipart 请求体设硬上限，防校验前全量落盘填满磁盘。
// 返回 false 表示已响应错误。
func limitMultipartBody(c *gin.Context, maxBytes int64) bool {
	if c.Request != nil && c.Request.Body != nil {
		if c.Request.ContentLength > maxBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Upload request is too large"})
			return false
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	}
	return true
}

func isMultipartTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

func syncWallpaperMetaWithDir(store map[string]assetMetaEntry, dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	changed := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !isSupportedWallpaperFile(name) {
			continue
		}
		key := normalizeAssetKey(name)
		if _, ok := store[key]; !ok {
			store[key] = assetMetaEntry{Owner: nil}
			changed = true
		}
	}
	return changed, nil
}

type WallpaperResolveRequest struct {
	URL string `json:"url"`
}

func ResolveWallpaper(c *gin.Context) {
	var req WallpaperResolveRequest
	if err := c.BindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	parsed, err := url.Parse(req.URL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid URL"})
		return
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unsupported protocol"})
		return
	}
	if IsBlockedHost(parsed.Hostname()) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Target host is not allowed"})
		return
	}

	client := newSafeHTTPClient(10 * time.Second)
	resp, err := client.Head(parsed.String())
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"url": req.URL})
		return
	}
	defer resp.Body.Close()

	finalURL := resp.Request.URL.String()
	c.JSON(http.StatusOK, gin.H{"url": finalURL})
}

type WallpaperFetchRequest struct {
	URL   string `json:"url"`
	Type  string `json:"type"` // "pc" or "mobile"
	Apply bool   `json:"apply"`
}

func FetchWallpaper(c *gin.Context) {
	fmt.Println("DEBUG: FetchWallpaper called")
	var req WallpaperFetchRequest
	if err := c.BindJSON(&req); err != nil {
		fmt.Printf("DEBUG: BindJSON error: %v\n", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}
	fmt.Printf("DEBUG: FetchWallpaper URL: %s, Type: %s\n", req.URL, req.Type)

	parsed, err := url.Parse(req.URL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid URL"})
		return
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unsupported protocol"})
		return
	}

	if IsBlockedHost(parsed.Hostname()) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Target host is not allowed"})
		return
	}

	client := newSafeHTTPClient(30 * time.Second)
	resp, err := client.Get(req.URL)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to download image"})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Upstream returned an unsuccessful status"})
		return
	}
	if resp.ContentLength > maxWallpaperResponseBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Image exceeds size limit"})
		return
	}

	ct := resp.Header.Get("Content-Type")
	ext := ".jpg"
	if strings.Contains(ct, "png") {
		ext = ".png"
	} else if strings.Contains(ct, "webp") {
		ext = ".webp"
	} else if strings.Contains(ct, "gif") {
		ext = ".gif"
	} else if strings.Contains(ct, "svg") {
		ext = ".svg"
	} else if strings.Contains(ct, "jpeg") {
		ext = ".jpg"
	}

	targetDir := config.BackgroundsDir
	urlPrefix := "/backgrounds"
	prefix := "api_bg"
	if req.Type == "mobile" {
		targetDir = config.MobileBackgroundsDir
		urlPrefix = "/mobile_backgrounds"
		prefix = "api_mbg"
	}

	// Use username if available in context, otherwise admin/default
	username := "admin" // Default
	if u, exists := c.Get("username"); exists {
		username = u.(string)
	}

	// H10 壁纸配额（文件数先查，字节数下载后复查）
	assetMetaMu.Lock()
	quotaStore, quotaErr := loadAssetMetaStoreUnlocked()
	assetMetaMu.Unlock()
	if quotaErr == nil {
		meta := quotaStore.Backgrounds
		if req.Type == "mobile" {
			meta = quotaStore.MobileBackgrounds
		}
		if !checkAssetQuota(meta, targetDir, username, 1, 0, maxWallpaperFilesPerUser, maxWallpaperBytesPerUser) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Wallpaper storage quota exceeded"})
			return
		}
	}

	filename := fmt.Sprintf("%s_%s_%d%s", prefix, username, time.Now().UnixMilli(), ext)
	outPath := filepath.Join(targetDir, filename)

	out, err := os.Create(outPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create file"})
		return
	}
	defer out.Close()

	limitedBody := io.LimitReader(resp.Body, maxWallpaperResponseBytes+1)
	bytesWritten, err := io.Copy(out, limitedBody)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save file"})
		return
	}
	if bytesWritten > maxWallpaperResponseBytes {
		_ = os.Remove(outPath)
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Image exceeds size limit"})
		return
	}
	out.Close()
	if quotaErr == nil {
		meta := quotaStore.Backgrounds
		if req.Type == "mobile" {
			meta = quotaStore.MobileBackgrounds
		}
		if !checkAssetQuota(meta, targetDir, username, 1, bytesWritten, maxWallpaperFilesPerUser, maxWallpaperBytesPerUser) {
			_ = os.Remove(outPath)
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Wallpaper storage quota exceeded"})
			return
		}
	}

	webPath := fmt.Sprintf("%s/%s", urlPrefix, filename)
	assetMetaMu.Lock()
	store, metaErr := loadAssetMetaStoreUnlocked()
	if metaErr == nil {
		owner := username
		entry := assetMetaEntry{Owner: &owner}
		if req.Type == "mobile" {
			store.MobileBackgrounds[normalizeAssetKey(filename)] = entry
		} else {
			store.Backgrounds[normalizeAssetKey(filename)] = entry
		}
		metaErr = saveAssetMetaStoreUnlocked(store)
	}
	assetMetaMu.Unlock()
	if metaErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save wallpaper metadata"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "path": webPath, "filename": filename})
}

func ListBackgrounds(c *gin.Context) {
	listBackgrounds(c, config.BackgroundsDir)
}

func ListMobileBackgrounds(c *gin.Context) {
	listBackgrounds(c, config.MobileBackgroundsDir)
}

func listBackgrounds(c *gin.Context, dir string) {
	username := c.GetString("username")
	entries, err := os.ReadDir(dir)
	if err != nil {
		c.JSON(http.StatusOK, []string{})
		return
	}

	assetMetaMu.Lock()
	store, metaErr := loadAssetMetaStoreUnlocked()
	if metaErr != nil {
		assetMetaMu.Unlock()
		c.JSON(http.StatusInternalServerError, []string{})
		return
	}
	targetMeta := store.Backgrounds
	if dir == config.MobileBackgroundsDir {
		targetMeta = store.MobileBackgrounds
	}
	changed, syncErr := syncWallpaperMetaWithDir(targetMeta, dir)
	if syncErr != nil {
		assetMetaMu.Unlock()
		c.JSON(http.StatusInternalServerError, []string{})
		return
	}
	if changed {
		if err := saveAssetMetaStoreUnlocked(store); err != nil {
			assetMetaMu.Unlock()
			c.JSON(http.StatusInternalServerError, []string{})
			return
		}
	}
	assetMetaMu.Unlock()

	var fileInfos []os.FileInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			info, err := entry.Info()
			if err == nil {
				fileInfos = append(fileInfos, info)
			}
		}
	}

	// Sort by ModTime Descending (Newest first)
	sort.Slice(fileInfos, func(i, j int) bool {
		return fileInfos[i].ModTime().After(fileInfos[j].ModTime())
	})

	var names []string
	for _, info := range fileInfos {
		name := info.Name()
		if isSupportedWallpaperFile(name) {
			entry, ok := targetMeta[normalizeAssetKey(name)]
			if !ok {
				entry = assetMetaEntry{Owner: nil}
			}
			if canAccessOwnedAsset(entry.Owner, username) {
				names = append(names, name)
			}
		}
	}
	c.JSON(http.StatusOK, names)
}

func DeleteBackground(c *gin.Context) {
	deleteBackground(c, config.BackgroundsDir)
}

func DeleteMobileBackground(c *gin.Context) {
	deleteBackground(c, config.MobileBackgroundsDir)
}

func deleteBackground(c *gin.Context, dir string) {
	name := c.Param("name")
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Name required"})
		return
	}
	if strings.Contains(name, "..") || strings.Contains(name, "/") || strings.Contains(name, "\\") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid name"})
		return
	}

	// IDOR Check
	username := c.GetString("username")
	if username == "" {
		// Should not happen if authorized, but safe guard
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	assetMetaMu.Lock()
	store, metaErr := loadAssetMetaStoreUnlocked()
	if metaErr != nil {
		assetMetaMu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load metadata"})
		return
	}
	targetMeta := store.Backgrounds
	if dir == config.MobileBackgroundsDir {
		targetMeta = store.MobileBackgrounds
	}
	changed, syncErr := syncWallpaperMetaWithDir(targetMeta, dir)
	if syncErr != nil {
		assetMetaMu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to sync metadata"})
		return
	}
	entry, ok := targetMeta[normalizeAssetKey(name)]
	if !ok {
		entry = assetMetaEntry{Owner: nil}
	}
	if username != "admin" {
		if entry.Owner == nil || strings.TrimSpace(*entry.Owner) == "" || strings.TrimSpace(*entry.Owner) != username {
			assetMetaMu.Unlock()
			c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
			return
		}
	}

	path := filepath.Join(dir, name)
	if err := os.Remove(path); err != nil {
		assetMetaMu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete"})
		return
	}
	delete(targetMeta, normalizeAssetKey(name))
	if changed || true {
		if err := saveAssetMetaStoreUnlocked(store); err != nil {
			assetMetaMu.Unlock()
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save metadata"})
			return
		}
	}
	assetMetaMu.Unlock()
	c.JSON(http.StatusOK, gin.H{"success": true})
}

func UploadBackground(c *gin.Context) {
	uploadBackground(c, config.BackgroundsDir, "/backgrounds")
}

func UploadMobileBackground(c *gin.Context) {
	uploadBackground(c, config.MobileBackgroundsDir, "/mobile_backgrounds")
}

func uploadBackground(c *gin.Context, dir string, webPrefix string) {
	if !limitMultipartBody(c, 256<<20) {
		return
	}
	form, err := c.MultipartForm()
	if err != nil {
		if isMultipartTooLarge(err) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Upload request is too large"})
			return
		}
		fmt.Printf("[UploadBackground] MultipartForm error: %v\n", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "detail": err.Error()})
		return
	}
	if len(form.File["files"]) > maxUploadFilesPerRequest {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Too many files in one request"})
		return
	}

	type UploadedFile struct {
		Filename string `json:"filename"`
		Path     string `json:"path"`
	}
	var uploaded []UploadedFile
	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	files := form.File["files"]
	assetMetaMu.Lock()
	store, metaErr := loadAssetMetaStoreUnlocked()
	if metaErr != nil {
		assetMetaMu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load metadata"})
		return
	}
	targetMeta := store.Backgrounds
	if dir == config.MobileBackgroundsDir {
		targetMeta = store.MobileBackgrounds
	}
	// Step 1: validate all files before touching disk (avoid partial writes)
	var incomingBytes int64
	for _, file := range files {
		incomingBytes += file.Size
	}
	if !checkAssetQuota(targetMeta, dir, username, len(files), incomingBytes, maxWallpaperFilesPerUser, maxWallpaperBytesPerUser) {
		assetMetaMu.Unlock()
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Wallpaper storage quota exceeded"})
		return
	}
	for _, file := range files {
		if !isSupportedWallpaperFile(file.Filename) {
			assetMetaMu.Unlock()
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf(
				"Unsupported file type: %s (supported: jpg, jpeg, png, gif, webp, svg)",
				file.Filename,
			)})
			return
		}
		if file.Size > maxWallpaperUploadBytes {
			assetMetaMu.Unlock()
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf(
				"File too large: %s (max %d MB)", file.Filename, maxWallpaperUploadBytes>>20,
			)})
			return
		}
	}
	for i, file := range files {
		ext := strings.ToLower(filepath.Ext(file.Filename))
		ts := time.Now().UnixMilli()
		suffix := ""
		if i > 0 {
			suffix = fmt.Sprintf("_%d", i)
		}
		filename := fmt.Sprintf("custom_%d%s%s", ts, suffix, ext)
		if err := c.SaveUploadedFile(file, filepath.Join(dir, filename)); err != nil {
			assetMetaMu.Unlock()
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save " + filename})
			return
		}
		owner := username
		targetMeta[normalizeAssetKey(filename)] = assetMetaEntry{Owner: &owner}
		uploaded = append(uploaded, UploadedFile{
			Filename: filename,
			Path:     fmt.Sprintf("%s/%s", webPrefix, filename),
		})
	}
	if err := saveAssetMetaStoreUnlocked(store); err != nil {
		assetMetaMu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save metadata"})
		return
	}
	assetMetaMu.Unlock()
	c.JSON(http.StatusOK, gin.H{"success": true, "files": uploaded})
}
