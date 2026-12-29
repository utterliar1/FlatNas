package handlers

import (
	"encoding/json"
	"flatnasgo-backend/config"
	"flatnasgo-backend/utils"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	widgetCacheKindRSS     = "rss"
	widgetCacheKindHot     = "hot"
	widgetCacheKindWeather = "weather"
)

// maxWidgetCacheEntriesPerKind 每类缓存条目上限（H7）：未授权请求可任意
// 增殖键（任意城市/订阅 URL），无上限时 widget_cache.json 只增不减且
// 每次全量重写。超限时淘汰最旧条目。
const maxWidgetCacheEntriesPerKind = 500

type WidgetCacheItem struct {
	Data         interface{} `json:"data"`
	UpdatedAt    int64       `json:"updatedAt"` // Unix timestamp in ms
	TTL          int64       `json:"ttl"`       // Seconds
	SourceStatus string      `json:"sourceStatus"`
}

// WidgetCache manages the unified cache file
type WidgetCache struct {
	mu          sync.RWMutex
	filePath    string
	refreshLock sync.Mutex
	refreshing  map[string]bool
	// Structure: kind -> key -> item
	cache map[string]map[string]*WidgetCacheItem

	// 落盘合并：Set 高频时不每次全量写，300ms 窗口合并一次（H7 IO 放大）
	saveMu    sync.Mutex
	saveTimer *time.Timer
}

var sharedWidgetCache = &WidgetCache{
	cache:      make(map[string]map[string]*WidgetCacheItem),
	refreshing: make(map[string]bool),
}

func InitWidgetCache() {
	sharedWidgetCache.filePath = filepath.Join(config.DataDir, "widget_cache.json")
	sharedWidgetCache.load()
}

func (c *WidgetCache) load() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, err := os.Stat(c.filePath); os.IsNotExist(err) {
		return
	}
	// H8：缓存文件可能含订阅 URL 等敏感信息，收紧存量文件权限
	_ = os.Chmod(c.filePath, 0600)

	data, err := os.ReadFile(c.filePath)
	if err != nil {
		log.Printf("Failed to read widget cache: %v", err)
		return
	}

	if err := json.Unmarshal(data, &c.cache); err != nil {
		log.Printf("Failed to unmarshal widget cache: %v", err)
		return
	}
	if c.cache == nil {
		c.cache = make(map[string]map[string]*WidgetCacheItem)
	}

	// H8：旧版 weather 缓存键明文拼接 amapKey/qweatherPrivateKey，
	// 旧版 rss 键是完整订阅 URL（可能带 token）。新版键均以 v2: 开头
	// 且只含哈希；加载时丢弃旧键并立即回写，把明文密钥从磁盘抹掉。
	purged := 0
	for _, kind := range []string{widgetCacheKindWeather, widgetCacheKindRSS} {
		for key := range c.cache[kind] {
			if !strings.HasPrefix(key, "v2:") && !strings.Contains(key, "|v2:") {
				delete(c.cache[kind], key)
				purged++
			}
		}
	}
	if purged > 0 {
		log.Printf("Widget cache: purged %d legacy entries with plaintext keys", purged)
		// load 持有 c.mu，saveNow 只读 cache 快照需 RLock——此处直接同步写
		if raw, err := json.Marshal(c.cache); err == nil && c.filePath != "" {
			_ = utils.AtomicWriteFileWithMode(c.filePath, raw, 0600)
		}
	}
}

// scheduleSave 合并落盘：300ms 内多次 Set 只写一次。
func (c *WidgetCache) scheduleSave() {
	if c.filePath == "" {
		return
	}
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	if c.saveTimer != nil {
		return
	}
	c.saveTimer = time.AfterFunc(300*time.Millisecond, func() {
		c.saveMu.Lock()
		c.saveTimer = nil
		c.saveMu.Unlock()
		c.saveNow()
	})
}

// saveNow 原子写（临时文件+fsync+rename）且 0600（H8）。
func (c *WidgetCache) saveNow() {
	if c.filePath == "" {
		return
	}
	c.mu.RLock()
	data, err := json.Marshal(c.cache)
	c.mu.RUnlock()
	if err != nil {
		log.Printf("Failed to marshal widget cache: %v", err)
		return
	}
	if err := utils.AtomicWriteFileWithMode(c.filePath, data, 0600); err != nil {
		log.Printf("Failed to write widget cache: %v", err)
	}
}

// flushSave 立即落盘（测试用）。
func (c *WidgetCache) flushSave() {
	c.saveMu.Lock()
	if c.saveTimer != nil {
		c.saveTimer.Stop()
		c.saveTimer = nil
	}
	c.saveMu.Unlock()
	c.saveNow()
}

func (c *WidgetCache) Get(kind, key string, out interface{}) (bool, bool, *WidgetCacheItem, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	kindMap, ok := c.cache[kind]
	if !ok {
		return false, false, nil, nil
	}

	item, ok := kindMap[key]
	if !ok {
		return false, false, nil, nil
	}

	// Check TTL
	now := time.Now().UnixMilli()
	isFresh := (now - item.UpdatedAt) < (item.TTL * 1000)

	// Copy data to out using JSON roundtrip for simplicity and safety
	dataBytes, _ := json.Marshal(item.Data)
	if err := json.Unmarshal(dataBytes, out); err != nil {
		return true, isFresh, item, err
	}

	return true, isFresh, item, nil
}

func (c *WidgetCache) Set(kind, key string, data interface{}, ttl time.Duration, status string) error {
	c.mu.Lock()
	if c.cache[kind] == nil {
		c.cache[kind] = make(map[string]*WidgetCacheItem)
	}

	c.cache[kind][key] = &WidgetCacheItem{
		Data:         data,
		UpdatedAt:    time.Now().UnixMilli(),
		TTL:          int64(ttl.Seconds()),
		SourceStatus: status,
	}
	// 条目上限：淘汰最旧（刚写入的除外，其 UpdatedAt 最新不会被选中）
	for len(c.cache[kind]) > maxWidgetCacheEntriesPerKind {
		oldestKey := ""
		var oldestAt int64
		for k, item := range c.cache[kind] {
			if k == key {
				continue
			}
			if oldestKey == "" || item.UpdatedAt < oldestAt {
				oldestKey = k
				oldestAt = item.UpdatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(c.cache[kind], oldestKey)
	}
	c.mu.Unlock()

	c.scheduleSave()
	return nil
}

func (c *WidgetCache) MarkStatus(kind, key, status string) error {
	c.mu.Lock()
	if c.cache[kind] == nil || c.cache[kind][key] == nil {
		c.mu.Unlock()
		return nil
	}
	c.cache[kind][key].SourceStatus = status
	c.mu.Unlock()

	c.scheduleSave()
	return nil
}

func (c *WidgetCache) StartRefresh(tag string) bool {
	c.refreshLock.Lock()
	defer c.refreshLock.Unlock()

	if c.refreshing[tag] {
		return false
	}
	c.refreshing[tag] = true
	return true
}

func (c *WidgetCache) EndRefresh(tag string) {
	c.refreshLock.Lock()
	defer c.refreshLock.Unlock()
	delete(c.refreshing, tag)
}
