package handlers

import (
	"crypto/rand"
	"errors"
	"flatnasgo-backend/config"
	"flatnasgo-backend/models"
	"flatnasgo-backend/utils"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// Helper to ensure directories exist
func ensureDir(path string) {
	os.MkdirAll(path, 0755)
}

var errUploadPermission = errors.New("upload permission denied")
var errUploadIndex = errors.New("upload invalid index")

type DownloadClaims struct {
	Username string `json:"username"`
	Filename string `json:"filename"`
	jwt.RegisteredClaims
}

// --- H6：transfer 文件 serving 安全 ---
// 上传文件与站点同源，内联返回 html/svg/js 等类型等于存储型 XSS
// （管理员点开即可窃取 localStorage 中的 JWT）。策略：
//   - 危险扩展名上传时强制改名为 .bin 落盘（原文件名保留在 index 展示）；
//   - 下载（?download=1）一律 attachment + nosniff + CSP sandbox；
//   - 无 download 参数时仅白名单安全类型（图片/音视频/PDF）可内联，
//     且显式 Content-Type + nosniff + CSP sandbox，浏览器不得嗅探改判；
//   - 其余类型一律 attachment + application/octet-stream。
var dangerousTransferExts = map[string]struct{}{
	".html": {}, ".htm": {}, ".xhtml": {}, ".shtml": {}, ".hta": {},
	".svg": {}, ".xml": {}, ".xsl": {}, ".xslt": {},
	".js": {}, ".mjs": {}, ".cjs": {}, ".json": {}, ".wasm": {},
	".php": {}, ".asp": {}, ".aspx": {}, ".jsp": {}, ".jspx": {},
	".cfm": {}, ".pl": {}, ".cgi": {}, ".py": {}, ".rb": {},
	".sh": {}, ".bash": {}, ".bat": {}, ".cmd": {}, ".ps1": {},
	".vbs": {}, ".wsf": {}, ".wsh": {}, ".scr": {}, ".com": {},
	".exe": {}, ".dll": {}, ".msi": {}, ".jar": {}, ".war": {},
	".swf": {}, ".xaml": {}, ".url": {}, ".lnk": {}, ".reg": {},
	".action": {}, ".do": {},
}

// safeInlineTransferTypes 可内联预览的扩展名 → 显式 Content-Type。
// .svg 不在列：即便 CSP sandbox 能挡脚本，内联 SVG 仍是历史 XSS 高发面，
// 预览走缩略图（JPEG）或 blob 即可，下载为 attachment。
var safeInlineTransferTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".bmp": "image/bmp",
	".ico": "image/x-icon", ".avif": "image/avif",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime",
	".mp3": "audio/mpeg", ".wav": "audio/wav", ".ogg": "audio/ogg",
	".m4a": "audio/mp4", ".flac": "audio/flac",
	".pdf": "application/pdf",
	".txt": "text/plain; charset=utf-8",
}

// storedTransferExt 返回落盘用的扩展名：危险/无扩展名/异常扩展名一律 .bin，
// 其余保留小写扩展名（仅字母数字，长度 ≤10）。
func storedTransferExt(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == "" {
		return ".bin"
	}
	if _, dangerous := dangerousTransferExts[ext]; dangerous {
		return ".bin"
	}
	if len(ext) > 11 {
		return ".bin"
	}
	for _, r := range ext[1:] {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return ".bin"
		}
	}
	return ext
}

func isDangerousTransferName(filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	_, dangerous := dangerousTransferExts[ext]
	return dangerous
}

// contentDispositionHeader 构造带 RFC 5987 编码文件名的 Content-Disposition，
// 避免原始文件名中的引号/换行注入响应头。
func contentDispositionHeader(disposition, filename string) string {
	name := filepath.Base(strings.TrimSpace(filename))
	if name == "" || name == "." {
		name = "download"
	}
	var ascii strings.Builder
	for _, r := range name {
		if r >= 0x20 && r < 0x7f && r != '"' && r != '\\' {
			ascii.WriteRune(r)
		} else {
			ascii.WriteRune('_')
		}
	}
	return disposition + `; filename="` + ascii.String() + `"; filename*=UTF-8''` + url.PathEscape(name)
}

// transferItemByFilename 按落盘文件名查 index 条目（原文件名/类型/属主）。
func transferItemByFilename(filename string) (models.TransferItem, bool) {
	var data models.TransferData
	if err := utils.ReadJSON(getTransferIndexFile(), &data); err != nil {
		return models.TransferItem{}, false
	}
	for _, item := range data.Items {
		if item.Type == "file" && item.File != nil && filepath.Base(item.File.Url) == filename {
			return item, true
		}
	}
	return models.TransferItem{}, false
}

// --- H10：transfer 配额 ---
// 单文件上限已有 2GB，但总量无上限时登录用户可填满磁盘。
// 默认每用户 10GiB / 1000 个文件条目，admin 放宽 5 倍（单人实例
// 管理员即主要使用者，避免正常使用被卡）；变量形式便于测试调整。
var (
	maxTransferBytesPerUser = int64(10 << 30)
	maxTransferItemsPerUser = 1000
)

func transferQuotaFor(username string) (maxBytes int64, maxItems int) {
	maxBytes = maxTransferBytesPerUser
	maxItems = maxTransferItemsPerUser
	if username == "admin" {
		maxBytes *= 5
		maxItems *= 5
	}
	return maxBytes, maxItems
}

func transferUsage(username string) (totalBytes int64, fileItems int) {
	var data models.TransferData
	if err := utils.ReadJSON(getTransferIndexFile(), &data); err != nil {
		return 0, 0
	}
	for _, item := range data.Items {
		if item.Sender != username || item.Type != "file" || item.File == nil {
			continue
		}
		fileItems++
		if item.File.Size > 0 {
			totalBytes += item.File.Size
		}
	}
	return totalBytes, fileItems
}

// checkTransferQuota 返回 false 表示加上 incomingBytes 后超配额。
func checkTransferQuota(username string, incomingBytes int64) bool {
	maxBytes, maxItems := transferQuotaFor(username)
	usedBytes, usedItems := transferUsage(username)
	if usedItems >= maxItems {
		return false
	}
	return usedBytes+incomingBytes <= maxBytes
}

func getTransferDir() string {
	return filepath.Join(config.DocDir, "transfer")
}

func getTransferIndexFile() string {
	return filepath.Join(getTransferDir(), "index.json")
}

func getUploadsDir() string {
	return filepath.Join(getTransferDir(), "uploads")
}

func getUserUploadsDir(username string) string {
	return filepath.Join(getTransferDir(), "users", username, "uploads")
}

func getTransferThumbsDir() string {
	return filepath.Join(getTransferDir(), "thumbs")
}

func getTransferThumbFile(filename string, size int) string {
	return filepath.Join(getTransferThumbsDir(), strconv.Itoa(size), filename+".jpg")
}

func isValidUploadID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			continue
		}
		return false
	}
	return true
}

func parseThumbSize(raw string) (int, bool) {
	switch raw {
	case "64":
		return 64, true
	case "128":
		return 128, true
	case "256":
		return 256, true
	default:
		return 0, false
	}
}

func transferOwner(filename string) (string, bool) {
	var data models.TransferData
	if err := utils.ReadJSON(getTransferIndexFile(), &data); err != nil {
		return "", false
	}
	for _, item := range data.Items {
		if item.Type == "file" && item.File != nil && filepath.Base(item.File.Url) == filename {
			return item.Sender, true
		}
	}
	return "", false
}

func authorizeTransferAccess(c *gin.Context, filename string) bool {
	owner, found := transferOwner(filename)
	if !found {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return false
	}
	tokenStr := strings.TrimSpace(c.Query("token"))
	if tokenStr != "" {
		claims := &DownloadClaims{}
		tok, err := jwt.ParseWithClaims(tokenStr, claims, func(token *jwt.Token) (interface{}, error) {
			return []byte(config.GetSecretKeyString()), nil
		}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
		if err == nil && tok != nil && tok.Valid && claims.Subject == "download" && claims.Filename == filename &&
			(claims.Username == owner || claims.Username == "admin") {
			return true
		}
	}

	username := c.GetString("username")
	if username == owner || username == "admin" {
		return true
	}

	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
	return false
}

const (
	maxUploadFileBytes  = int64(2 << 30)
	maxUploadChunkBytes = int64(16 << 20)
	maxUploadChunks     = 4096
	maxUploadSessionAge = 24 * time.Hour
)

func validUploadSession(session UploadSession) bool {
	if session.Size <= 0 || session.Size > maxUploadFileBytes || session.ChunkSize <= 0 || session.ChunkSize > maxUploadChunkBytes ||
		session.TotalChunks <= 0 || session.TotalChunks > maxUploadChunks ||
		session.TotalChunks != int((session.Size+session.ChunkSize-1)/session.ChunkSize) || session.CreatedAt <= 0 {
		return false
	}
	createdAt := time.UnixMilli(session.CreatedAt)
	return !createdAt.After(time.Now().Add(5*time.Minute)) && time.Since(createdAt) <= maxUploadSessionAge
}

func calcThumbBounds(src image.Image, maxEdge int) image.Rectangle {
	b := src.Bounds()
	w := b.Dx()
	h := b.Dy()
	if w <= 0 || h <= 0 {
		return image.Rect(0, 0, maxEdge, maxEdge)
	}
	if w <= maxEdge && h <= maxEdge {
		return image.Rect(0, 0, w, h)
	}
	if w >= h {
		nh := h * maxEdge / w
		if nh < 1 {
			nh = 1
		}
		return image.Rect(0, 0, maxEdge, nh)
	}
	nw := w * maxEdge / h
	if nw < 1 {
		nw = 1
	}
	return image.Rect(0, 0, nw, maxEdge)
}

func generateTransferThumbs(srcPath, filename string, sizes []int) (map[string]string, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer in.Close()

	// 解码前先查尺寸，防图片解压炸弹（小文件声明超大画布）OOM
	cfg, _, err := image.DecodeConfig(in)
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 12000 || cfg.Height > 12000 ||
		int64(cfg.Width)*int64(cfg.Height) > 50_000_000 {
		return nil, fmt.Errorf("image dimensions too large: %dx%d", cfg.Width, cfg.Height)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	src, _, err := image.Decode(in)
	if err != nil {
		return nil, err
	}

	thumbs := make(map[string]string, len(sizes))
	var firstErr error

	for _, size := range sizes {
		dstRect := calcThumbBounds(src, size)
		dst := image.NewRGBA(dstRect)
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)

		dstPath := getTransferThumbFile(filename, size)
		ensureDir(filepath.Dir(dstPath))
		out, err := os.Create(dstPath)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		encodeErr := jpeg.Encode(out, dst, &jpeg.Options{Quality: 82})
		closeErr := out.Close()
		if encodeErr != nil || closeErr != nil {
			os.Remove(dstPath)
			if firstErr == nil {
				if encodeErr != nil {
					firstErr = encodeErr
				} else {
					firstErr = closeErr
				}
			}
			continue
		}

		thumbs[strconv.Itoa(size)] = "/api/transfer/thumb/" + filename + "/" + strconv.Itoa(size)
	}

	if len(thumbs) == 0 && firstErr != nil {
		return nil, firstErr
	}

	return thumbs, nil
}

func removeTransferThumbs(filename string) {
	for _, size := range []int{64, 128, 256} {
		_ = os.Remove(getTransferThumbFile(filename, size))
	}
}

func GetTransferItems(c *gin.Context) {
	ensureDir(getUploadsDir())
	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	itemType := c.Query("type")
	limitStr := c.Query("limit")
	limit := 100
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
		}
	}
	if limit > 500 {
		limit = 500
	}

	var data models.TransferData
	utils.ReadJSON(getTransferIndexFile(), &data)
	if data.Items == nil {
		data.Items = []models.TransferItem{}
	}

	// Sort by timestamp desc
	sort.Slice(data.Items, func(i, j int) bool {
		return data.Items[i].Timestamp > data.Items[j].Timestamp
	})

	filtered := []models.TransferItem{}
	for _, item := range data.Items {
		if username != "admin" && item.Sender != username {
			continue
		}
		switch itemType {
		case "photo":
			if item.Type == "file" && item.File != nil && strings.HasPrefix(item.File.Type, "image/") {
				filtered = append(filtered, item)
			}
		case "file":
			if item.Type == "file" {
				filtered = append(filtered, item)
			}
		case "text":
			if item.Type == "text" {
				filtered = append(filtered, item)
			}
		default:
			filtered = append(filtered, item)
		}
	}

	if len(filtered) > limit {
		filtered = filtered[:limit]
	}

	// 对缺失 thumbs 的图片项进行补充：若磁盘上已有缩略图文件，则填充 URL
	for i := range filtered {
		item := &filtered[i]
		if item.Type != "file" || item.File == nil || !strings.HasPrefix(strings.ToLower(item.File.Type), "image/") {
			continue
		}
		if item.File.Thumbs == nil {
			item.File.Thumbs = make(map[string]string)
		}
		needEnrich := false
		for _, size := range []int{64, 128, 256} {
			if item.File.Thumbs[strconv.Itoa(size)] == "" {
				needEnrich = true
				break
			}
		}
		if !needEnrich {
			continue
		}
		filename := filepath.Base(item.File.Url)
		for _, size := range []int{64, 128, 256} {
			sizeKey := strconv.Itoa(size)
			if item.File.Thumbs[sizeKey] != "" {
				continue
			}
			thumbPath := getTransferThumbFile(filename, size)
			if _, err := os.Stat(thumbPath); err == nil {
				item.File.Thumbs[sizeKey] = "/api/transfer/thumb/" + filename + "/" + sizeKey
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "items": filtered})
}

func SendText(c *gin.Context) {
	var req struct {
		Text string `json:"text"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON"})
		return
	}
	if len(req.Text) > 100000 {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Text is too large"})
		return
	}

	item := models.TransferItem{
		ID:        fmt.Sprintf("%d", time.Now().UnixNano()),
		Type:      "text",
		Content:   req.Text,
		Timestamp: time.Now().UnixMilli(),
		Sender:    c.GetString("username"),
	}

	// Lock and update index
	indexPath := getTransferIndexFile()

	var data models.TransferData
	utils.ReadJSON(indexPath, &data)

	if data.Items == nil {
		data.Items = []models.TransferItem{}
	}
	data.Items = append([]models.TransferItem{item}, data.Items...)

	if err := utils.WriteJSON(indexPath, data); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save item"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "item": item})
}

type UploadSession struct {
	UploadID    string `json:"uploadId"`
	Username    string `json:"username"`
	FileKey     string `json:"fileKey"`
	FileName    string `json:"fileName"`
	Size        int64  `json:"size"`
	Mime        string `json:"mime"`
	ChunkSize   int64  `json:"chunkSize"`
	TotalChunks int    `json:"totalChunks"`
	CreatedAt   int64  `json:"createdAt"`
	Uploaded    []int  `json:"uploaded"`
}

func UploadInit(c *gin.Context) {
	var req struct {
		FileName  string `json:"fileName"`
		Size      int64  `json:"size"`
		Mime      string `json:"mime"`
		FileKey   string `json:"fileKey"`
		ChunkSize int64  `json:"chunkSize"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON"})
		return
	}
	if req.ChunkSize <= 0 || req.Size <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid chunk size or file size"})
		return
	}
	if req.Size > maxUploadFileBytes || req.ChunkSize > maxUploadChunkBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "File or chunk is too large"})
		return
	}
	if strings.TrimSpace(req.FileName) == "" || len(req.FileName) > 255 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid file name"})
		return
	}

	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	// H10 总量配额：init 时先查，避免传完 2GB 才发现超额
	if !checkTransferQuota(username, req.Size) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Transfer storage quota exceeded"})
		return
	}
	uploadId := fmt.Sprintf("%x", time.Now().UnixNano()) // Simple ID

	totalChunks := int((req.Size + req.ChunkSize - 1) / req.ChunkSize)
	if totalChunks <= 0 || totalChunks > maxUploadChunks {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Too many chunks"})
		return
	}

	session := UploadSession{
		UploadID:    uploadId,
		Username:    username,
		FileKey:     req.FileKey,
		FileName:    req.FileName,
		Size:        req.Size,
		Mime:        req.Mime,
		ChunkSize:   req.ChunkSize,
		TotalChunks: totalChunks,
		CreatedAt:   time.Now().UnixMilli(),
		Uploaded:    []int{},
	}

	userDir := getUserUploadsDir(username)
	ensureDir(userDir)
	sessionFile := filepath.Join(userDir, uploadId+".json")
	if err := utils.WriteJSON(sessionFile, session); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to initialize upload"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":     true,
		"uploadId":    uploadId,
		"chunkSize":   req.ChunkSize,
		"totalChunks": totalChunks,
		"uploaded":    []int{},
	})
}

func UploadChunk(c *gin.Context) {
	uploadId := c.PostForm("uploadId")
	indexStr := c.PostForm("index")

	if uploadId == "" || indexStr == "" || !isValidUploadID(uploadId) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing params"})
		return
	}

	index, err := strconv.Atoi(indexStr)
	if err != nil || index < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid index"})
		return
	}
	username := c.GetString("username")
	userDir := getUserUploadsDir(username)
	sessionFile := filepath.Join(userDir, uploadId+".json")

	var session UploadSession
	if err := utils.ReadJSON(sessionFile, &session); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Session not found"})
		return
	}
	if session.Username != username {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}
	if !validUploadSession(session) {
		c.JSON(http.StatusGone, gin.H{"error": "Upload session expired"})
		return
	}
	if index >= session.TotalChunks {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid index"})
		return
	}

	file, err := c.FormFile("chunk")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No file"})
		return
	}
	expectedSize := session.ChunkSize
	if index == session.TotalChunks-1 {
		expectedSize = session.Size - session.ChunkSize*int64(session.TotalChunks-1)
	}
	if expectedSize <= 0 || file.Size != expectedSize {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid chunk size"})
		return
	}

	chunkDir := filepath.Join(userDir, uploadId+"_chunks")
	ensureDir(chunkDir)
	chunkPath := filepath.Join(chunkDir, fmt.Sprintf("%d", index))

	if err := c.SaveUploadedFile(file, chunkPath); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Save failed"})
		return
	}

	err = utils.WithFileLock(sessionFile, func() error {
		var current UploadSession
		if err := utils.ReadJSONUnlocked(sessionFile, &current); err != nil {
			return err
		}
		if current.Username != username {
			return errUploadPermission
		}
		if index >= current.TotalChunks {
			return errUploadIndex
		}
		uploaded := make(map[int]struct{}, len(current.Uploaded)+1)
		for _, v := range current.Uploaded {
			uploaded[v] = struct{}{}
		}
		uploaded[index] = struct{}{}
		current.Uploaded = current.Uploaded[:0]
		for v := range uploaded {
			current.Uploaded = append(current.Uploaded, v)
		}
		sort.Ints(current.Uploaded)
		return utils.WriteJSONUnlocked(sessionFile, current)
	})
	if err != nil {
		if errors.Is(err, errUploadPermission) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
			return
		}
		if errors.Is(err, errUploadIndex) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid index"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update session"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

func UploadComplete(c *gin.Context) {
	var req struct {
		UploadId string `json:"uploadId"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON"})
		return
	}
	if !isValidUploadID(req.UploadId) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid upload ID"})
		return
	}

	username := c.GetString("username")
	userDir := getUserUploadsDir(username)
	sessionFile := filepath.Join(userDir, req.UploadId+".json")

	var session UploadSession
	if err := utils.ReadJSON(sessionFile, &session); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Session not found"})
		return
	}
	if session.Username != username {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}
	if session.TotalChunks <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid upload session"})
		return
	}
	if !validUploadSession(session) {
		c.JSON(http.StatusGone, gin.H{"error": "Upload session expired or invalid"})
		return
	}

	// Assemble
	chunkDir := filepath.Join(userDir, req.UploadId+"_chunks")
	var assembledSize int64

	// Use random filename to prevent guessing
	randBytes := make([]byte, 16)
	if _, err := rand.Read(randBytes); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to finalize upload"})
		return
	}
	// H6：危险扩展名（html/svg/js 等）强制改名为 .bin 落盘，
	// 原文件名只保留在 index 展示，下载时走 attachment。
	finalName := fmt.Sprintf("%x%s", randBytes, storedTransferExt(session.FileName))

	finalPath := filepath.Join(getUploadsDir(), finalName)
	ensureDir(getUploadsDir())

	outFile, err := os.Create(finalPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Create file failed"})
		return
	}
	defer outFile.Close()

	for i := 0; i < session.TotalChunks; i++ {
		chunkPath := filepath.Join(chunkDir, fmt.Sprintf("%d", i))
		in, err := os.Open(chunkPath)
		if err != nil {
			outFile.Close()
			os.Remove(finalPath)
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Missing chunk %d", i)})
			return
		}
		written, copyErr := io.Copy(outFile, in)
		in.Close()
		if copyErr != nil {
			outFile.Close()
			os.Remove(finalPath)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to assemble file"})
			return
		}
		assembledSize += written
		if assembledSize > session.Size {
			outFile.Close()
			os.Remove(finalPath)
			c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded file exceeds declared size"})
			return
		}
	}
	if assembledSize != session.Size {
		outFile.Close()
		os.Remove(finalPath)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded file size does not match declaration"})
		return
	}

	// Cleanup
	os.RemoveAll(chunkDir)
	os.Remove(sessionFile)

	mimeType := session.Mime
	if isDangerousTransferName(session.FileName) {
		mimeType = "application/octet-stream"
	}

	// Add to index
	item := models.TransferItem{
		ID:        fmt.Sprintf("%d", time.Now().UnixNano()),
		Type:      "file",
		Timestamp: time.Now().UnixMilli(),
		Sender:    username,
		File: &models.TransferFile{
			Name: session.FileName,
			Size: session.Size,
			Type: mimeType,
			Url:  "/api/transfer/file/" + finalName,
		},
	}

	if strings.HasPrefix(strings.ToLower(mimeType), "image/") && storedTransferExt(session.FileName) != ".bin" {
		thumbs, err := generateTransferThumbs(finalPath, finalName, []int{64, 128, 256})
		if err != nil {
			log.Printf("transfer thumb generation failed for %s: %v", finalName, err)
		}
		if len(thumbs) > 0 {
			item.File.Thumbs = thumbs
		}
	}

	// 并发上传可能同时通过 init 配额检查，完成时在锁内复查总量，
	// 超额则删除已组装文件，不写入 index。
	transferIndexMutex.Lock()
	if !checkTransferQuota(username, session.Size) {
		transferIndexMutex.Unlock()
		os.Remove(finalPath)
		removeTransferThumbs(finalName)
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Transfer storage quota exceeded"})
		return
	}
	var data models.TransferData
	utils.ReadJSON(getTransferIndexFile(), &data)
	if data.Items == nil {
		data.Items = []models.TransferItem{}
	}
	data.Items = append([]models.TransferItem{item}, data.Items...)
	writeErr := utils.WriteJSON(getTransferIndexFile(), data)
	transferIndexMutex.Unlock()
	if writeErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save item"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "item": item})
}

func UploadStatus(c *gin.Context) {
	uploadId := c.Query("uploadId")
	if uploadId == "" || !isValidUploadID(uploadId) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing or invalid upload ID"})
		return
	}

	username := c.GetString("username")
	userDir := getUserUploadsDir(username)
	sessionFile := filepath.Join(userDir, uploadId+".json")

	var session UploadSession
	if err := utils.ReadJSON(sessionFile, &session); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Session not found"})
		return
	}
	if session.Username != username {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":     true,
		"uploadId":    session.UploadID,
		"totalChunks": session.TotalChunks,
		"chunkSize":   session.ChunkSize,
		"uploaded":    session.Uploaded,
	})
}

func UploadCancel(c *gin.Context) {
	var req struct {
		UploadId string `json:"uploadId"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON"})
		return
	}
	if !isValidUploadID(req.UploadId) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid upload ID"})
		return
	}

	username := c.GetString("username")
	userDir := getUserUploadsDir(username)
	sessionFile := filepath.Join(userDir, req.UploadId+".json")

	var session UploadSession
	if err := utils.ReadJSON(sessionFile, &session); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": true, "message": "Already cleaned up"})
		return
	}
	if session.Username != username {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}

	chunkDir := filepath.Join(userDir, req.UploadId+"_chunks")
	os.RemoveAll(chunkDir)
	os.Remove(sessionFile)

	c.JSON(http.StatusOK, gin.H{"success": true, "message": "Upload cancelled"})
}

func DownloadToken(c *gin.Context) {
	var body struct {
		Url string `json:"url"`
	}
	_ = c.ShouldBindJSON(&body)
	u, err := url.Parse(body.Url)
	if err != nil || u.Path == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid url"})
		return
	}
	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	name := filepath.Base(u.Path)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid url"})
		return
	}
	if _, err := os.Stat(filepath.Join(getUploadsDir(), name)); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}
	owner, found := transferOwner(name)
	if !found || (owner != username && username != "admin") {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}
	claims := DownloadClaims{
		Username: username,
		Filename: name,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Subject:   "download",
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(config.GetSecretKeyString()))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to issue token"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "token": signed})
}

func DeleteItem(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing ID"})
		return
	}

	username := c.GetString("username")
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var data models.TransferData
	utils.ReadJSON(getTransferIndexFile(), &data)

	newList := []models.TransferItem{}
	var deletedItem *models.TransferItem
	for _, item := range data.Items {
		if item.ID == id {
			// IDOR Check
			if item.Sender != username && username != "admin" {
				c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
				return
			}
			deletedItem = &item
			continue
		}
		newList = append(newList, item)
	}

	if deletedItem != nil {
		data.Items = newList
		if err := utils.WriteJSON(getTransferIndexFile(), data); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save"})
			return
		}

		// Delete file if needed
		if deletedItem.Type == "file" && deletedItem.File != nil {
			filename := filepath.Base(deletedItem.File.Url)
			_ = os.Remove(filepath.Join(getUploadsDir(), filename))
			removeTransferThumbs(filename)
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

func ServeFile(c *gin.Context) {
	filename := filepath.Base(c.Param("filename"))
	if filename == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Invalid filename"})
		return
	}
	if !authorizeTransferAccess(c, filename) {
		return
	}
	path := filepath.Join(getUploadsDir(), filename)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	originalName := filename
	if item, ok := transferItemByFilename(filename); ok && item.File != nil && item.File.Name != "" {
		originalName = item.File.Name
	}

	// H6：默认与下载一律 attachment；仅当未带 download 参数且扩展名在
	// 安全白名单内时才允许内联预览（图片/音视频/PDF/纯文本），
	// 且显式 Content-Type + nosniff + CSP sandbox 三件套。
	// 存量危险文件（修复前上传的 .html/.svg）不在白名单内，自动变下载。
	ext := strings.ToLower(filepath.Ext(filename))
	download := c.Query("download") == "1" || strings.EqualFold(c.Query("download"), "true")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
	c.Header("Cache-Control", "private, no-store")
	if inlineType, ok := safeInlineTransferTypes[ext]; ok && !download {
		c.Header("Content-Type", inlineType)
		c.Header("Content-Disposition", contentDispositionHeader("inline", originalName))
	} else {
		c.Header("Content-Type", "application/octet-stream")
		c.Header("Content-Disposition", contentDispositionHeader("attachment", originalName))
	}
	c.File(path)
}

func ServeThumb(c *gin.Context) {
	filename := filepath.Base(c.Param("filename"))
	if filename == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Invalid filename"})
		return
	}

	size, ok := parseThumbSize(c.Param("size"))
	if !ok {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Invalid size"})
		return
	}

	if !authorizeTransferAccess(c, filename) {
		return
	}

	path := getTransferThumbFile(filename, size)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	etag := fmt.Sprintf(`W/"%x-%x"`, info.Size(), info.ModTime().UnixNano())
	// 缩略图是私有文件（需属主校验），不得 public 缓存
	c.Header("Cache-Control", "private, max-age=31536000, immutable")
	c.Header("ETag", etag)
	c.Header("Content-Type", "image/jpeg")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
	c.Header("Content-Disposition", contentDispositionHeader("inline", filename+".jpg"))
	if c.GetHeader("If-None-Match") == etag {
		c.Status(http.StatusNotModified)
		return
	}

	c.File(path)
}

var transferIndexMutex sync.Mutex

func GenerateThumb(c *gin.Context) {
	filename := filepath.Base(c.Param("filename"))
	if filename == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid filename"})
		return
	}

	size, ok := parseThumbSize(c.Param("size"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid size"})
		return
	}

	if !authorizeTransferAccess(c, filename) {
		return
	}

	thumbPath := getTransferThumbFile(filename, size)
	if _, err := os.Stat(thumbPath); err == nil {
		c.JSON(http.StatusOK, gin.H{"success": true, "message": "Thumbnail already exists"})
		return
	}

	filePath := filepath.Join(getUploadsDir(), filename)
	if _, err := os.Stat(filePath); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Original file not found"})
		return
	}

	thumbs, err := generateTransferThumbs(filePath, filename, []int{size})
	if err != nil {
		log.Printf("Failed to generate thumbnail for %s: %v", filename, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate thumbnail"})
		return
	}

	transferIndexMutex.Lock()
	defer transferIndexMutex.Unlock()

	var data models.TransferData
	if err := utils.ReadJSON(getTransferIndexFile(), &data); err != nil {
		log.Printf("Failed to read transfer index: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update index"})
		return
	}

	updated := false
	for i := range data.Items {
		if data.Items[i].Type == "file" && data.Items[i].File != nil {
			fileUrl := data.Items[i].File.Url
			if strings.HasSuffix(fileUrl, "/"+filename) {
				if data.Items[i].File.Thumbs == nil {
					data.Items[i].File.Thumbs = make(map[string]string)
				}
				for k, v := range thumbs {
					data.Items[i].File.Thumbs[k] = v
				}
				updated = true
				break
			}
		}
	}

	if updated {
		if err := utils.WriteJSON(getTransferIndexFile(), data); err != nil {
			log.Printf("Failed to write transfer index: %v", err)
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "thumbs": thumbs})
}

func RegenerateThumbs(c *gin.Context) {
	transferIndexMutex.Lock()
	defer transferIndexMutex.Unlock()

	var data models.TransferData
	if err := utils.ReadJSON(getTransferIndexFile(), &data); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read transfer index"})
		return
	}

	stats := gin.H{
		"processed": 0,
		"generated": 0,
		"errors":    []string{},
	}

	username := c.GetString("username")
	for i := range data.Items {
		if data.Items[i].Type != "file" || data.Items[i].File == nil {
			continue
		}
		// 非管理员只能重生成自己的缩略图，避免任意登录用户触发全量解码
		if username != "admin" && data.Items[i].Sender != username {
			continue
		}

		fileUrl := data.Items[i].File.Url
		if !strings.HasPrefix(strings.ToLower(data.Items[i].File.Type), "image/") {
			continue
		}

		filename := filepath.Base(fileUrl)
		if !isValidUploadID(strings.TrimSuffix(filename, filepath.Ext(filename))) {
			continue
		}

		stats["processed"] = stats["processed"].(int) + 1

		filePath := filepath.Join(getUploadsDir(), filename)
		if _, err := os.Stat(filePath); err != nil {
			stats["errors"] = append(stats["errors"].([]string), fmt.Sprintf("File not found: %s", filename))
			continue
		}

		existingThumbs := data.Items[i].File.Thumbs
		if existingThumbs == nil {
			existingThumbs = make(map[string]string)
		}

		sizesToGenerate := []int{}
		for _, size := range []int{64, 128, 256} {
			sizeKey := strconv.Itoa(size)
			thumbPath := getTransferThumbFile(filename, size)
			if _, err := os.Stat(thumbPath); err != nil || existingThumbs[sizeKey] == "" {
				sizesToGenerate = append(sizesToGenerate, size)
			}
		}

		if len(sizesToGenerate) > 0 {
			thumbs, err := generateTransferThumbs(filePath, filename, sizesToGenerate)
			if err != nil {
				stats["errors"] = append(stats["errors"].([]string), fmt.Sprintf("Failed to generate for %s: %v", filename, err))
				continue
			}

			if data.Items[i].File.Thumbs == nil {
				data.Items[i].File.Thumbs = make(map[string]string)
			}
			for k, v := range thumbs {
				data.Items[i].File.Thumbs[k] = v
			}
			stats["generated"] = stats["generated"].(int) + len(thumbs)
		}
	}

	if err := utils.WriteJSON(getTransferIndexFile(), data); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save index"})
		return
	}

	c.JSON(http.StatusOK, stats)
}

var thumbSyncRunning bool

func StartThumbSync() {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()

		time.Sleep(30 * time.Second)

		for {
			syncThumbs()
			<-ticker.C
		}
	}()
}

func syncThumbs() {
	if thumbSyncRunning {
		return
	}
	thumbSyncRunning = true
	defer func() { thumbSyncRunning = false }()

	transferIndexMutex.Lock()
	defer transferIndexMutex.Unlock()

	var data models.TransferData
	if err := utils.ReadJSON(getTransferIndexFile(), &data); err != nil {
		return
	}

	generated := 0
	maxPerCycle := 10

	for i := range data.Items {
		if generated >= maxPerCycle {
			break
		}

		if data.Items[i].Type != "file" || data.Items[i].File == nil {
			continue
		}

		if !strings.HasPrefix(strings.ToLower(data.Items[i].File.Type), "image/") {
			continue
		}

		fileUrl := data.Items[i].File.Url
		filename := filepath.Base(fileUrl)

		filePath := filepath.Join(getUploadsDir(), filename)
		if _, err := os.Stat(filePath); err != nil {
			continue
		}

		existingThumbs := data.Items[i].File.Thumbs
		if existingThumbs == nil {
			existingThumbs = make(map[string]string)
		}

		sizesToGenerate := []int{}
		for _, size := range []int{64, 128, 256} {
			sizeKey := strconv.Itoa(size)
			thumbPath := getTransferThumbFile(filename, size)
			if _, err := os.Stat(thumbPath); err != nil || existingThumbs[sizeKey] == "" {
				sizesToGenerate = append(sizesToGenerate, size)
			}
		}

		if len(sizesToGenerate) > 0 {
			thumbs, err := generateTransferThumbs(filePath, filename, sizesToGenerate)
			if err != nil {
				log.Printf("Thumb sync failed for %s: %v", filename, err)
				continue
			}

			if data.Items[i].File.Thumbs == nil {
				data.Items[i].File.Thumbs = make(map[string]string)
			}
			for k, v := range thumbs {
				data.Items[i].File.Thumbs[k] = v
			}
			generated += len(thumbs)
		}
	}

	if generated > 0 {
		if err := utils.WriteJSON(getTransferIndexFile(), data); err != nil {
			log.Printf("Failed to save transfer index after sync: %v", err)
		} else {
			log.Printf("Thumb sync: generated %d thumbnails", generated)
		}
	}
}

// StartTransferJanitor 定期清理「中途放弃 / 已过期」的分片上传残留。
// 背景：validUploadSession 只会在请求时拒绝超过 24h 的会话，但磁盘上的
// <uploadId>_chunks/ 目录与 <uploadId>.json 不会被删除，客户端放弃上传后
// 这些分片会永久堆积（单个文件可达数 GB）。
func StartTransferJanitor() {
	go func() {
		time.Sleep(30 * time.Second)
		sweepStaleUploads()
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			sweepStaleUploads()
		}
	}()
}

func sweepStaleUploads() {
	// 两种布局：新版 users/<用户名>/uploads/ 与旧版扁平 uploads/
	roots := []string{getUploadsDir(), filepath.Join(getTransferDir(), "users")}
	cutoff := time.Now().Add(-maxUploadSessionAge)
	removedDirs, removedSessions := 0, 0

	for _, root := range roots {
		dirs := []string{root}
		if entries, err := os.ReadDir(root); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					dirs = append(dirs, filepath.Join(root, entry.Name(), "uploads"))
				}
			}
		}
		for _, dir := range dirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				name := entry.Name()
				info, err := entry.Info()
				// mtime 新于阈值的视为仍在进行中的上传，绝不触碰
				if err != nil || info.ModTime().After(cutoff) {
					continue
				}
				full := filepath.Join(dir, name)
				switch {
				case entry.IsDir() && strings.HasSuffix(name, "_chunks"):
					if os.RemoveAll(full) == nil {
						removedDirs++
					}
				case !entry.IsDir() && strings.HasSuffix(name, ".json"):
					// 只清理合法上传 ID 对应的会话文件，避免误删同目录其他 JSON
					if isValidUploadID(strings.TrimSuffix(name, ".json")) && os.Remove(full) == nil {
						removedSessions++
					}
				}
			}
		}
	}

	if removedDirs > 0 || removedSessions > 0 {
		log.Printf("[transfer] 清理过期分片上传: chunk_dirs=%d sessions=%d", removedDirs, removedSessions)
	}
}
