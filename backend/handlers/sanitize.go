package handlers

import (
	"encoding/json"
	"net/url"
	"strings"
)

// 本文件集中处理「向低信任接收方下发配置」时的脱敏（H5 默认模板、H9 访客视图）。
// 原则一律白名单构造：只复制明确列出的字段，未来新增的顶层/appConfig 字段
// 默认不外泄，而不是靠黑名单逐个追赶新密钥字段。

// secretConfigKeys 是任何情况下都不应进入默认模板/访客响应的密钥类字段名。
// appConfig 白名单已默认排除它们，这里再做递归兜底（widget data、分组条目等
// 嵌套结构里也可能藏 apiKey/password/token）。
var secretConfigKeys = map[string]struct{}{
	"password":                 {},
	"amapkey":                  {},
	"qweatherprojectid":        {},
	"qweatherkeyid":            {},
	"qweatherprivatekey":       {},
	"hefengjwt":                {},
	"apikey":                   {},
	"api_key":                  {},
	"privatekey":               {},
	"private_key":              {},
	"secret":                   {},
	"secretkey":                {},
	"secret_key":               {},
	"token":                    {},
	"accesstoken":              {},
	"access_token":             {},
	"refreshtoken":             {},
	"authversion":              {},
	"accesscode":               {},
	"userprofile":              {},
	"lanurl":                   {},
	"backuplanurls":            {},
	"lanhost":                  {},
	"customjs":                 {},
	"customjslist":             {},
	"customjsdisclaimeragreed": {},
	"customcss":                {},
	"customcsslist":            {},
}

// isSecretConfigKey 大小写不敏感地判断字段名是否属于密钥/脚本/内网地址类。
func isSecretConfigKey(key string) bool {
	_, ok := secretConfigKeys[strings.ToLower(strings.TrimSpace(key))]
	return ok
}

// deepCopyJSONValue 通过 JSON 往返深拷贝任意 JSON 值，避免脱敏时改动
// 调用方仍在使用的原始 map（GetData 的缓存、SaveDefault 的源数据等）。
func deepCopyJSONValue(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out interface{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func deepCopyMap(src map[string]interface{}) map[string]interface{} {
	if src == nil {
		return map[string]interface{}{}
	}
	if copied, ok := deepCopyJSONValue(src).(map[string]interface{}); ok {
		return copied
	}
	return map[string]interface{}{}
}

// urlCredentialKeys 是值可能内嵌凭据（userinfo / query token）的 URL 型字段名。
// N3：脱敏不能只删密钥键名，书签 url/backupUrls/icon、searchEngines 的
// urlTemplate、wallpaperConfig.url、壁纸 endpoint 等值内嵌凭据一并剥离。
var urlCredentialKeys = map[string]struct{}{
	"url": {}, "backupurls": {}, "icon": {}, "urltemplate": {},
	"href": {}, "link": {}, "apiurl": {}, "weatherapiurl": {},
	"background": {}, "mobilebackground": {}, "backgroundimage": {},
	"wallpaperapipclist":   {},
	"wallpaperapipcupload": {}, "wallpaperapipcdeletebase": {},
	"wallpaperpcimagebase": {}, "wallpaperapimobilelist": {},
	"wallpaperapimobileupload": {}, "wallpaperapimobiledeletebase": {},
	"wallpapermobileimagebase": {}, "src": {}, "avatar": {},
}

// stripURLCredentials 去掉 URL 的 userinfo 与敏感 query 参数；
// 非 URL 字符串（SVG 图标、相对路径无 query 等）原样返回。
func stripURLCredentials(raw string) string {
	if !strings.Contains(raw, "://") && !strings.Contains(raw, "?") {
		return raw
	}
	return stripSensitiveURLParams(stripURLUserinfo(raw))
}

// stripSecretFieldsRecursively 就地删除嵌套结构中的密钥类字段，
// 并剥离 URL 型字段值内嵌的凭据（入参应为副本）。
func stripSecretFieldsRecursively(value interface{}) {
	stripSecretFieldsInner(value, "")
}

func stripSecretFieldsInner(value interface{}, parentKey string) {
	switch v := value.(type) {
	case map[string]interface{}:
		for k, item := range v {
			if isSecretConfigKey(k) {
				delete(v, k)
				continue
			}
			if s, ok := item.(string); ok {
				if _, isURL := urlCredentialKeys[strings.ToLower(k)]; isURL {
					v[k] = stripURLCredentials(s)
					continue
				}
			}
			stripSecretFieldsInner(item, k)
		}
	case []interface{}:
		for i, item := range v {
			if s, ok := item.(string); ok {
				if _, isURL := urlCredentialKeys[strings.ToLower(parentKey)]; isURL {
					v[i] = stripURLCredentials(s)
					continue
				}
			}
			stripSecretFieldsInner(item, parentKey)
		}
	}
}

// guestAppConfigKeys 访客渲染实际需要的 appConfig 字段（对照前端 types.ts
// AppConfig 与 GridPanel/AppSidebar/App.vue 的访客可见渲染路径核对）。
// 明确不包含：customJs/customCss（含 List 与免责声明标记）、amapKey、
// qweather*/hefengJwt、weatherApiUrl（可带密钥参数）、internalDomains/
// networkRules/networkPresets/latency*（内网拓扑）、wallpaperApi*Upload/
// DeleteBase（写接口地址）、autoSaveDelay 等纯登录态设置。
var guestAppConfigKeys = []string{
	"background", "mobileBackground", "solidBackgroundColor",
	"enableMobileWallpaper", "pcRotation", "pcRotationInterval", "pcRotationMode",
	"mobileRotation", "mobileRotationInterval", "mobileRotationMode",
	"wallpaperConfig", "mobileWallpaperConfig",
	"deviceMode", "widgetAreaSize", "widgetAreaCols", "widgetAreaRows",
	"webGroupPagination", "webGroupPaginationDisableFlip",
	"backgroundBlur", "backgroundMask", "mobileBackgroundBlur", "mobileBackgroundMask",
	"daylightModeEnabled", "daylightMask", "weatherEffectEnabled",
	"customTitle", "titleAlign", "titleSize", "titleColor",
	"cardLayout", "cardSize", "gridGap", "cardBgColor", "cardTitleColor",
	"cardBorderColor", "showCardBackground", "iconShape", "iconSize",
	"searchEngines", "defaultSearchEngine", "rememberLastEngine",
	"groupTitleColor", "groupGap", "autoPlayMusic",
	"showFooterStats", "footerHtml", "footerHeight", "footerWidth",
	"footerMarginBottom", "footerFontSize",
	"weatherSource",
	"pcWallpaperOrder", "mobileWallpaperOrder",
	"sidebarViewMode", "empireMode", "mouseHoverEffect", "autoUltrawide",
	"hideHeaderOnMobile", "locale",
	// 壁纸列表/图片基址是访客轮换壁纸要用的只读地址；上传/删除基址不下发。
	"wallpaperApiPcList", "wallpaperPcImageBase",
	"wallpaperApiMobileList", "wallpaperMobileImageBase",
}

// templateAppConfigKeys 默认模板允许携带的 appConfig 字段：访客白名单 +
// 新用户开箱即用的非敏感偏好。密钥与自定义脚本一律不进模板——管理员的
// amapKey/qweatherPrivateKey/customJs 被复制给每个新注册用户正是 H5 的问题。
// 注意 customCss/customJs 也不进模板：它们是可执行内容，模板分发等于
// 把管理员的脚本种到所有新账号（且免责声明标记会一并绕过确认）。
var templateAppConfigKeys = func() []string {
	keys := append([]string{}, guestAppConfigKeys...)
	keys = append(keys,
		"autoSaveDelay",
		"wallpaperApiPcUpload", "wallpaperApiPcDeleteBase",
		"wallpaperApiMobileUpload", "wallpaperApiMobileDeleteBase",
	)
	return keys
}()

func pickWhitelistedKeys(src map[string]interface{}, keys []string) map[string]interface{} {
	out := make(map[string]interface{}, len(keys))
	if src == nil {
		return out
	}
	for _, k := range keys {
		if v, ok := src[k]; ok {
			out[k] = deepCopyJSONValue(v)
		}
	}
	return out
}

// groupWhitelistKeys / itemWhitelistKeys：分组与书签条目的访客/模板可见字段
// （对照 types.ts NavGroup/NavItem）。lanUrl/backupLanUrls 不在列；
// shared/protected 标记本身不下发给访客（protected 分组已整体剔除，
// shared 对访客无意义），模板则需单独处理（见 sanitizeGroupsForTemplate）。
var groupWhitelistKeys = []string{
	"id", "title", "icon", "isPublic", "titleColor", "preset",
	"cardLayout", "iconShape", "cardBgColor", "cardTitleColor", "cardTitleSize",
	"showCardBackground", "backgroundImage", "backgroundBlur", "backgroundMask",
	"autoHideTitle", "gridGap", "cardSize", "gap", "minWidth", "height", "iconSize",
	"mobileColumns", "mobileGridGap", "mobileCardSize", "mobileIconSize",
}

var itemWhitelistKeys = []string{
	"id", "title", "url", "backupUrls", "icon",
	"description1", "description2", "description3",
	"color", "titleColor", "isPublic",
	"backgroundImage", "backgroundBlur", "backgroundMask", "iconSize",
	"containerId", "containerName",
	// allowRestart/allowStop 是容器控制开关，访客/新用户模板不需要。
}

// sanitizeGroupWhitelist 把一个分组收敛为白名单字段；items 由调用方
// 先按可见性过滤后传入（访客只留 isPublic 条目）。
func sanitizeGroupWhitelist(group map[string]interface{}, items []interface{}) map[string]interface{} {
	out := pickWhitelistedKeys(group, groupWhitelistKeys)
	if items == nil {
		items = []interface{}{}
	}
	out["items"] = items
	return out
}

func sanitizeItemWhitelist(item map[string]interface{}) map[string]interface{} {
	out := pickWhitelistedKeys(item, itemWhitelistKeys)
	// N3：书签 url/backupUrls/icon 内嵌 userinfo/query token 剥离
	// （访客、模板、共享分组三条下发路径共用此处）。
	stripSecretFieldsRecursively(out)
	return out
}

// widgetWhitelistKeys：WidgetConfig 的结构字段。data 是各组件自有结构，
// 无法逐类型白名单，改走递归密钥剥离 + 危险组件类型特殊处理。
var widgetWhitelistKeys = []string{
	"id", "type", "enable", "colSpan", "rowSpan", "x", "y", "w", "h",
	"isPublic", "hideOnMobile", "opacity", "textColor", "layouts",
	"widgetVersion", "collapsed", "editing", "dragging",
}

// sanitizeWidgetForGuest 收敛一个公开组件的访客视图：
//   - 结构字段白名单；
//   - data 深拷贝后递归剥离密钥类字段（音乐账号 password/token、
//     天气 apiKey、lanUrl 等）；
//   - customCss 类组件的 data 含 html/css/js 可执行内容，访客不下发
//     （与 appConfig.customJs/customCss 不下发同一原则）；
//   - memo 组件内容是管理员私人备忘，即便被标 isPublic 也不下发正文，
//     只保留空壳避免布局塌陷。
func sanitizeWidgetForGuest(widget map[string]interface{}) map[string]interface{} {
	out := pickWhitelistedKeys(widget, widgetWhitelistKeys)
	wType, _ := widget["type"].(string)
	switch strings.ToLower(strings.TrimSpace(wType)) {
	case "customcss", "custom-css", "customhtml":
		out["data"] = map[string]interface{}{}
	case "memo":
		out["data"] = map[string]interface{}{"content": "", "server_ts": float64(0), "mode": "simple"}
	default:
		if data, ok := widget["data"]; ok {
			copied := deepCopyJSONValue(data)
			stripSecretFieldsRecursively(copied)
			// 音乐组件的账号标识不下发给访客（userProfile 已在密钥键名内）。
			if strings.EqualFold(strings.TrimSpace(wType), "music") {
				if dm, ok := copied.(map[string]interface{}); ok {
					delete(dm, "username")
				}
			}
			out["data"] = copied
		}
	}
	return out
}

// templateSafeWidgetTypes 是模板可保留 data 的组件类型白名单（N3）：
// 仅纯展示偏好类（时钟样式、日历样式、热榜类型等）。todo/bookmarks/
// iframe/music/memo/custom-css/file-transfer/rss/countdown/countup/
// status-monitor/ip/div-card 及未知类型一律清空 data——待办文本、书签、
// iframe 目标、音乐账号/队列、倒计时标题等私人内容不得种到新账号。
var templateSafeWidgetTypes = map[string]struct{}{
	"clock": {}, "calendar": {}, "calculator": {}, "hot": {},
	"search": {}, "quote": {}, "weather": {}, "clockweather": {},
	"amap-weather": {}, "player": {}, "sidebar": {},
}

// sanitizeWidgetForTemplate 模板版：按类型白名单保留 data，
// 其余清空（保留结构字段使布局不塌陷，新用户自行填充）。
func sanitizeWidgetForTemplate(widget map[string]interface{}) map[string]interface{} {
	out := pickWhitelistedKeys(widget, widgetWhitelistKeys)
	wType := strings.ToLower(strings.TrimSpace(func() string { s, _ := widget["type"].(string); return s }()))
	if wType == "memo" {
		out["data"] = map[string]interface{}{"content": "", "server_ts": float64(0), "mode": "simple"}
		return out
	}
	if _, safe := templateSafeWidgetTypes[wType]; !safe {
		out["data"] = map[string]interface{}{}
		return out
	}
	if data, ok := widget["data"]; ok {
		copied := deepCopyJSONValue(data)
		stripSecretFieldsRecursively(copied)
		// 天气类组件的城市是管理员位置信息，模板不带（新用户自行设置）。
		if dm, ok := copied.(map[string]interface{}); ok {
			delete(dm, "city")
			delete(dm, "location")
		}
		out["data"] = copied
	}
	return out
}

// sanitizeGroupsForGuest 只保留含公开条目的分组，条目与分组均白名单化。
// protected 分组默认剔除；仅当请求已通过访问码解锁（includeProtected）
// 时才下发其公开条目（与修复前「解锁后访客可见隐藏分组」行为一致），
// 且不下发 protected/shared 标记本身。
func sanitizeGroupsForGuest(raw interface{}, includeProtected bool) []interface{} {
	groups, _ := raw.([]interface{})
	out := []interface{}{}
	for _, g := range groups {
		gm, ok := g.(map[string]interface{})
		if !ok {
			continue
		}
		if p, _ := gm["protected"].(bool); p && !includeProtected {
			continue
		}
		items, _ := gm["items"].([]interface{})
		publicItems := []interface{}{}
		for _, item := range items {
			im, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if isPublic, _ := im["isPublic"].(bool); isPublic {
				publicItems = append(publicItems, sanitizeItemWhitelist(im))
			}
		}
		if len(publicItems) == 0 {
			continue
		}
		out = append(out, sanitizeGroupWhitelist(gm, publicItems))
	}
	return out
}

// sanitizeGroupsForTemplate 模板分组：剔除 protected 与 shared 分组
// （H5：隐藏分组与共享分组不进模板，否则新用户直接拿到隐藏书签、
// 且 shared 标记会污染新账号自己的分组语义），其余分组保留全部条目
// 但条目白名单化（去掉 lanUrl 等内网地址）。
func sanitizeGroupsForTemplate(raw interface{}) []interface{} {
	groups, _ := raw.([]interface{})
	out := []interface{}{}
	for _, g := range groups {
		gm, ok := g.(map[string]interface{})
		if !ok {
			continue
		}
		if p, _ := gm["protected"].(bool); p {
			continue
		}
		if s, _ := gm["shared"].(bool); s {
			continue
		}
		items, _ := gm["items"].([]interface{})
		cleanItems := []interface{}{}
		for _, item := range items {
			if im, ok := item.(map[string]interface{}); ok {
				cleanItems = append(cleanItems, sanitizeItemWhitelist(im))
			}
		}
		out = append(out, sanitizeGroupWhitelist(gm, cleanItems))
	}
	return out
}

func sanitizeWidgets(raw interface{}, forTemplate bool) []interface{} {
	widgets, _ := raw.([]interface{})
	out := []interface{}{}
	for _, w := range widgets {
		wm, ok := w.(map[string]interface{})
		if !ok {
			continue
		}
		if !forTemplate {
			if isPublic, _ := wm["isPublic"].(bool); !isPublic {
				continue
			}
			out = append(out, sanitizeWidgetForGuest(wm))
		} else {
			out = append(out, sanitizeWidgetForTemplate(wm))
		}
	}
	return out
}

// sanitizeRssFeedsForGuest 访客只拿到「公开且启用」的订阅源，且仅保留
// RssWidget 渲染必需字段。非公开订阅（可能带 token 的 URL）不下发；
// 公开订阅的 URL 是访客拉取 /api/rss 的必需参数，管理员标记 isPublic
// 即视为同意公开该地址。
func sanitizeRssFeedsForGuest(raw interface{}) []interface{} {
	feeds, _ := raw.([]interface{})
	out := []interface{}{}
	for _, f := range feeds {
		fm, ok := f.(map[string]interface{})
		if !ok {
			continue
		}
		isPublic, _ := fm["isPublic"].(bool)
		enabled, _ := fm["enable"].(bool)
		if !isPublic || !enabled {
			continue
		}
		clean := pickWhitelistedKeys(fm, []string{"id", "url", "title", "category", "tags", "enable", "isPublic"})
		if u, ok := clean["url"].(string); ok {
			clean["url"] = stripURLCredentials(u)
		}
		out = append(out, clean)
	}
	return out
}

// sanitizeRssFeedsForTemplate 模板订阅源：保留全部条目但只留结构字段，
// 并剥离 URL 中可能内嵌的 userinfo（https://user:pass@host/...）。
func sanitizeRssFeedsForTemplate(raw interface{}) []interface{} {
	feeds, _ := raw.([]interface{})
	out := []interface{}{}
	for _, f := range feeds {
		fm, ok := f.(map[string]interface{})
		if !ok {
			continue
		}
		clean := pickWhitelistedKeys(fm, []string{"id", "url", "title", "category", "tags", "enable", "isPublic"})
		if u, ok := clean["url"].(string); ok {
			clean["url"] = stripSensitiveURLParams(stripURLUserinfo(u))
		}
		out = append(out, clean)
	}
	return out
}

// stripSensitiveURLParams 去掉 URL query 中的 token/key/secret 等敏感参数
// （模板分发给新用户时，带 token 的订阅地址等于把凭据发出去）。
func stripSensitiveURLParams(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.RawQuery == "" {
		return raw
	}
	q := parsed.Query()
	changed := false
	for key := range q {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "token") || strings.Contains(lower, "secret") ||
			strings.Contains(lower, "password") || strings.Contains(lower, "passwd") ||
			lower == "key" || lower == "api_key" || lower == "apikey" ||
			lower == "auth" || lower == "authorization" || lower == "sig" ||
			lower == "signature" || lower == "access_token" {
			q.Del(key)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func stripURLUserinfo(raw string) string {
	s := strings.TrimSpace(raw)
	schemeIdx := strings.Index(s, "://")
	if schemeIdx < 0 {
		return s
	}
	rest := s[schemeIdx+3:]
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return s
	}
	// @ 必须出现在第一个 / ? # 之前才算 userinfo 分隔符
	if slash := strings.IndexAny(rest, "/?#"); slash >= 0 && at > slash {
		return s
	}
	return s[:schemeIdx+3] + rest[at+1:]
}

// sanitizeSharedGroups 共享分组下发给其他登录用户前的白名单化：
// 整组共享意味着条目全下发（不看 isPublic），但 lanUrl 等内网地址
// 与未知字段不下发；保留 shared/protected 标记供前端过滤与只读渲染。
func sanitizeSharedGroups(raw []interface{}) []interface{} {
	out := []interface{}{}
	for _, g := range raw {
		gm, ok := g.(map[string]interface{})
		if !ok {
			continue
		}
		items, _ := gm["items"].([]interface{})
		cleanItems := []interface{}{}
		for _, item := range items {
			if im, ok := item.(map[string]interface{}); ok {
				cleanItems = append(cleanItems, sanitizeItemWhitelist(im))
			}
		}
		clean := sanitizeGroupWhitelist(gm, cleanItems)
		clean["shared"] = true
		clean["readonly"] = true
		if p, _ := gm["protected"].(bool); p {
			clean["protected"] = true
		}
		out = append(out, clean)
	}
	return out
}

// buildGuestDataView 以白名单方式构造访客 /api/data 响应（H9）。
// 只下发：username/version（前端角色判定与缓存键依赖，见 sync.ts
// detectResponseRole：缺失会把访客响应误判并丢弃）、groups（公开条目）、
// widgets（公开组件，data 已脱敏）、appConfig（访客白名单）、
// rssFeeds（公开启用源）、rssCategories（空数组占位，前端期望数组）、
// groupOrder（仅 id 列表，无敏感信息，访客混排渲染要用）。
// systemConfig 由 GetData 另行注入（已脱敏）。
// customJs/customCss 等显式置空：前端把 appConfig 与本地缓存合并，
// 缺失字段会让旧缓存里的脚本残留生效，置空才能覆盖清除。
func buildGuestDataView(userData map[string]interface{}, includeProtected bool) map[string]interface{} {
	appConfig, _ := userData["appConfig"].(map[string]interface{})
	cleanApp := pickWhitelistedKeys(appConfig, guestAppConfigKeys)
	stripSecretFieldsRecursively(cleanApp)
	// 置空必须在递归剥离之后，否则空值字段会被当作密钥键删掉，
	// 前端合并本地缓存时旧脚本残留无法被覆盖清除。
	cleanApp["customJs"] = ""
	cleanApp["customJsList"] = []interface{}{}
	cleanApp["customJsDisclaimerAgreed"] = false
	cleanApp["customCss"] = ""
	cleanApp["customCssList"] = []interface{}{}

	out := map[string]interface{}{
		"username":      "admin",
		"version":       normalizeVersion(userData["version"]),
		"groups":        sanitizeGroupsForGuest(userData["groups"], includeProtected),
		"widgets":       sanitizeWidgets(userData["widgets"], false),
		"appConfig":     cleanApp,
		"rssFeeds":      sanitizeRssFeedsForGuest(userData["rssFeeds"]),
		"rssCategories": []interface{}{},
	}
	if order, ok := userData["groupOrder"].([]interface{}); ok {
		kept := map[string]struct{}{}
		for _, g := range out["groups"].([]interface{}) {
			if gm, ok := g.(map[string]interface{}); ok {
				if id, _ := gm["id"].(string); id != "" {
					kept[id] = struct{}{}
				}
			}
		}
		cleanOrder := []interface{}{}
		for _, v := range order {
			if s, ok := v.(string); ok {
				if _, ok := kept[s]; ok && len(cleanOrder) < 500 {
					cleanOrder = append(cleanOrder, s)
				}
			}
		}
		out["groupOrder"] = cleanOrder
	}
	return out
}

// buildDefaultTemplate 以白名单方式从管理员数据构造默认模板（H5）。
// 只保留 groups/widgets/appConfig/rssFeeds/rssCategories/groupOrder，
// 且各自脱敏；password/username/authVersion/created_at 等一律不进。
func buildDefaultTemplate(userData map[string]interface{}) map[string]interface{} {
	appConfig, _ := userData["appConfig"].(map[string]interface{})
	cleanApp := pickWhitelistedKeys(appConfig, templateAppConfigKeys)
	stripSecretFieldsRecursively(cleanApp)

	out := map[string]interface{}{
		"groups":        sanitizeGroupsForTemplate(userData["groups"]),
		"widgets":       sanitizeWidgets(userData["widgets"], true),
		"appConfig":     cleanApp,
		"rssFeeds":      sanitizeRssFeedsForTemplate(userData["rssFeeds"]),
		"rssCategories": sanitizeRssCategoriesForTemplate(userData["rssCategories"]),
		"version":       int64(0),
	}
	if order, ok := userData["groupOrder"].([]interface{}); ok {
		// groupOrder 可能引用已被剔除的 protected/shared 分组 id，
		// 只保留仍在模板分组中的 id，避免新账号拿到隐藏分组 id。
		kept := map[string]struct{}{}
		for _, g := range out["groups"].([]interface{}) {
			if gm, ok := g.(map[string]interface{}); ok {
				if id, _ := gm["id"].(string); id != "" {
					kept[id] = struct{}{}
				}
			}
		}
		cleanOrder := []interface{}{}
		for _, v := range order {
			if s, ok := v.(string); ok {
				if _, ok := kept[s]; ok && len(cleanOrder) < 500 {
					cleanOrder = append(cleanOrder, s)
				}
			}
		}
		out["groupOrder"] = cleanOrder
	}
	return out
}

func sanitizeRssCategoriesForTemplate(raw interface{}) []interface{} {
	cats, _ := raw.([]interface{})
	out := []interface{}{}
	for _, c := range cats {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		clean := pickWhitelistedKeys(cm, []string{"id", "name"})
		clean["feeds"] = sanitizeRssFeedsForTemplate(cm["feeds"])
		out = append(out, clean)
	}
	return out
}

// sanitizeTemplateForNewUser 对「已存在的 default.json」再做一遍脱敏后
// 才复制给新用户（H5 纵深防御）：存量模板可能是在修复前保存的、
// 仍含管理员密钥/protected 分组，initUserFile 不能原样复制。
// 返回可直接并入新用户文件的字段集。
func sanitizeTemplateForNewUser(defaultData map[string]interface{}) map[string]interface{} {
	if defaultData == nil {
		return map[string]interface{}{}
	}
	return buildDefaultTemplate(defaultData)
}
