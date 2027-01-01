// 批次 B（F-H2/N10）：iframe 组件隔离策略。
//
// 默认严格隔离：sandbox 不带 allow-same-origin（经 /proxy 的页面同时
// 被后端 CSP sandbox 变成 opaque origin），去掉 storage-access、
// popups-to-escape、top-navigation、downloads、modals 等危险项；
// allow 只留 fullscreen/autoplay，摄像头/麦克风/定位/支付默认关。
//
// 兼容开关 data.allowSameOrigin（默认关，登录用户在组件设置中显式
// 开启并确认风险）：恢复旧 sandbox/allow 组合，/proxy URL 带
// fn_same_origin=1 让后端不下发 sandbox CSP。访客永不生效——公开
// 组件在访客页始终严格隔离，导入配置开启该开关会被导入扫描报警。

export interface IframeSandboxAttrs {
  sandbox: string;
  allow: string;
  /** 兼容模式是否实际生效（开关开且已登录） */
  compat: boolean;
}

export const STRICT_IFRAME_SANDBOX = "allow-scripts allow-forms allow-popups";
export const STRICT_IFRAME_ALLOW = "fullscreen; autoplay";
export const COMPAT_IFRAME_SANDBOX =
  "allow-forms allow-modals allow-popups allow-popups-to-escape-sandbox " +
  "allow-presentation allow-same-origin allow-scripts allow-downloads " +
  "allow-pointer-lock allow-storage-access-by-user-activation " +
  "allow-top-navigation-by-user-activation";
export const COMPAT_IFRAME_ALLOW =
  "geolocation; microphone; camera; midi; accelerometer; gyroscope; " +
  "payment; encrypted-media; autoplay; fullscreen; clipboard-write";

export const iframeSandboxAttrs = (
  allowSameOrigin: unknown,
  isLogged: boolean,
): IframeSandboxAttrs => {
  const compat = allowSameOrigin === true && isLogged;
  return compat
    ? { sandbox: COMPAT_IFRAME_SANDBOX, allow: COMPAT_IFRAME_ALLOW, compat }
    : { sandbox: STRICT_IFRAME_SANDBOX, allow: STRICT_IFRAME_ALLOW, compat };
};

/** useProxy 时拼 /proxy URL；兼容模式才带 fn_same_origin=1。 */
export const buildIframeSrc = (
  url: string,
  useProxy: unknown,
  compat: boolean,
): string => {
  if (!url) return "";
  if (!useProxy) return url;
  const base = `/proxy?url=${encodeURIComponent(url)}`;
  return compat ? `${base}&fn_same_origin=1` : base;
};
