// SPDX-License-Identifier: MPL-2.0

import type { IApp } from "./types";

export const TOUCH_LONG_PRESS_MS = 300;
export const TOUCH_MOVE_CANCEL_PX = 8;
export const AUTO_SCROLL_EDGE_PX = 64;
export const AUTO_SCROLL_MAX_SPEED_PX = 12;
export const DEFAULT_TOUCH_GHOST_WIDTH_PX = 260;

export interface DropTargetInfo {
  path: string;
  itemId?: string;
  itemType?: IApp["type"];
}

export type DropValidationResult =
  { valid: true } | { valid: false; reason: string };

export function normalizeFolderPath(path?: string): string {
  if (!path || path === "/") {
    return "/";
  }
  const withLeading = path.startsWith("/") ? path : `/${path}`;
  return withLeading.endsWith("/") ? withLeading : `${withLeading}/`;
}

export function getFolderTargetPath(app: Pick<IApp, "path" | "name">): string {
  const normalizedBase = normalizeFolderPath(app.path);
  return `${normalizedBase}${app.name}/`;
}

export function validateDropTarget(
  draggedItem: IApp,
  target: DropTargetInfo,
): DropValidationResult {
  const draggedParentPath = normalizeFolderPath(draggedItem.path);
  const targetPath = normalizeFolderPath(target.path);

  if (targetPath === draggedParentPath) {
    return { valid: false, reason: "Item is already in this location" };
  }

  if (target.itemId && draggedItem.id === target.itemId) {
    return { valid: false, reason: "Cannot drop an item onto itself" };
  }

  if (target.itemType && target.itemType !== "_folder") {
    return { valid: false, reason: "Can only drop items into folders" };
  }

  if (draggedItem.type === "_folder") {
    const draggedFolderPath = getFolderTargetPath(draggedItem);
    if (
      targetPath === draggedFolderPath ||
      targetPath.startsWith(draggedFolderPath)
    ) {
      return {
        valid: false,
        reason: "Cannot drop a folder into itself or its subfolders",
      };
    }
  }

  return { valid: true };
}

export function findDropTargetAtPoint(
  x: number,
  y: number,
): DropTargetInfo | null {
  if (
    typeof document === "undefined" ||
    typeof document.elementFromPoint !== "function"
  ) {
    return null;
  }

  const element = document.elementFromPoint(x, y);
  const targetEl = element?.closest<HTMLElement>("[data-drop-target]");
  if (!targetEl) {
    return null;
  }

  const path = targetEl.dataset.targetPath;
  if (!path) {
    return null;
  }

  const itemId = targetEl.dataset.targetId || undefined;
  const rawType = targetEl.dataset.targetType;
  const itemType =
    rawType === "_folder" || rawType === "dashboard" || rawType === "task"
      ? rawType
      : undefined;

  return { path, itemId, itemType };
}

export function computeAutoScrollDelta(
  clientY: number,
  containerRect: { top: number; bottom: number },
  edgeZonePx: number = AUTO_SCROLL_EDGE_PX,
  maxSpeedPx: number = AUTO_SCROLL_MAX_SPEED_PX,
): number {
  if (edgeZonePx <= 0 || maxSpeedPx <= 0) {
    return 0;
  }

  if (
    clientY >= containerRect.top &&
    clientY < containerRect.top + edgeZonePx
  ) {
    const ratio = (containerRect.top + edgeZonePx - clientY) / edgeZonePx;
    return -Math.max(1, Math.round(ratio * maxSpeedPx));
  }

  if (
    clientY <= containerRect.bottom &&
    clientY > containerRect.bottom - edgeZonePx
  ) {
    const ratio = (clientY - (containerRect.bottom - edgeZonePx)) / edgeZonePx;
    return Math.max(1, Math.round(ratio * maxSpeedPx));
  }

  return 0;
}

export function getTouchGhostTransform(
  clientX: number,
  clientY: number,
  viewportWidth: number,
  ghostWidth: number = DEFAULT_TOUCH_GHOST_WIDTH_PX,
): string {
  const edgePadding = 8;
  const halfWidth = Math.min(ghostWidth / 2 + edgePadding, viewportWidth / 2);
  const minX = halfWidth;
  const maxX = Math.max(minX, viewportWidth - halfWidth);
  const clampedX = Math.min(Math.max(clientX, minX), maxX);
  const clampedY = Math.max(clientY - 24, 48);
  return `translate3d(${clampedX}px, ${clampedY}px, 0) translate(-50%, -100%)`;
}
