package handlers

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"flatnasgo-backend/config"

	"github.com/gin-gonic/gin"
)

// 图标缓存回收（借鉴上游 Garry-QD 2.0.3 icon_gc.go，按本副本数据布局调整）：
// icon-cache 是内容寻址的未授权写盘目录（H7），文件只增不减。
// 管理员接口清理「未被任何配置引用且超龄 >24h」的文件，支持 dryRun 预览。
// 24h 保护期避免删掉刚缓存、尚未保存进配置的图标。

const iconCacheGCProtectionAge = 24 * time.Hour

var iconCacheRefPattern = regexp.MustCompile(`(?:/|\\/)icon-cache(?:/|\\/)([a-zA-Z0-9._-]+)`)

type iconGCRequest struct {
	DryRun bool `json:"dryRun"`
}

type iconGCResponse struct {
	Success            bool  `json:"success"`
	DryRun             bool  `json:"dryRun"`
	ScannedFiles       int   `json:"scannedFiles"`
	ReferencedCount    int   `json:"referencedCount"`
	DeletedCount       int   `json:"deletedCount"`
	SkippedRecentCount int   `json:"skippedRecentCount"`
	FreedBytes         int64 `json:"freedBytes"`
	TotalBytes         int64 `json:"totalBytes"`
}

// CleanUnusedIconCache POST /api/admin/icon-cache/cleanup（管理员）
// 请求体 {"dryRun": true} 或查询参数 ?dryRun=1 只统计不删除。
func CleanUnusedIconCache(c *gin.Context) {
	if c.GetString("username") != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "Permission denied"})
		return
	}

	var req iconGCRequest
	if c.Query("dryRun") == "1" || strings.EqualFold(c.Query("dryRun"), "true") {
		req.DryRun = true
	}
	if c.Request != nil && c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid JSON payload"})
			return
		}
	}

	resp, err := runIconCacheGC(req.DryRun, time.Now())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to scan icon cache"})
		return
	}
	c.JSON(http.StatusOK, resp)
}

// collectReferencedIconCacheFiles 扫描所有可能引用 /icon-cache/ 的配置：
// 各用户文件、data.json、default.json、config_versions 快照、
// custom_scripts 与 memo 文件（顶层 data 目录的 JSON）。
func collectReferencedIconCacheFiles() map[string]struct{} {
	refs := make(map[string]struct{})
	scanFile := func(filePath string) {
		info, err := os.Stat(filePath)
		if err != nil || info.IsDir() || info.Size() == 0 || info.Size() > 32<<20 {
			return
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return
		}
		for _, m := range iconCacheRefPattern.FindAllSubmatch(data, -1) {
			if len(m) < 2 {
				continue
			}
			name := filepath.Base(string(m[1]))
			if name != "" && name != "." && name != ".." {
				refs[name] = struct{}{}
			}
		}
	}
	scanDir := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				scanFile(filepath.Join(dir, entry.Name()))
			}
		}
	}

	scanDir(config.UsersDir)
	scanDir(config.ConfigVersionsDir)
	if config.DataDir != "" {
		scanFile(filepath.Join(config.DataDir, "data.json"))
		scanFile(filepath.Join(config.DataDir, "custom_scripts.json"))
		// memo_*.json 等顶层文件
		if entries, err := os.ReadDir(config.DataDir); err == nil {
			for _, entry := range entries {
				if !entry.IsDir() && strings.HasPrefix(entry.Name(), "memo_") {
					scanFile(filepath.Join(config.DataDir, entry.Name()))
				}
			}
		}
	}
	if config.DefaultFile != "" {
		scanFile(config.DefaultFile)
	}
	return refs
}

func runIconCacheGC(dryRun bool, now time.Time) (iconGCResponse, error) {
	referenced := collectReferencedIconCacheFiles()
	entries, err := os.ReadDir(config.IconCacheDir)
	if err != nil {
		if os.IsNotExist(err) {
			return iconGCResponse{
				Success:         true,
				DryRun:          dryRun,
				ReferencedCount: len(referenced),
			}, nil
		}
		return iconGCResponse{}, err
	}

	resp := iconGCResponse{
		Success:         true,
		DryRun:          dryRun,
		ReferencedCount: len(referenced),
	}

	// 与 icon-cache 写入互斥，避免删掉正在写入的文件
	iconCacheWriteMu.Lock()
	defer iconCacheWriteMu.Unlock()
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}

		resp.ScannedFiles++
		resp.TotalBytes += info.Size()
		if _, inUse := referenced[name]; inUse {
			continue
		}
		if now.Sub(info.ModTime()) < iconCacheGCProtectionAge {
			resp.SkippedRecentCount++
			continue
		}

		if !dryRun {
			target := filepath.Join(config.IconCacheDir, name)
			if removeErr := os.Remove(target); removeErr != nil {
				continue
			}
		}
		resp.DeletedCount++
		resp.FreedBytes += info.Size()
	}

	return resp, nil
}
