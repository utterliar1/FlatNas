package handlers

import (
	"fmt"
	"net/http"
	"net/url"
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

// 引用形式补全（N13）：/icon-cache/<name>、相对 icon-cache/<name>、
// JSON 转义 \/icon-cache\/<name>、URL 编码 %2Ficon-cache%2F<name>、
// icon-cache%2F<name>；文件名本身的 URL 编码在收集时再解码一次。
var iconCacheRefPattern = regexp.MustCompile(`(?:^|[/\\"'\s]|%2[fF])icon-cache(?:/|\\/|%2[fF])([a-zA-Z0-9._%-]+)`)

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
func collectReferencedIconCacheFiles() (map[string]struct{}, error) {
	refs := make(map[string]struct{})
	// N13：扫描不完整（配置文件超限/不可读）时返回错误让 GC 整体放弃，
	// 绝不基于残缺引用集删图标。文件不存在是正常情况，不算错误。
	scanFile := func(filePath string) error {
		info, err := os.Stat(filePath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.IsDir() || info.Size() == 0 {
			return nil
		}
		if info.Size() > 32<<20 {
			return fmt.Errorf("config file too large to scan: %s", filePath)
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		for _, m := range iconCacheRefPattern.FindAllSubmatch(data, -1) {
			if len(m) < 2 {
				continue
			}
			name := filepath.Base(string(m[1]))
			if decoded, derr := url.PathUnescape(name); derr == nil {
				name = filepath.Base(decoded)
			}
			if name != "" && name != "." && name != ".." {
				refs[name] = struct{}{}
			}
		}
		return nil
	}
	scanDir := func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				if err := scanFile(filepath.Join(dir, entry.Name())); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := scanDir(config.UsersDir); err != nil {
		return nil, err
	}
	if err := scanDir(config.ConfigVersionsDir); err != nil {
		return nil, err
	}
	if config.DataDir != "" {
		if err := scanFile(filepath.Join(config.DataDir, "data.json")); err != nil {
			return nil, err
		}
		if err := scanFile(filepath.Join(config.DataDir, "custom_scripts.json")); err != nil {
			return nil, err
		}
		// memo_*.json 等顶层文件
		if entries, err := os.ReadDir(config.DataDir); err == nil {
			for _, entry := range entries {
				if !entry.IsDir() && strings.HasPrefix(entry.Name(), "memo_") {
					if err := scanFile(filepath.Join(config.DataDir, entry.Name())); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if config.DefaultFile != "" {
		if err := scanFile(config.DefaultFile); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

func runIconCacheGC(dryRun bool, now time.Time) (iconGCResponse, error) {
	// N13：先取锁再扫描引用。saveDataMu 挡住扫描后新保存的配置引用、
	// memoFileMu 挡住 memo 引用、iconCacheWriteMu 挡住图标写入，
	// 三者覆盖「引用产生」的全部路径，消除先扫后锁的竞态窗口。
	saveDataMu.Lock()
	defer saveDataMu.Unlock()
	memoFileMu.Lock()
	defer memoFileMu.Unlock()
	iconCacheWriteMu.Lock()
	defer iconCacheWriteMu.Unlock()

	referenced, err := collectReferencedIconCacheFiles()
	if err != nil {
		return iconGCResponse{}, err
	}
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
