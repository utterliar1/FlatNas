export const INVALID_CITIES = ["中国", "China", "本地", "auto", "定位中...", "未知位置", "Unknown"];

export const DEFAULT_CITY = "Shanghai";

export interface IpResponse {
  success: boolean;
  ip: string;
  location: string;
  country?: string;
  region?: string;
  city?: string;
  queryIp?: string;
}

export interface CachedCityData {
  city: string;
  timestamp: number;
  source?: "auto" | "manual" | "cache" | "fallback";
  confidence?: "high" | "medium" | "low";
}

export function normalizeCityName(city: string): string {
  if (!city) return "";
  return city
    .trim()
    .replace(/\s+/g, " ")
    .replace(/[，。；：、]/g, "")
    .replace(/[\u3000]/g, " ");
}

export function isValidCity(city: string, cityData?: Record<string, string[]> | null): boolean {
  const normalized = normalizeCityName(city);
  if (!normalized) return false;

  const invalidSet = new Set(INVALID_CITIES.map((v) => normalizeCityName(v).toLowerCase()));
  if (invalidSet.has(normalized.toLowerCase())) return false;
  if (normalized.length < 2) return false;

  if (cityData) {
    const allCities = Object.values(cityData).flat();
    if (allCities.includes(normalized)) return true;
  }

  return true;
}

export function resolveCityFromIp(data: IpResponse, cityData?: Record<string, string[]> | null): string | null {
  if (data.city && isValidCity(data.city, cityData)) {
    return normalizeCityName(data.city);
  }
  return null;
}

export function getFallbackCity(lastValid: string | null, cityData?: Record<string, string[]> | null): string {
  if (lastValid && isValidCity(lastValid, cityData)) {
    return normalizeCityName(lastValid);
  }
  return DEFAULT_CITY;
}

export function safeReadCachedCity(cacheStr: string | null): CachedCityData | null {
  if (!cacheStr) return null;
  try {
    const parsed = JSON.parse(cacheStr) as CachedCityData;
    if (!parsed || typeof parsed !== "object") return null;
    if (typeof parsed.city !== "string" || typeof parsed.timestamp !== "number") return null;
    return {
      city: normalizeCityName(parsed.city),
      timestamp: parsed.timestamp,
      source: parsed.source,
      confidence: parsed.confidence,
    };
  } catch {
    return null;
  }
}

export function safeWriteCachedCity(payload: CachedCityData): void {
  localStorage.setItem("flatnas_auto_city", JSON.stringify(payload));
}

export function formatLocationSource(source: "auto" | "manual" | "cache" | "fallback"): string {
  switch (source) {
    case "auto":
      return "自动定位";
    case "manual":
      return "手动城市";
    case "cache":
      return "缓存城市";
    case "fallback":
      return "默认城市";
    default:
      return source;
  }
}

// ─── /api/weather 请求构造（H8：密钥走 POST body，不再拼 URL query）────────
// 字段名沿用原 query 参数名：city / source / key / projectId / keyId /
// privateKey。未传（undefined）的字段不出现在 body 中，与原 query 行为一致
// （如 uapi 不带 key、非 qweather 不带 projectId/keyId/privateKey）。
export interface WeatherRequestParams {
  city: string;
  source: string;
  key?: string;
  projectId?: string;
  keyId?: string;
  privateKey?: string;
}

export function buildWeatherRequest(params: WeatherRequestParams): {
  url: string;
  init: RequestInit;
} {
  const body: Record<string, string> = { city: params.city, source: params.source };
  if (params.key !== undefined) body.key = params.key;
  if (params.projectId !== undefined) body.projectId = params.projectId;
  if (params.keyId !== undefined) body.keyId = params.keyId;
  if (params.privateKey !== undefined) body.privateKey = params.privateKey;
  return {
    url: "/api/weather",
    init: {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    },
  };
}
