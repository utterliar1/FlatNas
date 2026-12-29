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
// 协议相对 //host、无 scheme 的裸域名按相对路径原样保留，与既有行为一致）。
// javascript:/data:/vbscript:/file: 等一律返回 ""，调用方据此不渲染/不跳转。
export const safeHref = (input: unknown): string => {
  if (typeof input !== "string") return "";
  // 浏览器会忽略 scheme 中的 tab/换行等控制字符（如 "java\tscript:"），
  // 先剥掉全部 C0 控制字符与 DEL 再判定，避免绕过。
  const cleaned = input.replace(/[\u0000-\u001f\u007f]/g, "").trim();
  if (!cleaned) return "";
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
  });
};

/** 内联 SVG 图标净化（同上游 IconShape 的 svg profile）。 */
export const sanitizeSvg = (svg: unknown): string => {
  if (typeof svg !== "string" || !svg) return "";
  return DOMPurify.sanitize(svg, { USE_PROFILES: { svg: true, svgFilters: true } });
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
// 导出备份默认删除的密钥字段（任意层级）：天气私钥/高德 key/和风 token、
// 音乐等组件的账号密码与 token、组件级 apiKey 等。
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

const cloneJson = <T>(data: T): T =>
  data === undefined ? data : (JSON.parse(JSON.stringify(data)) as T);

/**
 * 返回脱敏后的深拷贝（不修改入参）：递归删除 SECRET_CONFIG_KEYS 字段；
 * 音乐组件 data 额外删除 username（账号）。qweatherProjectId/qweatherKeyId
 * 只是标识、无私钥不可用，予以保留，恢复备份时只需重填私钥。
 */
export const redactConfigSecrets = <T>(data: T): T => {
  const cloned = cloneJson(data);
  const walk = (node: unknown): void => {
    if (Array.isArray(node)) {
      node.forEach(walk);
      return;
    }
    if (!node || typeof node !== "object") return;
    const obj = node as Record<string, unknown>;
    for (const key of Object.keys(obj)) {
      if (SECRET_CONFIG_KEYS.has(key)) {
        delete obj[key];
      } else {
        walk(obj[key]);
      }
    }
    if (obj.type === "music" && obj.data && typeof obj.data === "object") {
      delete (obj.data as Record<string, unknown>).username;
    }
  };
  walk(cloned);
  return cloned;
};

// ─── 配置导入扫描/剥离 ───────────────────────────────────────────────────────
// 导入备份可能携带可执行内容（customJs、组件 js/html、iframe javascript:
// URL、SVG 图标脚本、备忘富文本脚本）。inspect 只报告不修改；
// sanitizeImportedConfig 按 keepExecutable 决定保留（用户已确认）或剥离。
// 无论哪种，customJsDisclaimerAgreed 一律重置为 false、顶层 password 删除，
// 使导入的自定义 JS 必须由用户在本机重新同意免责声明后才运行。

const EXECUTABLE_HTML_RE =
  /<\s*(script|iframe|object|embed|form|base|meta|link)\b|\son\w+\s*=|(?:href|src|action|xlink:href)\s*=\s*["']?\s*(?:javascript|vbscript|data\s*:\s*text)/i;

const IMPORT_URL_KEYS = new Set([
  "url",
  "lanUrl",
  "wanUrl",
  "link",
  "href",
  "apiUrl",
  "weatherApiUrl",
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
      if (IMPORT_URL_KEYS.has(key) && typeof value === "string" && value.trim()) {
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

    // 组件级可执行内容：data.js / data.html / 备忘富文本
    const widgetData = obj.data;
    if (typeof obj.type === "string" && widgetData && typeof widgetData === "object") {
      const d = widgetData as Record<string, unknown>;
      if (typeof d.js === "string" && d.js.trim()) {
        findings.add("widgetJs");
        if (strip) d.js = "";
      }
      if (typeof d.html === "string" && EXECUTABLE_HTML_RE.test(d.html)) {
        findings.add("widgetHtml");
        if (strip) d.html = sanitizeHtml(d.html);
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
