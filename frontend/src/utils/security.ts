import DOMPurify from "dompurify";

export const internalWhitelist = [
  "localhost",
  "127.0.0.1",
  "192.168.",
  "10.",
  "172.16.",
  // Note: 172.16.0.0/12 is covered by regex in function
];

export const isInternalDomain = (urlStr: string, customWhitelist: string = "") => {
  try {
    // Handle URLs without protocol for parsing
    const u = new URL(urlStr.startsWith("http") ? urlStr : `https://${urlStr}`);
    const h = u.hostname;

    // Whitelist check
    if (h === "localhost") return true;
    if (h.startsWith("127.")) return true;
    if (h.startsWith("192.168.")) return true;
    if (h.startsWith("10.")) return true;
    // 172.16.0.0 - 172.31.255.255
    if (/^172\.(1[6-9]|2[0-9]|3[0-1])\./.test(h)) return true;

    // Custom Whitelist
    if (customWhitelist) {
      const list = customWhitelist
        .split("\n")
        .map((s) => s.trim())
        .filter(Boolean);
      for (const item of list) {
        if (h.includes(item)) return true;
      }
    }

    return false;
  } catch {
    return false;
  }
};

export const processSecurityUrl = (targetUrl: string): string => {
  // Force HTTPS and Absolute URL
  if (targetUrl.startsWith("http://")) {
    targetUrl = targetUrl.replace("http://", "https://");
  } else if (!targetUrl.startsWith("https://")) {
    targetUrl = `https://${targetUrl}`;
  }

  // Encode URL (Requirement: encodeURIComponent logic, applied via encodeURI for full URL safety)
  return encodeURI(targetUrl);
};


// ─── safeHref ────────────────────────────────────────────────────────────────
// 仅允许 http/https 绝对链接与相对路径（/path、./、../、#frag、?query、
// 无 scheme 的裸域名按相对路径原样保留，与既有行为一致）。
// 协议相对 //host、/\host、\\host 一律拦截（开放重定向伪装，批次 A 顺手项）：
// 看似相对路径实则跳外站，正常书签应写全 https://。
// javascript:/data:/vbscript:/file: 等一律返回 ""，调用方据此不渲染/不跳转。
export const safeHref = (input: unknown): string => {
  if (typeof input !== "string") return "";
  // 浏览器会忽略 scheme 中的 tab/换行等控制字符（如 "java\tscript:"），
  // 先剥掉全部 C0 控制字符与 DEL 再判定，避免绕过。
  const cleaned = input.replace(/[\u0000-\u001f\u007f]/g, "").trim();
  if (!cleaned) return "";
  if (/^(\/\/|\/\\|\\\\)/.test(cleaned)) return "";
  const schemeMatch = /^([a-zA-Z][a-zA-Z0-9+.-]*):/.exec(cleaned);
  if (!schemeMatch) return cleaned; // 相对路径 / 裸域名
  const scheme = schemeMatch[1].toLowerCase();
  return scheme === "http" || scheme === "https" ? cleaned : "";
};

/** 经 safeHref 校验后在新标签页打开；不安全链接直接忽略。返回是否已打开。 */
export const openSafeUrl = (input: unknown): boolean => {
  const url = safeHref(input);
  if (!url) return false;
  window.open(url, "_blank", "noopener,noreferrer");
  return true;
};

// ─── 同源校验（F-H1）────────────────────────────────────────────────────────
// 配置里可写的 endpoint（壁纸 API 等）若被导入配置改成外站，带主 JWT 的
// fetch 会把 token 外发。规则：相对/同源才附 Authorization；跨源请求照常
// 发出（公开 API 壁纸源仍可用）但不带 token。
export const isSameOriginUrl = (input: unknown, origin?: string): boolean => {
  if (typeof input !== "string") return false;
  const cleaned = input.replace(/[\u0000-\u001f\u007f]/g, "").trim();
  if (!cleaned) return false;
  const base = origin || (typeof window !== "undefined" ? window.location.origin : "http://localhost");
  // 协议相对 //host 按跨源处理（除非与当前 origin 完全一致）
  try {
    const u = new URL(cleaned, base);
    if (u.protocol !== "http:" && u.protocol !== "https:") return false;
    return u.origin === new URL(base).origin;
  } catch {
    return false;
  }
};

/** 跨源时剥掉 Authorization 头（返回新对象，不改入参）。 */
export const headersForUrl = (
  url: unknown,
  headers: Record<string, string>,
  origin?: string,
): Record<string, string> => {
  if (isSameOriginUrl(url, origin)) return { ...headers };
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(headers)) {
    const lower = k.toLowerCase();
    // Authorization 不外发；X-Requested-With 跨源会触发 CORS 预检，一并剥掉
    if (lower !== "authorization" && lower !== "x-requested-with") out[k] = v;
  }
  return out;
};

// ─── URL 内嵌凭据剥离（F-M2/N3 前端侧）─────────────────────────────────────
const SENSITIVE_QUERY_KEYS = new Set([
  "key", "api_key", "apikey", "auth", "authorization", "sig",
  "signature", "access_token", "password", "passwd",
]);

const isSensitiveQueryKey = (key: string): boolean => {
  const lower = key.toLowerCase();
  return (
    SENSITIVE_QUERY_KEYS.has(lower) ||
    lower.includes("token") ||
    lower.includes("secret")
  );
};

/**
 * 去掉 URL 的 userinfo 与敏感 query 参数，保留其余部分原样
 * （含 searchEngines 的 {q} 占位符，不做 URL 重编码）。
 * 非 URL 字符串原样返回。
 */
export const stripUrlCredentials = (raw: unknown): string => {
  if (typeof raw !== "string") return "";
  let s = raw.trim();
  if (!s) return s;
  // userinfo: scheme://user:pass@host
  const schemeIdx = s.indexOf("://");
  if (schemeIdx >= 0) {
    const rest = s.slice(schemeIdx + 3);
    const at = rest.lastIndexOf("@");
    const slash = rest.search(/[/?#]/);
    if (at >= 0 && (slash < 0 || at < slash)) {
      s = s.slice(0, schemeIdx + 3) + rest.slice(at + 1);
    }
  }
  const qIdx = s.indexOf("?");
  if (qIdx < 0) return s;
  const hashIdx = s.indexOf("#", qIdx);
  const query = hashIdx >= 0 ? s.slice(qIdx + 1, hashIdx) : s.slice(qIdx + 1);
  const hash = hashIdx >= 0 ? s.slice(hashIdx) : "";
  if (!query) return s;
  const kept = query.split("&").filter((pair) => {
    if (!pair) return false;
    const eq = pair.indexOf("=");
    const key = eq >= 0 ? pair.slice(0, eq) : pair;
    let decoded = key;
    try { decoded = decodeURIComponent(key); } catch { /* keep raw */ }
    return !isSensitiveQueryKey(decoded);
  });
  return s.slice(0, qIdx) + (kept.length ? "?" + kept.join("&") : "") + hash;
};

// ─── DOMPurify 净化 ──────────────────────────────────────────────────────────
// target="_blank" 的链接统一补 rel="noopener noreferrer"（作用于全部净化调用）。
let relHookInstalled = false;
const installRelHook = () => {
  if (relHookInstalled) return;
  relHookInstalled = true;
  DOMPurify.addHook("afterSanitizeAttributes", (node) => {
    if (node.tagName === "A" && node.getAttribute("target") === "_blank") {
      node.setAttribute("rel", "noopener noreferrer");
    }
    // F-H4：密码输入框是钓鱼表单核心面，净化后一律降级为普通文本框
    // （form/action 已 FORBID，无提交目标；再去掉 password 类型防仿冒登录框）。
    if (node.tagName === "INPUT" && (node.getAttribute("type") || "").toLowerCase() === "password") {
      node.setAttribute("type", "text");
      node.removeAttribute("value");
    }
  });
};
installRelHook();

/**
 * 自定义组件 HTML（CustomCssWidget）净化：DOMPurify 默认配置（同上游 2.0.3），
 * 额外放行 button/input/select/textarea/option，使依赖组件 JS 驱动的
 * 交互式自定义组件不被破坏；事件属性与 javascript: 链接仍被剥离。
 */
export const sanitizeHtml = (html: unknown): string => {
  if (typeof html !== "string" || !html) return "";
  return DOMPurify.sanitize(html, {
    ADD_TAGS: ["button", "input", "select", "textarea", "option"],
    ADD_ATTR: ["type", "placeholder", "value", "name", "checked", "disabled", "selected", "target", "rel"],
    // F-H4：禁止 form/style 及表单提交面。导入剥离后仍保留
    // <form action>+password 的钓鱼表单是旧问题；正常自定义组件的
    // button/input 交互不受影响（样式走组件 CSS，不走内联 style）。
    FORBID_TAGS: ["form", "style", "iframe", "object", "embed", "base", "meta", "link"],
    FORBID_ATTR: ["style", "action", "formaction", "xlink:href"],
  });
};

/**
 * 内联 SVG 图标净化（svg profile + F-M1 收紧）：禁止 style（@import/
 * 属性选择器外泄）、a（外链跳转）、image（外部资源加载）。
 * 正常图标的 path/circle/rect/gradient 等图形元素不受影响。
 */
export const sanitizeSvg = (svg: unknown): string => {
  if (typeof svg !== "string" || !svg) return "";
  return DOMPurify.sanitize(svg, {
    USE_PROFILES: { svg: true, svgFilters: true },
    FORBID_TAGS: ["style", "a", "image", "foreignObject", "script"],
    FORBID_ATTR: ["style"],
  });
};

const MEMO_ALLOWED_TAGS = [
  "p", "br", "div", "span", "b", "strong", "i", "em", "u", "s", "strike", "del", "ins",
  "ul", "ol", "li", "h1", "h2", "h3", "h4", "h5", "h6",
  "blockquote", "pre", "code", "a", "img", "hr",
  "table", "thead", "tbody", "tfoot", "tr", "td", "th", "sub", "sup", "small", "mark",
];
const MEMO_ALLOWED_ATTR = [
  "href", "title", "target", "rel", "src", "alt", "width", "height", "colspan", "rowspan",
];

/**
 * 备忘富文本净化：保留加粗/斜体/列表/标题/引用/代码/链接/图片等正常格式，
 * 链接协议走 DOMPurify 白名单（http/https/mailto/tel 与相对路径，
 * javascript:/data:text/html 等被剥离）。不保留 style/class，避免粘贴来源
 * 的定位样式做 UI 覆盖；正文与结构不受影响。
 */
export const sanitizeMemoHtml = (html: unknown): string => {
  if (typeof html !== "string" || !html) return "";
  return DOMPurify.sanitize(html, {
    ALLOWED_TAGS: MEMO_ALLOWED_TAGS,
    ALLOWED_ATTR: MEMO_ALLOWED_ATTR,
  });
};

// ─── 配置导出脱敏 ────────────────────────────────────────────────────────────
// 导出备份默认删除的密钥字段（任意层级，键名大小写/分隔符变体一并识别）：
// 天气私钥/高德 key/和风 token、音乐等组件的账号密码与 token、组件级
// apiKey、authVersion 等。F-M2 补漏：URL 型字段值内嵌凭据剥离、
// userProfile 整删、键名变体（musicToken/api_secret 等含 token/secret/
// password/apikey/privatekey 的键）。
export const SECRET_CONFIG_KEYS = new Set([
  "password",
  "token",
  "authToken",
  "refreshToken",
  "accessCode",
  "secret",
  "clientSecret",
  "privateKey",
  "apiKey",
  "amapKey",
  "hefengJwt",
  "qweatherPrivateKey",
]);

const normalizeSecretKey = (key: string): string =>
  key.toLowerCase().replace(/[_\-\s]/g, "");

const SECRET_KEY_NORMALIZED = new Set([
  "password", "passwd", "token", "authtoken", "refreshtoken", "accesstoken",
  "sessiontoken", "accesscode", "secret", "clientsecret", "apisecret",
  "privatekey", "apikey", "amapkey", "hefengjwt", "qweatherprivatekey",
  "authversion", "credential", "credentials", "userprofile",
]);

const isSecretExportKey = (key: string): boolean => {
  const n = normalizeSecretKey(key);
  if (SECRET_KEY_NORMALIZED.has(n)) return true;
  return (
    n.includes("token") ||
    n.includes("secret") ||
    n.includes("password") ||
    n.endsWith("apikey") ||
    n.endsWith("privatekey")
  );
};

// 值内嵌凭据的 URL 型字段：导出时剥 userinfo/query token 但保留地址本身。
// lanUrl/backupLanUrls 同样只剥凭据、保留内网地址——导出首要用途是自己
// 备份恢复，整删会让恢复后内网书签全坏；代价是分享备份仍暴露内网拓扑，
// 导出确认框已提示脱敏，分享前应知悉（取舍见 DEPLOY-NOTES-BATCHA）。
const EXPORT_URL_KEYS = new Set([
  "url", "backupurls", "backuplanurls", "lanurl", "wanurl", "icon",
  "apiurl", "weatherapiurl", "urltemplate", "href", "link", "src", "avatar",
  "background", "mobilebackground", "backgroundimage",
  "wallpaperapipclist", "wallpaperapipcupload", "wallpaperapipcdeletebase",
  "wallpaperpcimagebase", "wallpaperapimobilelist", "wallpaperapimobileupload",
  "wallpaperapimobiledeletebase", "wallpapermobileimagebase",
]);

const cloneJson = <T>(data: T): T =>
  data === undefined ? data : (JSON.parse(JSON.stringify(data)) as T);

/**
 * 返回脱敏后的深拷贝（不修改入参）：递归删除密钥字段（含变体键名与
 * userProfile）；URL 型字段剥内嵌凭据（rssFeeds、wallpaperApi*、
 * weatherApiUrl、searchEngines.urlTemplate、书签 url/backupUrls/icon、
 * lanUrl 等）；音乐组件 data 额外删除 username。
 * qweatherProjectId/qweatherKeyId 只是标识、无私钥不可用，予以保留，
 * 恢复备份时只需重填私钥。customJs/customCss 保留（自己恢复需要；
 * 其中硬编码的密钥无法可靠识别，导入侧扫描负责拦截他人配置）。
 */
export const redactConfigSecrets = <T>(data: T): T => {
  const cloned = cloneJson(data);
  const walk = (node: unknown, parentKey: string): void => {
    if (Array.isArray(node)) {
      node.forEach((item, i) => {
        if (typeof item === "string" && EXPORT_URL_KEYS.has(parentKey.toLowerCase())) {
          node[i] = stripUrlCredentials(item);
        } else {
          walk(item, parentKey);
        }
      });
      return;
    }
    if (!node || typeof node !== "object") return;
    const obj = node as Record<string, unknown>;
    for (const key of Object.keys(obj)) {
      if (isSecretExportKey(key)) {
        delete obj[key];
      } else if (typeof obj[key] === "string" && EXPORT_URL_KEYS.has(key.toLowerCase())) {
        obj[key] = stripUrlCredentials(obj[key] as string);
      } else {
        walk(obj[key], key);
      }
    }
    if (obj.type === "music" && obj.data && typeof obj.data === "object") {
      delete (obj.data as Record<string, unknown>).username;
    }
  };
  walk(cloned, "");
  return cloned;
};

// ─── 配置导入扫描/剥离 ───────────────────────────────────────────────────────
// 导入备份可能携带可执行内容（customJs/customCss、组件 js/css/html、
// iframe javascript: URL、SVG 图标脚本、备忘富文本脚本、跨源壁纸
// endpoint）。inspect 只报告不修改；
// sanitizeImportedConfig 按 keepExecutable 决定保留（用户已确认）或剥离。
// 无论哪种，customJsDisclaimerAgreed 一律重置为 false、顶层 password 删除，
// 使导入的自定义 JS 必须由用户在本机重新同意免责声明后才运行。

const EXECUTABLE_HTML_RE =
  /<\s*(script|iframe|object|embed|form|base|meta|link|style)\b|\son\w+\s*=|\sstyle\s*=|@import\b|(?:href|src|action|xlink:href)\s*=\s*["']?\s*(?:javascript|vbscript|data\s*:\s*text)/i;

// 壁纸 endpoint 8 字段（F-H1）：跨源值导入时必须经用户确认，
// 剥离时重置为同源默认路径。运行时跨源请求不带 Authorization（headersForUrl）。
export const WALLPAPER_ENDPOINT_DEFAULTS: Record<string, string> = {
  wallpaperApiPcList: "/api/backgrounds",
  wallpaperApiPcUpload: "/api/backgrounds/upload",
  wallpaperApiPcDeleteBase: "/api/backgrounds",
  wallpaperPcImageBase: "/backgrounds",
  wallpaperApiMobileList: "/api/mobile_backgrounds",
  wallpaperApiMobileUpload: "/api/mobile_backgrounds/upload",
  wallpaperApiMobileDeleteBase: "/api/mobile_backgrounds",
  wallpaperMobileImageBase: "/mobile_backgrounds",
};

const IMPORT_URL_KEYS = new Set([
  "url",
  "lanUrl",
  "wanUrl",
  "link",
  "href",
  "apiUrl",
  "weatherApiUrl",
  "urlTemplate",
  ...Object.keys(WALLPAPER_ENDPOINT_DEFAULTS),
]);

export interface ImportSanitizeResult<T> {
  data: T;
  /** 命中的可执行内容类别（去重），如 "customJs"、"widgetJs"、"unsafeUrl" */
  findings: string[];
}

const processImportedConfig = <T>(data: T, strip: boolean): ImportSanitizeResult<T> => {
  const cloned = cloneJson(data);
  const findings = new Set<string>();

  const walk = (node: unknown, isTopLevel: boolean): void => {
    if (Array.isArray(node)) {
      node.forEach((item) => walk(item, false));
      return;
    }
    if (!node || typeof node !== "object") return;
    const obj = node as Record<string, unknown>;

    if (isTopLevel && "password" in obj) delete obj.password;

    for (const key of Object.keys(obj)) {
      const value = obj[key];

      if (key === "customJsDisclaimerAgreed") {
        obj[key] = false;
        continue;
      }
      if (key === "customJs" && typeof value === "string" && value.trim()) {
        findings.add("customJs");
        if (strip) obj[key] = "";
        continue;
      }
      if (key === "customJsList" && Array.isArray(value)) {
        for (const entry of value) {
          if (entry && typeof entry === "object") {
            const script = entry as Record<string, unknown>;
            if (typeof script.content === "string" && script.content.trim()) {
              findings.add("customJsList");
              if (strip) {
                script.content = "";
                script.enable = false;
              }
            }
          }
        }
        continue;
      }
      // F-H4：全局 CSS 同样是可执行面（@import/fixed 劫持/属性外泄），
      // 导入扫描纳入 customCss/customCssList，确认才保留、否则剥离。
      if (key === "customCss" && typeof value === "string" && value.trim()) {
        findings.add("customCss");
        if (strip) obj[key] = "";
        continue;
      }
      if (key === "customCssList" && Array.isArray(value)) {
        for (const entry of value) {
          if (entry && typeof entry === "object") {
            const style = entry as Record<string, unknown>;
            if (typeof style.content === "string" && style.content.trim()) {
              findings.add("customCssList");
              if (strip) {
                style.content = "";
                style.enable = false;
              }
            }
          }
        }
        continue;
      }
      if (key in WALLPAPER_ENDPOINT_DEFAULTS && typeof value === "string" && value.trim()) {
        if (!safeHref(value)) {
          findings.add("unsafeUrl");
          if (strip) obj[key] = WALLPAPER_ENDPOINT_DEFAULTS[key];
          continue;
        }
        // 跨源 endpoint：确认才保留（保留后运行时也不带 token）
        if (!isSameOriginUrl(value)) {
          findings.add("wallpaperEndpoint");
          if (strip) obj[key] = WALLPAPER_ENDPOINT_DEFAULTS[key];
          continue;
        }
      } else if (IMPORT_URL_KEYS.has(key) && typeof value === "string" && value.trim()) {
        if (!safeHref(value)) {
          findings.add("unsafeUrl");
          if (strip) obj[key] = "";
          continue;
        }
      }
      if (
        key === "icon" &&
        typeof value === "string" &&
        value.trim().startsWith("<svg") &&
        EXECUTABLE_HTML_RE.test(value)
      ) {
        findings.add("svgIcon");
        if (strip) obj[key] = sanitizeSvg(value);
        continue;
      }
      if (key === "footerHtml" && typeof value === "string" && EXECUTABLE_HTML_RE.test(value)) {
        findings.add("footerHtml");
        if (strip) obj[key] = sanitizeHtml(value);
        continue;
      }
      walk(value, false);
    }

    // 组件级可执行内容：data.js / data.css / data.html / 备忘富文本
    const widgetData = obj.data;
    if (typeof obj.type === "string" && widgetData && typeof widgetData === "object") {
      const d = widgetData as Record<string, unknown>;
      if (typeof d.js === "string" && d.js.trim()) {
        findings.add("widgetJs");
        if (strip) d.js = "";
      }
      // F-H4：组件 CSS 虽经 scopeCss 作用域化，@import 等仍可外发/劫持，
      // 与组件 JS 同等对待：确认才保留。
      if (typeof d.css === "string" && d.css.trim()) {
        findings.add("widgetCss");
        if (strip) d.css = "";
      }
      if (typeof d.html === "string" && EXECUTABLE_HTML_RE.test(d.html)) {
        findings.add("widgetHtml");
        if (strip) d.html = sanitizeHtml(d.html);
      }
      // 批次 B（F-H2）：iframe 代理与同源兼容开关导入风险。
      // https iframe + useProxy 会经本站代理加载外部页（严格隔离下
      // 已是 opaque origin，但仍是外部内容进驻组件），必须提示确认；
      // allowSameOrigin=true 等于把同源身份交给内嵌页，导入时强制
      // 报警，剥离模式一律关掉（访客/导入配置不得默认开启）。
      if (obj.type === "iframe") {
        const iframeUrl = [d.url, d.wanUrl, d.lanUrl].find(
          (v) => typeof v === "string" && v.trim(),
        ) as string | undefined;
        if (d.useProxy === true && iframeUrl && /^https:\/\//i.test(iframeUrl.trim())) {
          findings.add("iframeProxy");
          if (strip) d.useProxy = false;
        }
        if (d.allowSameOrigin === true) {
          findings.add("iframeSameOrigin");
          if (strip) d.allowSameOrigin = false;
        }
      }
      if (obj.type === "memo") {
        for (const memoKey of ["content", "rich"] as const) {
          const memoVal = d[memoKey];
          if (typeof memoVal === "string" && EXECUTABLE_HTML_RE.test(memoVal)) {
            findings.add("memoHtml");
            if (strip) d[memoKey] = sanitizeMemoHtml(memoVal);
          }
        }
      }
    }
  };

  walk(cloned, true);
  return { data: cloned, findings: [...findings] };
};

/** 只扫描导入数据中的可执行内容类别，不修改入参。 */
export const inspectImportedConfig = (data: unknown): string[] =>
  processImportedConfig(data, false).findings;

/**
 * 处理导入数据：返回深拷贝。keepExecutable=false（默认）剥离全部可执行
 * 内容；true 表示用户已确认保留脚本（但 disclaimer 仍重置、顶层
 * password 仍删除，渲染层 safeHref/DOMPurify 仍会拦截 javascript: 链接）。
 */
export const sanitizeImportedConfig = <T>(
  data: T,
  opts: { keepExecutable?: boolean } = {},
): ImportSanitizeResult<T> => processImportedConfig(data, !opts.keepExecutable);
