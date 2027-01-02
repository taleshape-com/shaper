// SPDX-License-Identifier: MPL-2.0

export const DEFAULT_EDITOR_HEIGHT_PERCENT = 42;
export const MIN_EDITOR_HEIGHT_PERCENT = 12;
export const MAX_EDITOR_HEIGHT_PERCENT = 90;
export const KEYBOARD_RESIZE_STEP_PERCENT = 5;
export const KEYBOARD_RESIZE_LARGE_STEP_PERCENT = 10;

function normalizeBounds(
  minPercent: number,
  maxPercent: number,
): [number, number] {
  const safeMin = Number.isFinite(minPercent)
    ? Math.min(100, Math.max(0, minPercent))
    : MIN_EDITOR_HEIGHT_PERCENT;
  const safeMax = Number.isFinite(maxPercent)
    ? Math.min(100, Math.max(0, maxPercent))
    : MAX_EDITOR_HEIGHT_PERCENT;
  return safeMin <= safeMax ? [safeMin, safeMax] : [safeMax, safeMin];
}

export function clampHeightPercent(
  percent: number,
  minPercent = MIN_EDITOR_HEIGHT_PERCENT,
  maxPercent = MAX_EDITOR_HEIGHT_PERCENT,
): number {
  const [min, max] = normalizeBounds(minPercent, maxPercent);
  if (!Number.isFinite(percent)) {
    return Math.min(max, Math.max(min, DEFAULT_EDITOR_HEIGHT_PERCENT));
  }
  return Math.min(max, Math.max(min, percent));
}

export function computeResizedHeightPercent(
  startHeightPx: number,
  deltaY: number,
  containerHeightPx: number,
  minPercent = MIN_EDITOR_HEIGHT_PERCENT,
  maxPercent = MAX_EDITOR_HEIGHT_PERCENT,
): number {
  if (
    !Number.isFinite(startHeightPx) ||
    !Number.isFinite(deltaY) ||
    !Number.isFinite(containerHeightPx) ||
    containerHeightPx <= 0
  ) {
    return clampHeightPercent(
      DEFAULT_EDITOR_HEIGHT_PERCENT,
      minPercent,
      maxPercent,
    );
  }
  const nextHeightPx = startHeightPx + deltaY;
  const nextPercent = (nextHeightPx / containerHeightPx) * 100;
  return clampHeightPercent(nextPercent, minPercent, maxPercent);
}

export function computeKeyboardResizedHeightPercent(
  currentPercent: number,
  key: string,
  shiftKey = false,
  defaultPercent = DEFAULT_EDITOR_HEIGHT_PERCENT,
  minPercent = MIN_EDITOR_HEIGHT_PERCENT,
  maxPercent = MAX_EDITOR_HEIGHT_PERCENT,
): number | null {
  const [min, max] = normalizeBounds(minPercent, maxPercent);
  const safeCurrent = clampHeightPercent(currentPercent, min, max);
  const step = shiftKey
    ? KEYBOARD_RESIZE_LARGE_STEP_PERCENT
    : KEYBOARD_RESIZE_STEP_PERCENT;
  switch (key) {
    case "ArrowUp":
      return clampHeightPercent(safeCurrent - step, min, max);
    case "ArrowDown":
      return clampHeightPercent(safeCurrent + step, min, max);
    case "Home":
      return min;
    case "End":
      return max;
    case "Enter":
    case "0":
      return clampHeightPercent(defaultPercent, min, max);
    default:
      return null;
  }
}
