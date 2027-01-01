/**
 * 批次 B 前端回归测试：
 * - F-H2 iframe sandbox 严格隔离 / 兼容开关（访客不生效）
 * - F-H2 导入扫描 https iframe+useProxy、allowSameOrigin 报警与剥离
 * - F-H3 自定义 JS 本地同意（按设备、绑哈希、访客不执行）
 * - F-M5 CSRF 头注入（同源写请求才加）、存量 token 迁移/登录不落盘
 */
import { describe, it, expect, beforeEach, vi } from "vitest";
import { createPinia, setActivePinia } from "pinia";
import {
  iframeSandboxAttrs,
  buildIframeSrc,
  STRICT_IFRAME_SANDBOX,
} from "@/utils/iframeSandbox";
import { inspectImportedConfig, sanitizeImportedConfig } from "@/utils/security";
import {
  grantLocalConsent,
  revokeLocalConsent,
  shouldRunGlobalJs,
  shouldRunWidgetJsLocal,
  hasAnyLocalConsent,
} from "@/utils/customJsConsent";
import { withCsrfHeader } from "@/utils/runtimeUrls";
import { useAuthStore } from "@/stores/auth";

describe("iframe sandbox 隔离", () => {
  it("默认严格：无 allow-same-origin 及危险项，allow 最小", () => {
    const attrs = iframeSandboxAttrs(undefined, true);
    expect(attrs.compat).toBe(false);
    expect(attrs.sandbox).toBe(STRICT_IFRAME_SANDBOX);
    for (const bad of [
      "allow-same-origin",
      "allow-storage-access-by-user-activation",
      "allow-popups-to-escape-sandbox",
      "allow-top-navigation-by-user-activation",
      "allow-downloads",
      "allow-modals",
    ]) {
      expect(attrs.sandbox).not.toContain(bad);
    }
    for (const bad of ["camera", "microphone", "geolocation", "payment"]) {
      expect(attrs.allow).not.toContain(bad);
    }
  });

  it("兼容开关仅登录用户生效，访客永不", () => {
    expect(iframeSandboxAttrs(true, true).compat).toBe(true);
    expect(iframeSandboxAttrs(true, true).sandbox).toContain("allow-same-origin");
    const guest = iframeSandboxAttrs(true, false);
    expect(guest.compat).toBe(false);
    expect(guest.sandbox).not.toContain("allow-same-origin");
  });

  it("proxy URL：兼容模式才带 fn_same_origin=1", () => {
    expect(buildIframeSrc("https://example.com/a?b=1", true, false)).toBe(
      "/proxy?url=https%3A%2F%2Fexample.com%2Fa%3Fb%3D1",
    );
    expect(buildIframeSrc("https://example.com", true, true)).toContain("fn_same_origin=1");
    expect(buildIframeSrc("https://example.com", false, true)).toBe("https://example.com");
    expect(buildIframeSrc("", true, true)).toBe("");
  });
});

describe("导入扫描 iframe", () => {
  const input = () => ({
    widgets: [
      {
        id: "w1",
        type: "iframe",
        data: { url: "https://evil.example/", useProxy: true, allowSameOrigin: true },
      },
      {
        id: "w2",
        type: "iframe",
        data: { url: "https://ok.example/", useProxy: false },
      },
      {
        id: "w3",
        type: "iframe",
        data: { url: "http://192.168.1.5:8080/", useProxy: true },
      },
    ],
  });

  it("https iframe+useProxy 与 allowSameOrigin 报警", () => {
    const findings = inspectImportedConfig(input());
    expect(findings).toContain("iframeProxy");
    expect(findings).toContain("iframeSameOrigin");
  });

  it("剥离模式关掉 useProxy 与 allowSameOrigin，确认保留则原样", () => {
    const stripped = sanitizeImportedConfig(input()).data as ReturnType<typeof input>;
    expect(stripped.widgets[0].data.useProxy).toBe(false);
    expect(stripped.widgets[0].data.allowSameOrigin).toBe(false);
    // http 内网 iframe+useProxy 不报警、不剥离（既有合法用法）
    expect(stripped.widgets[2].data.useProxy).toBe(true);

    const kept = sanitizeImportedConfig(input(), { keepExecutable: true }).data as ReturnType<
      typeof input
    >;
    expect(kept.widgets[0].data.useProxy).toBe(true);
    expect(kept.widgets[0].data.allowSameOrigin).toBe(true);
  });
});

describe("自定义 JS 本地同意", () => {
  beforeEach(() => {
    localStorage.clear();
    revokeLocalConsent();
    localStorage.clear();
  });

  it("未同意不运行；同意后同脚本运行；脚本变更失效；访客永不", () => {
    const list = [{ id: "s1", name: "a", content: "console.log(1)", enable: true }];
    expect(shouldRunGlobalJs(true, "", list)).toBe(false);
    grantLocalConsent("", list, [{ id: "w1", data: { js: "widgetJs()" } }]);
    expect(hasAnyLocalConsent()).toBe(true);
    expect(shouldRunGlobalJs(true, "", list)).toBe(true);
    expect(shouldRunGlobalJs(false, "", list)).toBe(false);
    const changed = [{ id: "s1", name: "a", content: "console.log(2)", enable: true }];
    expect(shouldRunGlobalJs(true, "", changed)).toBe(false);
    expect(shouldRunWidgetJsLocal(true, "w1", "widgetJs()")).toBe(true);
    expect(shouldRunWidgetJsLocal(true, "w1", "evil()")).toBe(false);
    expect(shouldRunWidgetJsLocal(false, "w1", "widgetJs()")).toBe(false);
    expect(shouldRunWidgetJsLocal(true, "w2", "widgetJs()")).toBe(false);
  });

  it("撤销后不运行", () => {
    grantLocalConsent("legacy()", [], []);
    expect(shouldRunGlobalJs(true, "legacy()", [])).toBe(true);
    revokeLocalConsent();
    expect(shouldRunGlobalJs(true, "legacy()", [])).toBe(false);
    expect(hasAnyLocalConsent()).toBe(false);
  });
});

describe("CSRF 头注入", () => {
  it("同源写请求加头，读请求/跨源不加", () => {
    const origin = "https://nas.example";
    const h = withCsrfHeader("/api/save", "POST", { "Content-Type": "application/json" }, origin);
    expect(new Headers(h).get("X-Requested-With")).toBe("XMLHttpRequest");
    expect(withCsrfHeader("/api/data", "GET", undefined, origin)).toBeUndefined();
    const cross = withCsrfHeader("https://api.other.example/x", "POST", {}, origin);
    expect(new Headers(cross).get("X-Requested-With")).toBeNull();
    // 已有头不覆盖
    const existing = withCsrfHeader("/api/save", "DELETE", { "X-Requested-With": "custom" }, origin);
    expect(new Headers(existing).get("X-Requested-With")).toBe("custom");
  });
});

describe("auth store cookie 会话", () => {
  beforeEach(() => {
    localStorage.clear();
    setActivePinia(createPinia());
    vi.restoreAllMocks();
  });

  it("存量 token 换 cookie 后删除，登录态保持", async () => {
    localStorage.setItem("flat-nas-token", "legacy-token");
    localStorage.setItem("flat-nas-username", "alice");
    setActivePinia(createPinia());
    const fetchMock = vi.fn(async () =>
      new Response(JSON.stringify({ success: true, username: "alice" }), { status: 200 }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const auth = useAuthStore();
    expect(auth.isLogged).toBe(true);
    await auth.ensureSession();
    expect(fetchMock).toHaveBeenCalledWith(
      "/api/auth/session",
      expect.objectContaining({
        method: "POST",
        headers: expect.objectContaining({ Authorization: "Bearer legacy-token" }),
      }),
    );
    expect(localStorage.getItem("flat-nas-token")).toBeNull();
    expect(auth.isLogged).toBe(true);
    expect(auth.username).toBe("alice");
    expect(auth.getHeaders()["Authorization"]).toBeUndefined();
  });

  it("存量 token 过期（401）清回访客", async () => {
    localStorage.setItem("flat-nas-token", "expired");
    localStorage.setItem("flat-nas-username", "alice");
    setActivePinia(createPinia());
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("{}", { status: 401 })),
    );
    const auth = useAuthStore();
    await auth.ensureSession();
    expect(auth.isLogged).toBe(false);
    expect(localStorage.getItem("flat-nas-token")).toBeNull();
    expect(localStorage.getItem("flat-nas-username")).toBeNull();
  });

  it("登录不把 token 写进 localStorage", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        new Response(JSON.stringify({ success: true, token: "secret", username: "alice" }), {
          status: 200,
        }),
      ),
    );
    const auth = useAuthStore();
    await auth.login("alice", "pw");
    expect(auth.isLogged).toBe(true);
    expect(localStorage.getItem("flat-nas-token")).toBeNull();
    expect(localStorage.getItem("flat-nas-username")).toBe("alice");
  });

  it("登出调用服务端并清本地", async () => {
    localStorage.setItem("flat-nas-username", "alice");
    setActivePinia(createPinia());
    const fetchMock = vi.fn(async () => new Response("{}", { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    const auth = useAuthStore();
    await auth.logout();
    expect(fetchMock).toHaveBeenCalledWith("/api/logout", expect.objectContaining({ method: "POST" }));
    expect(auth.isLogged).toBe(false);
    expect(localStorage.getItem("flat-nas-username")).toBeNull();
  });
});
