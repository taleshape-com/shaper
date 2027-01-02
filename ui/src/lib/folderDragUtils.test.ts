// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import {
  computeAutoScrollDelta,
  findDropTargetAtPoint,
  getFolderTargetPath,
  getTouchGhostTransform,
  normalizeFolderPath,
  validateDropTarget,
} from "./folderDragUtils";
import type { IApp } from "./types";

const makeApp = (overrides: Partial<IApp> = {}): IApp => ({
  id: "app-1",
  name: "Sales",
  path: "/",
  type: "dashboard",
  createdAt: "2026-01-01T00:00:00Z",
  updatedAt: "2026-01-01T00:00:00Z",
  ...overrides,
});

describe("folderDragUtils", () => {
  afterEach(() => {
    document.body.innerHTML = "";
    vi.restoreAllMocks();
  });

  describe("normalizeFolderPath", () => {
    it("normalizes empty, root, and missing slash paths", () => {
      expect(normalizeFolderPath(undefined)).toBe("/");
      expect(normalizeFolderPath("")).toBe("/");
      expect(normalizeFolderPath("/")).toBe("/");
      expect(normalizeFolderPath("Org")).toBe("/Org/");
      expect(normalizeFolderPath("/Org")).toBe("/Org/");
      expect(normalizeFolderPath("/Org/Team/")).toBe("/Org/Team/");
    });
  });

  describe("getFolderTargetPath", () => {
    it("computes target path for root-level folders", () => {
      expect(getFolderTargetPath({ path: "/", name: "Finance" })).toBe(
        "/Finance/",
      );
    });

    it("computes target path for nested folders", () => {
      expect(getFolderTargetPath({ path: "/Org/", name: "Finance" })).toBe(
        "/Org/Finance/",
      );
    });

    it("handles missing or non-trailing-slash paths safely", () => {
      expect(getFolderTargetPath({ path: undefined, name: "Finance" })).toBe(
        "/Finance/",
      );
      expect(getFolderTargetPath({ path: "/Org", name: "Finance" })).toBe(
        "/Org/Finance/",
      );
    });
  });

  describe("validateDropTarget", () => {
    it("allows moving a dashboard into a folder", () => {
      const dashboard = makeApp({ id: "d1", path: "/", type: "dashboard" });
      expect(
        validateDropTarget(dashboard, {
          path: "/Finance/",
          itemId: "f1",
          itemType: "_folder",
        }),
      ).toEqual({ valid: true });
    });

    it("allows moving a nested item up to a parent breadcrumb", () => {
      const task = makeApp({ id: "t1", path: "/Org/Team/", type: "task" });
      expect(validateDropTarget(task, { path: "/Org/" })).toEqual({
        valid: true,
      });
      expect(validateDropTarget(task, { path: "/" })).toEqual({ valid: true });
    });

    it("rejects dropping onto the item's current location", () => {
      const dashboard = makeApp({ id: "d1", path: "/Org/", type: "dashboard" });
      expect(validateDropTarget(dashboard, { path: "/Org/" })).toEqual({
        valid: false,
        reason: "Item is already in this location",
      });
    });

    it("rejects dropping an item onto itself", () => {
      const folder = makeApp({
        id: "f1",
        name: "Finance",
        path: "/",
        type: "_folder",
      });
      expect(
        validateDropTarget(folder, {
          path: "/Finance/",
          itemId: "f1",
          itemType: "_folder",
        }),
      ).toEqual({
        valid: false,
        reason: "Cannot drop an item onto itself",
      });
    });

    it("rejects dropping onto non-folder items", () => {
      const dashboard = makeApp({ id: "d1", path: "/", type: "dashboard" });
      expect(
        validateDropTarget(dashboard, {
          path: "/Other/",
          itemId: "d2",
          itemType: "dashboard",
        }),
      ).toEqual({
        valid: false,
        reason: "Can only drop items into folders",
      });
    });

    it("rejects dropping a folder into itself or a subfolder", () => {
      const folder = makeApp({
        id: "f1",
        name: "Sales",
        path: "/",
        type: "_folder",
      });
      expect(validateDropTarget(folder, { path: "/Sales/" })).toEqual({
        valid: false,
        reason: "Cannot drop a folder into itself or its subfolders",
      });
      expect(validateDropTarget(folder, { path: "/Sales/Q1/" })).toEqual({
        valid: false,
        reason: "Cannot drop a folder into itself or its subfolders",
      });
    });

    it("allows dropping a folder into a sibling folder with a shared name prefix", () => {
      const folder = makeApp({
        id: "f1",
        name: "Sales",
        path: "/",
        type: "_folder",
      });
      expect(
        validateDropTarget(folder, {
          path: "/Sales2/",
          itemId: "f2",
          itemType: "_folder",
        }),
      ).toEqual({ valid: true });
    });
  });

  describe("findDropTargetAtPoint", () => {
    it("resolves folder drop target from nested child element", () => {
      const row = document.createElement("tr");
      row.setAttribute("data-drop-target", "true");
      row.setAttribute("data-target-path", "/Finance/");
      row.setAttribute("data-target-id", "f1");
      row.setAttribute("data-target-type", "_folder");
      const span = document.createElement("span");
      row.appendChild(span);
      document.body.appendChild(row);

      document.elementFromPoint = vi.fn().mockReturnValue(span);

      expect(findDropTargetAtPoint(100, 200)).toEqual({
        path: "/Finance/",
        itemId: "f1",
        itemType: "_folder",
      });
    });

    it("resolves breadcrumb drop target without itemId", () => {
      const link = document.createElement("a");
      link.setAttribute("data-drop-target", "true");
      link.setAttribute("data-target-path", "/");
      document.body.appendChild(link);

      document.elementFromPoint = vi.fn().mockReturnValue(link);

      expect(findDropTargetAtPoint(50, 20)).toEqual({
        path: "/",
        itemId: undefined,
        itemType: undefined,
      });
    });

    it("returns null when point is not over a drop target", () => {
      const div = document.createElement("div");
      document.body.appendChild(div);
      document.elementFromPoint = vi.fn().mockReturnValue(div);

      expect(findDropTargetAtPoint(10, 10)).toBeNull();
    });
  });

  describe("computeAutoScrollDelta", () => {
    const rect = { top: 100, bottom: 500 };

    it("scrolls up when pointer is near top edge inside container", () => {
      expect(computeAutoScrollDelta(105, rect, 48, 12)).toBeLessThan(0);
    });

    it("scrolls down when pointer is near bottom edge inside container", () => {
      expect(computeAutoScrollDelta(495, rect, 48, 12)).toBeGreaterThan(0);
    });

    it("does not scroll when pointer is in the middle or above container (breadcrumbs)", () => {
      expect(computeAutoScrollDelta(300, rect, 48, 12)).toBe(0);
      expect(computeAutoScrollDelta(40, rect, 48, 12)).toBe(0);
      expect(computeAutoScrollDelta(560, rect, 48, 12)).toBe(0);
    });
  });

  describe("getTouchGhostTransform", () => {
    it("clamps ghost coordinates within viewport bounds using ghost width", () => {
      expect(getTouchGhostTransform(10, 10, 375, 260)).toBe(
        "translate3d(138px, 48px, 0) translate(-50%, -100%)",
      );
      expect(getTouchGhostTransform(370, 200, 375, 260)).toBe(
        "translate3d(237px, 176px, 0) translate(-50%, -100%)",
      );
      expect(getTouchGhostTransform(20, 120, 375, 100)).toBe(
        "translate3d(58px, 96px, 0) translate(-50%, -100%)",
      );
    });
  });
});
