package models

type User struct {
	Username      string    `json:"username"`
	Password      string    `json:"password"` // Hashed
	AuthVersion   int64     `json:"authVersion,omitempty"`
	Groups        []Group   `json:"groups"`
	Widgets       []Widget  `json:"widgets"`
	AppConfig     AppConfig `json:"appConfig"`
	RssFeeds      []any     `json:"rssFeeds"`      // Simplified for now
	RssCategories []any     `json:"rssCategories"` // Simplified for now
}

type Group struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Items []Item `json:"items"`
}

type Item struct {
	ID              string  `json:"id"`
	Title           string  `json:"title"`
	Url             string  `json:"url"`
	LanUrl          string  `json:"lanUrl,omitempty"`
	Icon            string  `json:"icon"`
	Color           string  `json:"color,omitempty"`
	IsPublic        bool    `json:"isPublic"`
	ContainerID     string  `json:"containerId,omitempty"`
	ContainerName   string  `json:"containerName,omitempty"`
	BackgroundImage string  `json:"backgroundImage,omitempty"`
	BackgroundBlur  int     `json:"backgroundBlur,omitempty"`
	BackgroundMask  float64 `json:"backgroundMask,omitempty"`
	Description1    string  `json:"description1,omitempty"`
	Description2    string  `json:"description2,omitempty"`
	Description3    string  `json:"description3,omitempty"`
	TitleColor      string  `json:"titleColor,omitempty"`
	IconSize        int     `json:"iconSize,omitempty"`
	BackupUrls      []any   `json:"backupUrls,omitempty"`
	BackupLanUrls   []any   `json:"backupLanUrls,omitempty"`
	AlternateUrls   []any   `json:"alternateUrls,omitempty"`
}

type Widget struct {
	ID       string                  `json:"id"`
	Type     string                  `json:"type"`
	Enable   bool                    `json:"enable"`
	IsPublic bool                    `json:"isPublic"`
	Data     any                     `json:"data"` // Flexible
	Layouts  map[string]WidgetLayout `json:"layouts,omitempty"`
	X        float64                 `json:"x,omitempty"`
	Y        float64                 `json:"y,omitempty"`
	W        float64                 `json:"w,omitempty"`
	H        float64                 `json:"h,omitempty"`
	ColSpan  float64                 `json:"colSpan,omitempty"`
	RowSpan  float64                 `json:"rowSpan,omitempty"`
}

type WidgetLayout struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

type AppConfig struct {
	Background            string          `json:"background,omitempty"`
	MobileBackground      string          `json:"mobileBackground,omitempty"`
	WallpaperConfig       WallpaperConfig `json:"wallpaperConfig,omitempty"`
	MobileWallpaperConfig WallpaperConfig `json:"mobileWallpaperConfig,omitempty"`
	Theme                 string          `json:"theme,omitempty"`
	CustomCss             string          `json:"customCss,omitempty"`
	CustomJs              string          `json:"customJs,omitempty"`
}

type WallpaperConfig struct {
	Enabled     bool   `json:"enabled"`
	Type        string `json:"type"` // "api", "bing", "upload"
	Url         string `json:"url,omitempty"`
	LastUpdated int64  `json:"lastUpdated,omitempty"`
}

type SystemConfig struct {
	AuthMode string `json:"authMode"` // "single" or "multi"
	// 访问码（隐藏分组保护）：仅在服务端持久化与校验，任何对外响应都必须
	// 剔除该字段（GetSystemConfig / GetData 注入处已做脱敏，只暴露 hasAccessCode）。
	AccessCode string `json:"accessCode,omitempty"`
	// 解锁有效期（小时）：0 = 会话内有效（关闭浏览器即上锁，默认）；
	// >0 时解锁 Cookie 携带 Max-Age，且 TTL 变更会使旧 Cookie 失效。
	AccessUnlockTTL int `json:"accessUnlockTTL,omitempty"`
	// 是否开放自助注册：缺省 false（存量 system.json 无此字段时默认关闭）。
	// 单人/家庭自用实例不应开放注册——注册即获得 /proxy、文件传输等登录后能力。
	// 管理员可通过 POST /api/system-config {"allowRegister": true} 或直接编辑
	// system.json 重新开启；关闭不影响已有账号登录与管理员后台建号。
	AllowRegister bool `json:"allowRegister,omitempty"`
}

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type VisitorStats struct {
	TotalVisitors int64  `json:"totalVisitors"`
	TodayVisitors int64  `json:"todayVisitors"`
	LastVisitDate string `json:"lastVisitDate"` // YYYY-MM-DD
}

type TransferItem struct {
	ID        string        `json:"id"`
	Type      string        `json:"type"` // "text" or "file"
	Content   string        `json:"content,omitempty"`
	File      *TransferFile `json:"file,omitempty"`
	Timestamp int64         `json:"timestamp"`
	Sender    string        `json:"sender"`
}

type TransferFile struct {
	Name   string            `json:"name"`
	Size   int64             `json:"size"`
	Type   string            `json:"type"`
	Url    string            `json:"url"`
	Thumbs map[string]string `json:"thumbs,omitempty"`
}

type TransferData struct {
	Items []TransferItem `json:"items"`
}
