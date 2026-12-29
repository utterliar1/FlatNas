/**
 * 安全修复第二批（前端）回归测试：
 * - F7 safeHref 仅允许 http/https 与相对路径
 * - F5/F4/F3 DOMPurify 净化（自定义组件 HTML / SVG 图标 / 备忘富文本）
 * - F3 导出脱敏、F1/F3 导入扫描/剥离与 disclaimer 重置
 */
import { describe, it, expect } from "vitest";
import {
  safeHref,
  sanitizeHtml,
  sanitizeSvg,
  sanitizeMemoHtml,
  redactConfigSecrets,
  inspectImportedConfig,
  sanitizeImportedConfig,
} from "@/utils/security";

describe("safeHref", () => {
  it("放行 http/https 与相对路径、裸域名", () => {
    expect(safeHref("https://example.com/a?b=1")).toBe("https://example.com/a?b=1");
    expect(safeHref("http://192.168.1.1:8080/")).toBe("http://192.168.1.1:8080/");
    expect(safeHref("/proxy?url=x")).toBe("/proxy?url=x");
    expect(safeHref("#section")).toBe("#section");
    expect(safeHref("./page")).toBe("./page");
    expect(safeHref("example.com/path")).toBe("example.com/path");
    expect(safeHref("  https://example.com  ")).toBe("https://example.com");
  });

  it("拦截 javascript:/data:/vbscript:/file: 等危险 scheme", () => {
    expect(safeHref("javascript:alert(1)")).toBe("");
    expect(safeHref("JaVaScRiPt:alert(1)")).toBe("");
    expect(safeHref("  javascript:alert(1)")).toBe("");
    expect(safeHref("java\tscript:alert(1)")).toBe("");
    expect(safeHref("java\nscript:alert(1)")).toBe("");
    expect(safeHref("data:text/html,<script>alert(1)</script>")).toBe("");
    expect(safeHref("vbscript:msgbox(1)")).toBe("");
    expect(safeHref("file:///etc/passwd")).toBe("");
    expect(safeHref("mailto:a@example.com")).toBe("");
  });

  it("空值与非字符串返回空串", () => {
    expect(safeHref("")).toBe("");
    expect(safeHref("   ")).toBe("");
    expect(safeHref(undefined)).toBe("");
    expect(safeHref(null)).toBe("");
    expect(safeHref(42)).toBe("");
  });
});

describe("sanitizeHtml（CustomCssWidget）", () => {
  it("剥离 script、事件属性与 javascript: 链接，保留正常结构与交互元素", () => {
    const out = sanitizeHtml(
      '<div class="x" onclick="alert(1)"><script>alert(1)</script>' +
        '<a href="javascript:alert(1)">bad</a><a href="https://example.com">ok</a>' +
        '<button type="button">go</button><img src="x" onerror="alert(1)"></div>',
    );
    expect(out).not.toContain("<script");
    expect(out).not.toContain("onclick");
    expect(out).not.toContain("onerror");
    expect(out).not.toContain("javascript:");
    expect(out).toContain('href="https://example.com"');
    expect(out).toContain("<button");
    expect(out).toContain('class="x"');
  });

  it("target=_blank 链接补 rel=noopener noreferrer", () => {
    const out = sanitizeHtml('<a href="https://example.com" target="_blank">x</a>');
    expect(out).toContain('rel="noopener noreferrer"');
  });
});

describe("sanitizeSvg（IconShape）", () => {
  it("剥离 script/事件属性，保留图形元素", () => {
    const out = sanitizeSvg(
      '<svg viewBox="0 0 24 24" onload="alert(1)"><script>alert(1)</script>' +
        '<path d="M0 0h24v24H0z" fill="red"/><a xlink:href="javascript:alert(1)"><circle r="4"/></a></svg>',
    );
    expect(out).not.toContain("<script");
    expect(out).not.toContain("onload");
    expect(out).not.toContain("javascript:");
    expect(out).toContain("<path");
    expect(out).toContain("<circle");
  });
});

describe("sanitizeMemoHtml（备忘富文本）", () => {
  it("保留加粗/列表/标题/链接等正常格式", () => {
    const html =
      "<h1>标题</h1><p><b>粗</b> <i>斜</i> <a href=\"https://example.com\">链接</a></p>" +
      "<ul><li>一</li><li>二</li></ul><blockquote>引</blockquote><pre>code</pre>";
    const out = sanitizeMemoHtml(html);
    expect(out).toContain("<h1>标题</h1>");
    expect(out).toContain("<b>粗</b>");
    expect(out).toContain("<i>斜</i>");
    expect(out).toContain('href="https://example.com"');
    expect(out).toContain("<li>一</li>");
    expect(out).toContain("<blockquote>引</blockquote>");
    expect(out).toContain("<pre>code</pre>");
  });

  it("剥离 script/事件属性/javascript: 链接与 style", () => {
    const out = sanitizeMemoHtml(
      '<p style="position:fixed;inset:0" onclick="alert(1)">x</p>' +
        '<script>alert(1)</script><a href="javascript:alert(1)">bad</a>' +
        '<img src="x" onerror="alert(1)">',
    );
    expect(out).not.toContain("<script");
    expect(out).not.toContain("onclick");
    expect(out).not.toContain("onerror");
    expect(out).not.toContain("javascript:");
    expect(out).not.toContain("position:fixed");
    expect(out).toContain("<p>x</p>");
  });
});

const sampleBackup = () => ({
  items: [],
  groups: [{ id: "g1", title: "组", items: [{ id: "i1", title: "站", url: "https://example.com", icon: "", isPublic: true }] }],
  appConfig: {
    customTitle: "NAS",
    amapKey: "amap-secret",
    hefengJwt: "jwt-secret",
    qweatherProjectId: "proj-1",
    qweatherKeyId: "key-1",
    qweatherPrivateKey: "private-secret",
    customJs: "console.log(1)",
    customJsDisclaimerAgreed: true,
  },
  widgets: [
    { id: "w-music", type: "music", enable: true, isPublic: true, data: { apiUrl: "https://music.example.com", username: "alice", password: "pw", token: "tok" } },
    { id: "w-amap", type: "amap-weather", enable: true, isPublic: true, data: { city: "上海", apiKey: "widget-key" } },
  ],
  rssFeeds: [{ id: "r1", url: "https://example.com/feed", title: "f", enable: true, isPublic: true }],
});

describe("redactConfigSecrets（导出脱敏）", () => {
  it("删除天气/音乐等密钥字段，保留非密钥配置且不改入参", () => {
    const input = sampleBackup();
    const out = redactConfigSecrets(input) as ReturnType<typeof sampleBackup>;
    expect(out.appConfig.amapKey).toBeUndefined();
    expect(out.appConfig.hefengJwt).toBeUndefined();
    expect(out.appConfig.qweatherPrivateKey).toBeUndefined();
    // 标识类字段保留，恢复时只需重填私钥
    expect(out.appConfig.qweatherProjectId).toBe("proj-1");
    expect(out.appConfig.qweatherKeyId).toBe("key-1");
    expect(out.appConfig.customTitle).toBe("NAS");
    const music = out.widgets[0].data as Record<string, unknown>;
    expect(music.username).toBeUndefined();
    expect(music.password).toBeUndefined();
    expect(music.token).toBeUndefined();
    expect(music.apiUrl).toBe("https://music.example.com");
    expect((out.widgets[1].data as Record<string, unknown>).apiKey).toBeUndefined();
    // 入参不被修改
    expect(input.appConfig.qweatherPrivateKey).toBe("private-secret");
    expect(input.widgets[0].data.password).toBe("pw");
  });
});

const maliciousImport = () => ({
  password: "top-secret",
  appConfig: {
    customTitle: "x",
    customJs: "alert(1)",
    customJsList: [{ id: "s1", name: "s", content: "alert(2)", enable: true }],
    customJsDisclaimerAgreed: true,
    footerHtml: '<div onclick="alert(1)">f</div>',
  },
  groups: [
    {
      id: "g1",
      title: "组",
      items: [
        { id: "i1", title: "bad", url: "javascript:alert(1)", icon: '<svg onload="alert(1)"><path d="M0 0"/></svg>', isPublic: true },
        { id: "i2", title: "ok", url: "https://example.com", icon: "", isPublic: true },
      ],
    },
  ],
  widgets: [
    { id: "w1", type: "custom-css", enable: true, isPublic: true, data: { html: '<div onclick="alert(1)">hi</div>', js: "alert(3)", css: ".a{}" } },
    { id: "w2", type: "iframe", enable: true, isPublic: true, data: { url: "javascript:alert(1)", lanUrl: "http://192.168.1.2/" } },
    { id: "w3", type: "memo", enable: true, isPublic: true, data: { content: '<p onclick="alert(1)"><b>备忘</b></p>', mode: "rich" } },
  ],
});

describe("导入扫描/剥离（F1/F3）", () => {
  it("inspect 报告全部可执行类别且不改入参", () => {
    const input = maliciousImport();
    const findings = inspectImportedConfig(input);
    expect(findings).toEqual(
      expect.arrayContaining([
        "customJs",
        "customJsList",
        "footerHtml",
        "unsafeUrl",
        "svgIcon",
        "widgetJs",
        "widgetHtml",
        "memoHtml",
      ]),
    );
    expect(input.appConfig.customJs).toBe("alert(1)");
  });

  it("默认剥离：脚本清空、不安全 URL 清空、HTML/SVG/备忘净化、disclaimer 重置、顶层 password 删除", () => {
    const { data } = sanitizeImportedConfig(maliciousImport());
    const d = data as ReturnType<typeof maliciousImport>;
    expect((d as Record<string, unknown>).password).toBeUndefined();
    expect(d.appConfig.customJs).toBe("");
    expect(d.appConfig.customJsList[0].content).toBe("");
    expect(d.appConfig.customJsList[0].enable).toBe(false);
    expect(d.appConfig.customJsDisclaimerAgreed).toBe(false);
    expect(d.appConfig.footerHtml).not.toContain("onclick");
    expect(d.groups[0].items[0].url).toBe("");
    expect(d.groups[0].items[0].icon).not.toContain("onload");
    expect(d.groups[0].items[1].url).toBe("https://example.com");
    const custom = d.widgets[0].data as Record<string, string>;
    expect(custom.js).toBe("");
    expect(custom.html).not.toContain("onclick");
    expect(custom.css).toBe(".a{}");
    const iframe = d.widgets[1].data as Record<string, string>;
    expect(iframe.url).toBe("");
    expect(iframe.lanUrl).toBe("http://192.168.1.2/");
    const memo = d.widgets[2].data as Record<string, string>;
    expect(memo.content).not.toContain("onclick");
    expect(memo.content).toContain("<b>备忘</b>");
  });

  it("用户确认保留时脚本原样保留，但 disclaimer 仍重置、顶层 password 仍删除", () => {
    const { data, findings } = sanitizeImportedConfig(maliciousImport(), {
      keepExecutable: true,
    });
    const d = data as ReturnType<typeof maliciousImport>;
    expect(findings.length).toBeGreaterThan(0);
    expect(d.appConfig.customJs).toBe("alert(1)");
    expect((d.widgets[0].data as Record<string, string>).js).toBe("alert(3)");
    expect(d.appConfig.customJsDisclaimerAgreed).toBe(false);
    expect((d as Record<string, unknown>).password).toBeUndefined();
  });

  it("干净配置无 findings 且内容不变（仅 disclaimer 重置）", () => {
    const clean = {
      appConfig: { customTitle: "NAS", customJsDisclaimerAgreed: true },
      groups: [{ id: "g", title: "组", items: [{ id: "i", title: "站", url: "https://example.com", icon: "", isPublic: true }] }],
      widgets: [{ id: "w", type: "clock", enable: true, isPublic: true, data: {} }],
    };
    expect(inspectImportedConfig(clean)).toEqual([]);
    const { data } = sanitizeImportedConfig(clean);
    expect(data.groups[0].items[0].url).toBe("https://example.com");
    expect(data.appConfig.customJsDisclaimerAgreed).toBe(false);
  });
});
