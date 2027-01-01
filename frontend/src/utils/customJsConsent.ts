// 批次 B（F-H3 止血）：自定义 JS 同意改本地按设备存储。
//
// 旧实现把 disclaimer 同意标记存 appConfig 服务端同步：管理员在一台
// 设备同意后，访客页（及其他设备）也执行 customJs/组件 JS。
// 新实现：同意只存本机 localStorage，且绑定脚本内容哈希——脚本被
// 导入/同步/篡改后哈希变化，必须在本机重新同意才运行；访客永不
// 执行（调用方同时校验 isLogged）。服务端 appConfig 里的
// customJsDisclaimerAgreed 字段保留兼容但不再作为执行依据。

import { ref } from "vue";

const CONSENT_KEY = "flat-nas-custom-js-consent-v1";

interface ConsentRecord {
  global?: string;
  widgets?: Record<string, string>;
}

/** 同意状态变化计数，供 watch 响应（grant/revoke 时递增）。 */
export const customJsConsentVersion = ref(0);

// cyrb53 双种子哈希：足够把同意绑定到确切脚本内容（防导入脚本
// 冒用既有同意需构造双哈希碰撞），同步计算不阻塞渲染。
const hashString = (input: string): string => {
  const cyrb = (seed: number): number => {
    let h1 = 0xdeadbeef ^ seed;
    let h2 = 0x41c6ce57 ^ seed;
    for (let i = 0; i < input.length; i++) {
      const ch = input.charCodeAt(i);
      h1 = Math.imul(h1 ^ ch, 2654435761);
      h2 = Math.imul(h2 ^ ch, 1597334677);
    }
    h1 = Math.imul(h1 ^ (h1 >>> 16), 2246822507) ^ Math.imul(h2 ^ (h2 >>> 13), 3266489909);
    h2 = Math.imul(h2 ^ (h2 >>> 16), 2246822507) ^ Math.imul(h1 ^ (h1 >>> 13), 3266489909);
    return 4294967296 * (2097151 & h2) + (h1 >>> 0);
  };
  return `${cyrb(0).toString(36)}.${cyrb(0x9e3779b9).toString(36)}`;
};

export interface GlobalScriptLike {
  content?: unknown;
  enable?: unknown;
  useProxy?: unknown;
}

/** 全局脚本集哈希：customJsList 优先（与 App 执行逻辑一致），否则 legacy customJs。 */
export const globalScriptsHash = (
  customJs: unknown,
  customJsList: unknown,
): string => {
  if (Array.isArray(customJsList) && customJsList.length > 0) {
    const parts = (customJsList as GlobalScriptLike[])
      .filter((s) => s && s.enable && typeof s.content === "string" && s.content.trim())
      .map((s) => `${s.useProxy ? "proxy" : "direct"}\x00${s.content}`);
    return hashString(parts.join("\x01"));
  }
  const legacy = typeof customJs === "string" ? customJs.trim() : "";
  return hashString(legacy);
};

export const widgetScriptHash = (src: unknown): string =>
  hashString(typeof src === "string" ? src.trim() : "");

const readRecord = (): ConsentRecord => {
  try {
    const raw = localStorage.getItem(CONSENT_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw) as ConsentRecord;
    return parsed && typeof parsed === "object" ? parsed : {};
  } catch {
    return {};
  }
};

const writeRecord = (record: ConsentRecord) => {
  try {
    localStorage.setItem(CONSENT_KEY, JSON.stringify(record));
  } catch {
    // 存储不可用时同意不持久化，脚本保持不运行（安全默认）
  }
  customJsConsentVersion.value++;
};

/** 本机是否曾同意（决定 Settings 是否展示免责声明/编辑器）。 */
export const hasAnyLocalConsent = (): boolean => {
  const record = readRecord();
  return !!record.global || Object.keys(record.widgets || {}).length > 0;
};

export const globalConsentMatches = (customJs: unknown, customJsList: unknown): boolean =>
  readRecord().global === globalScriptsHash(customJs, customJsList);

export const widgetConsentMatches = (widgetId: string, src: unknown): boolean =>
  readRecord().widgets?.[widgetId] === widgetScriptHash(src);

/** 同意当前全部脚本（全局 + 各组件 JS），绑定内容哈希。 */
export const grantLocalConsent = (
  customJs: unknown,
  customJsList: unknown,
  widgets: Array<{ id?: unknown; data?: { js?: unknown } | null }> | unknown,
) => {
  const record: ConsentRecord = { global: globalScriptsHash(customJs, customJsList), widgets: {} };
  if (Array.isArray(widgets)) {
    for (const w of widgets) {
      if (w && typeof w.id === "string" && typeof w.data?.js === "string" && w.data.js.trim()) {
        record.widgets![w.id] = widgetScriptHash(w.data.js);
      }
    }
  }
  writeRecord(record);
};

export const revokeLocalConsent = () => {
  try {
    localStorage.removeItem(CONSENT_KEY);
  } catch {
    // ignore
  }
  customJsConsentVersion.value++;
};

/**
 * 全局 customJs 是否可运行：已登录 + 本机同意且哈希匹配。
 * 访客（isLogged=false）永不运行，哪怕本机曾同意。
 */
export const shouldRunGlobalJs = (
  isLogged: boolean,
  customJs: unknown,
  customJsList: unknown,
): boolean => isLogged && globalConsentMatches(customJs, customJsList);

/** 组件 JS 是否可运行：同上，按组件绑定。 */
export const shouldRunWidgetJsLocal = (
  isLogged: boolean,
  widgetId: string,
  src: unknown,
): boolean =>
  isLogged &&
  typeof src === "string" &&
  src.trim().length > 0 &&
  widgetConsentMatches(widgetId, src);
