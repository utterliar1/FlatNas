import type { WidgetConfig } from "@/types";

export interface GridLayoutItem extends WidgetConfig {
  i: string;
  x: number;
  y: number;
  w: number;
  h: number;
}

export function generateLayout(widgets: WidgetConfig[], colNum: number): GridLayoutItem[] {
  const layout: GridLayoutItem[] = [];
  const matrix: boolean[][] = []; // true if occupied
  const step = 0.5;
  const scale = 2;
  const normalize = (value: number) => Math.round(value * scale) / scale;
  const toScaled = (value: number) => Math.round(value * scale);

  function isOccupied(x: number, y: number, w: number, h: number) {
    const sx = toScaled(x);
    const sy = toScaled(y);
    const sw = toScaled(w);
    const sh = toScaled(h);
    for (let i = sx; i < sx + sw; i++) {
      for (let j = sy; j < sy + sh; j++) {
        if (matrix[j]?.[i]) return true;
      }
    }
    return false;
  }

  function occupy(x: number, y: number, w: number, h: number) {
    const sx = toScaled(x);
    const sy = toScaled(y);
    const sw = toScaled(w);
    const sh = toScaled(h);
    for (let i = sx; i < sx + sw; i++) {
      for (let j = sy; j < sy + sh; j++) {
        if (!matrix[j]) matrix[j] = [];
        const row = matrix[j];
        if (row) row[i] = true;
      }
    }
  }

  // 分离已有位置和无位置的组件
  // 优先处理已有位置的组件，避免被新组件抢占位置导致重叠
  const positioned: WidgetConfig[] = [];
  const unpositioned: WidgetConfig[] = [];

  widgets.forEach((w) => {
    const width = normalize(w.w ?? w.colSpan ?? 1);
    const x = w.x !== undefined ? normalize(w.x) : undefined;
    const y = w.y !== undefined ? normalize(w.y) : undefined;
    // 只有当位置存在且在当前列数范围内时，才保留原位置
    // 否则视为无位置，重新排布（例如从宽屏切换到窄屏时）
    if (x !== undefined && y !== undefined && x + width <= colNum) {
      positioned.push(w);
    } else {
      unpositioned.push(w);
    }
  });

  // 1. 先放置已有位置的组件
  positioned.forEach((w) => {
    const width = normalize(w.w ?? w.colSpan ?? 1);
    const height = normalize(w.h ?? w.rowSpan ?? 1);
    const x = normalize(w.x ?? 0);
    const y = normalize(w.y ?? 0);

    // 如果位置已经被占用了（说明有组件重叠），
    // 或者虽然之前检查了宽度，但为了双重保险（例如 occupy 逻辑可能有变），
    // 这里再次检查占用情况。
    // 如果重叠，则降级为 unpositioned，由后续逻辑自动寻找空位。
    if (isOccupied(x, y, width, height)) {
      unpositioned.push(w);
      return;
    }

    occupy(x, y, width, height);
    layout.push({ ...w, i: w.id, w: width, h: height, x, y });
  });

  // 2. 再放置无位置（或位置失效、或因重叠被挤出）的组件
  unpositioned.forEach((w) => {
    let width = normalize(w.w ?? w.colSpan ?? 1);
    const height = normalize(w.h ?? w.rowSpan ?? 1);

    // Safety check: if width is greater than colNum, clamp it to colNum
    // This prevents infinite loop in the while(true) block below
    if (width > colNum) width = colNum;

    // Find first spot
    let x = 0;
    let y = 0;
    while (true) {
      if (x + width > colNum) {
        x = 0;
        y = normalize(y + step);
        continue;
      }
      if (!isOccupied(x, y, width, height)) {
        occupy(x, y, width, height);
        layout.push({ ...w, i: w.id, x, y, w: width, h: height });
        break;
      }
      x = normalize(x + step);
    }
  });

  return layout;
}

/**
 * Resolve mobile card grid column count for a card group (ported from
 * upstream FlatNas 2.0.3).
 * - Vertical mode: auto (3 cols <360px, 4 cols 360~430px, 5 cols >430px) or manual 2~5.
 * - Horizontal mode: auto (2 cols) or manual 1~3.
 */
export function resolveMobileCardColumns(
  layoutMode: "vertical" | "horizontal" | string | undefined,
  viewportWidth: number,
  configuredColumns?: number,
): number {
  const isHorizontal = layoutMode === "horizontal";
  const minCols = isHorizontal ? 1 : 2;
  const maxCols = isHorizontal ? 3 : 5;
  if (
    typeof configuredColumns === "number" &&
    Number.isFinite(configuredColumns) &&
    configuredColumns > 0
  ) {
    return Math.min(maxCols, Math.max(minCols, Math.round(configuredColumns)));
  }
  if (isHorizontal) return 2;
  if (viewportWidth > 0 && viewportWidth < 360) return 3;
  if (viewportWidth > 430) return 5;
  return 4;
}

/**
 * Clamp a mobile-only metric (gap/cardSize/iconSize) to its settings-UI
 * range. Non-finite/absent values fall back to the auto default so a
 * malformed imported config cannot collapse or explode the card grid.
 */
export function clampMobileMetric(
  value: number | undefined,
  min: number,
  max: number,
  fallback: number,
): number {
  if (typeof value !== "number" || !Number.isFinite(value)) return fallback;
  return Math.min(max, Math.max(min, value));
}

/** Compact default gap (px) matching the resolved mobile column count. */
export function getAutoMobileCardGap(
  layoutMode: "vertical" | "horizontal" | string | undefined,
  cols: number,
): number {
  if (layoutMode === "horizontal") return cols >= 3 ? 8 : 10;
  if (cols >= 5) return 8;
  if (cols === 4) return 10;
  return 12;
}

/** Default mobile card height (px) when the user hasn't set mobileCardSize. */
export function getAutoMobileCardSize(
  layoutMode: "vertical" | "horizontal" | string | undefined,
  cols: number,
): number {
  if (layoutMode === "horizontal") return cols === 1 ? 84 : cols === 3 ? 64 : 72;
  return cols >= 5 ? 82 : cols === 4 ? 88 : cols === 3 ? 96 : 108;
}

/**
 * Pure view-layer compaction for guest/read-only mode (ported from upstream
 * FlatNas 2.0.3, adapted to this branch's widget-only grid).
 * Sorts visible widgets in original reading order (y, then x), clears
 * coordinates on shallow clones only, and tightly packs them to eliminate
 * holes left by hidden/private widgets. Source objects are never mutated,
 * so nothing is persisted and logging in restores the original coordinates.
 */
export function compactReadingOrderLayout(
  widgets: WidgetConfig[],
  colNum: number,
): GridLayoutItem[] {
  const ordered = [...widgets]
    .sort((a, b) => {
      const ay = a.y ?? Number.MAX_SAFE_INTEGER;
      const by = b.y ?? Number.MAX_SAFE_INTEGER;
      if (ay !== by) return ay - by;
      const ax = a.x ?? Number.MAX_SAFE_INTEGER;
      const bx = b.x ?? Number.MAX_SAFE_INTEGER;
      return ax - bx;
    })
    .map((w) => ({ ...w, x: undefined, y: undefined }));
  return generateLayout(ordered, colNum);
}
