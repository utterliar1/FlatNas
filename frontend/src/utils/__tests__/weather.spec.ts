/**
 * H8 前端：/api/weather 改 POST body 传参，密钥不再出现在 URL query。
 * 字段名沿用原 query 参数名：city / source / key / projectId / keyId / privateKey。
 */
import { describe, it, expect } from "vitest";
import { buildWeatherRequest } from "@/utils/weather";

describe("buildWeatherRequest", () => {
  it("qweather：私钥等字段进 JSON body，URL 无 query", () => {
    const { url, init } = buildWeatherRequest({
      city: "上海",
      source: "qweather",
      key: "",
      projectId: "proj-1",
      keyId: "key-1",
      privateKey: "private-secret",
    });
    expect(url).toBe("/api/weather");
    expect(url).not.toContain("private-secret");
    expect(init.method).toBe("POST");
    expect((init.headers as Record<string, string>)["Content-Type"]).toBe("application/json");
    expect(JSON.parse(init.body as string)).toEqual({
      city: "上海",
      source: "qweather",
      key: "",
      projectId: "proj-1",
      keyId: "key-1",
      privateKey: "private-secret",
    });
  });

  it("amap/uapi：未传字段不出现在 body（与原 query 行为一致）", () => {
    const amap = buildWeatherRequest({ city: "Shanghai", source: "amap", key: "amap-key" });
    expect(JSON.parse(amap.init.body as string)).toEqual({
      city: "Shanghai",
      source: "amap",
      key: "amap-key",
    });
    const uapi = buildWeatherRequest({ city: "Shanghai", source: "uapi" });
    expect(JSON.parse(uapi.init.body as string)).toEqual({ city: "Shanghai", source: "uapi" });
  });
});
