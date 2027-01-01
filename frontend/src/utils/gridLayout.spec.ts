import { describe, expect, it } from "vitest";
import {
  compactReadingOrderLayout,
  getAutoMobileCardGap,
  getAutoMobileCardSize,
  resolveMobileCardColumns,
} from "./gridLayout";
import type { WidgetConfig } from "@/types";

const widget = (partial: Partial<WidgetConfig> & { id: string }): WidgetConfig =>
  ({ type: "clock", isPublic: true, ...partial }) as WidgetConfig;

describe("resolveMobileCardColumns", () => {
  it("vertical auto adapts to viewport width (3/4/5)", () => {
    expect(resolveMobileCardColumns("vertical", 320)).toBe(3);
    expect(resolveMobileCardColumns("vertical", 390)).toBe(4);
    expect(resolveMobileCardColumns("vertical", 480)).toBe(5);
  });

  it("horizontal auto defaults to 2", () => {
    expect(resolveMobileCardColumns("horizontal", 320)).toBe(2);
    expect(resolveMobileCardColumns("horizontal", 480)).toBe(2);
  });

  it("manual columns are clamped to the mode range", () => {
    expect(resolveMobileCardColumns("vertical", 390, 2)).toBe(2);
    expect(resolveMobileCardColumns("vertical", 390, 9)).toBe(5);
    expect(resolveMobileCardColumns("vertical", 390, 1)).toBe(2);
    expect(resolveMobileCardColumns("horizontal", 390, 1)).toBe(1);
    expect(resolveMobileCardColumns("horizontal", 390, 5)).toBe(3);
  });

  it("absent/invalid configured value falls back to auto", () => {
    expect(resolveMobileCardColumns("vertical", 390, undefined)).toBe(4);
    expect(resolveMobileCardColumns("vertical", 390, 0)).toBe(4);
    expect(resolveMobileCardColumns(undefined, 390)).toBe(4);
  });
});

describe("auto mobile gap/size", () => {
  it("gap shrinks as columns grow", () => {
    expect(getAutoMobileCardGap("vertical", 3)).toBe(12);
    expect(getAutoMobileCardGap("vertical", 4)).toBe(10);
    expect(getAutoMobileCardGap("vertical", 5)).toBe(8);
    expect(getAutoMobileCardGap("horizontal", 2)).toBe(10);
    expect(getAutoMobileCardGap("horizontal", 3)).toBe(8);
  });

  it("size shrinks as columns grow", () => {
    expect(getAutoMobileCardSize("vertical", 2)).toBe(108);
    expect(getAutoMobileCardSize("vertical", 4)).toBe(88);
    expect(getAutoMobileCardSize("vertical", 5)).toBe(82);
    expect(getAutoMobileCardSize("horizontal", 1)).toBe(84);
    expect(getAutoMobileCardSize("horizontal", 3)).toBe(64);
  });
});

describe("compactReadingOrderLayout (guest compaction)", () => {
  it("eliminates holes left by hidden widgets, keeping reading order", () => {
    // Desktop coords: a(0,0) [private hidden at (1,0)] b(2,0) c(0,1)
    const visible = [
      widget({ id: "a", x: 0, y: 0, w: 1, h: 1 }),
      widget({ id: "b", x: 2, y: 0, w: 1, h: 1 }),
      widget({ id: "c", x: 0, y: 1, w: 1, h: 1 }),
    ];
    const layout = compactReadingOrderLayout(visible, 4);
    const pos = Object.fromEntries(layout.map((l) => [l.i, [l.x, l.y]]));
    expect(pos.a).toEqual([0, 0]);
    expect(pos.b).toEqual([1, 0]); // hole at (1,0) filled
    expect(pos.c).toEqual([2, 0]);
  });

  it("does not mutate source widgets (login restores original coords)", () => {
    const visible = [widget({ id: "a", x: 3, y: 5, w: 1, h: 1 })];
    const layout = compactReadingOrderLayout(visible, 4);
    expect(layout[0]).toMatchObject({ x: 0, y: 0 });
    expect(visible[0]).toMatchObject({ x: 3, y: 5 });
  });

  it("respects widget widths and wraps to the next row", () => {
    const visible = [
      widget({ id: "wide", x: 0, y: 0, w: 3, h: 1 }),
      widget({ id: "b", x: 0, y: 2, w: 2, h: 1 }),
    ];
    const layout = compactReadingOrderLayout(visible, 4);
    const pos = Object.fromEntries(layout.map((l) => [l.i, [l.x, l.y]]));
    expect(pos.wide).toEqual([0, 0]);
    expect(pos.b).toEqual([0, 1]);
  });
});

describe("clampMobileMetric (batchA)", () => {
  it("clamps to range and falls back on invalid", async () => {
    const { clampMobileMetric } = await import("./gridLayout");
    expect(clampMobileMetric(10, 4, 24, 8)).toBe(10);
    expect(clampMobileMetric(999, 4, 24, 8)).toBe(24);
    expect(clampMobileMetric(-5, 56, 160, 88)).toBe(56);
    expect(clampMobileMetric(undefined, 4, 24, 8)).toBe(8);
    expect(clampMobileMetric(Number.NaN, 4, 24, 8)).toBe(8);
    expect(clampMobileMetric(Number.POSITIVE_INFINITY, 20, 80, 42)).toBe(42);
  });
});
