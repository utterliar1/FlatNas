package handlers

import (
	"flatnasgo-backend/config"
	"flatnasgo-backend/models"
	"flatnasgo-backend/utils"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// H7：visitor/track 是未授权写盘接口。旧实现每请求一次原子写+fsync，
// 可被刷成 IO 放大。现在计数先在内存合并，至多每 visitorFlushInterval
// 或累计 visitorFlushBatch 次才落盘一次；响应仍返回实时计数。
// 代价：进程被 kill 时最多丢失一个合并窗口内的计数（统计类数据可接受）。
const (
	visitorFlushInterval = 5 * time.Second
	visitorFlushBatch    = 20
)

type visitorTracker struct {
	mu         sync.Mutex
	loaded     bool
	stats      models.VisitorStats
	pending    int
	flushTimer *time.Timer
	// filePathOverride 仅测试用；为空时用 config.DataDir/visitors.json
	filePathOverride string
}

var sharedVisitorTracker = &visitorTracker{}

func (t *visitorTracker) filePath() string {
	if t.filePathOverride != "" {
		return t.filePathOverride
	}
	return filepath.Join(config.DataDir, "visitors.json")
}

// track 记一次访问并返回最新统计。落盘被合并延迟，不阻塞响应。
func (t *visitorTracker) track(now time.Time) models.VisitorStats {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.loaded {
		var stats models.VisitorStats
		if err := utils.ReadJSON(t.filePath(), &stats); err != nil {
			stats = models.VisitorStats{LastVisitDate: now.Format("2006-01-02")}
		}
		t.stats = stats
		t.loaded = true
	}

	today := now.Format("2006-01-02")
	if t.stats.LastVisitDate != today {
		t.stats.TodayVisitors = 0
		t.stats.LastVisitDate = today
	}
	t.stats.TotalVisitors++
	t.stats.TodayVisitors++
	t.pending++

	if t.pending >= visitorFlushBatch {
		t.flushLocked()
	} else if t.flushTimer == nil {
		t.flushTimer = time.AfterFunc(visitorFlushInterval, func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.flushTimer = nil
			t.flushLocked()
		})
	}
	return t.stats
}

// flushLocked 落盘并清 pending。调用方须持有 t.mu。
func (t *visitorTracker) flushLocked() {
	if t.pending == 0 {
		return
	}
	if err := utils.WriteJSON(t.filePath(), t.stats); err == nil {
		t.pending = 0
	}
	// 写失败保留 pending，下个窗口重试，不丢计数
}

// flushNow 立即落盘（测试与优雅停机用）。
func (t *visitorTracker) flushNow() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.flushTimer != nil {
		t.flushTimer.Stop()
		t.flushTimer = nil
	}
	t.flushLocked()
}

func TrackVisitor(c *gin.Context) {
	stats := sharedVisitorTracker.track(time.Now())
	c.JSON(http.StatusOK, gin.H{
		"success":       true,
		"totalVisitors": stats.TotalVisitors,
		"todayVisitors": stats.TodayVisitors,
	})
}
