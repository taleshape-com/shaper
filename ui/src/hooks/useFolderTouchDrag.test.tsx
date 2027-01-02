// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { act, cleanup, fireEvent, render } from "@testing-library/react";
import { useRef, useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  type DropTargetInfo,
  getFolderTargetPath,
  TOUCH_LONG_PRESS_MS,
} from "../lib/folderDragUtils";
import type { IApp } from "../lib/types";
import { useFolderTouchDrag } from "./useFolderTouchDrag";

const apps: IApp[] = [
  {
    id: "folder-1",
    name: "Reports",
    path: "/Team/",
    type: "_folder",
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  },
  {
    id: "dash-1",
    name: "KPI Dashboard",
    path: "/Team/",
    type: "dashboard",
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  },
  {
    id: "task-1",
    name: "Nightly ETL",
    path: "/Team/",
    type: "task",
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  },
];

function createTouchPoint(
  target: EventTarget,
  clientX: number,
  clientY: number,
  identifier: number = 1,
): Touch {
  return {
    identifier,
    target,
    clientX,
    clientY,
    pageX: clientX,
    pageY: clientY,
    screenX: clientX,
    screenY: clientY,
    radiusX: 1,
    radiusY: 1,
    rotationAngle: 0,
    force: 1,
  } as Touch;
}

function dispatchWindowTouch(
  type: "touchmove" | "touchend" | "touchcancel",
  touches: Touch[],
  changedTouches: Touch[] = touches,
  cancelable: boolean = true,
) {
  const event = new Event(type, { bubbles: true, cancelable });
  Object.defineProperty(event, "touches", { value: touches });
  Object.defineProperty(event, "changedTouches", { value: changedTouches });
  Object.defineProperty(event, "targetTouches", { value: touches });
  window.dispatchEvent(event);
  return event;
}

function TestFolderList({
  enabled = true,
  onDropSpy,
  onLinkClickSpy,
  onDragEndSpy,
}: {
  enabled?: boolean;
  onDropSpy: (item: IApp, target: DropTargetInfo) => void;
  onLinkClickSpy?: () => void;
  onDragEndSpy?: () => void;
}) {
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const [draggedId, setDraggedId] = useState<string | null>(null);
  const [overPath, setOverPath] = useState<string | null>(null);

  const {
    touchDraggedItem,
    ghostRef,
    handleRowTouchStart,
    handleHandleTouchStart,
  } = useFolderTouchDrag({
    enabled,
    scrollContainerRef: scrollRef,
    onDragStart: (item) => setDraggedId(item.id),
    onDragOverChange: (targetPath) => setOverPath(targetPath),
    onDrop: (item, target) => {
      setDraggedId(null);
      setOverPath(null);
      onDropSpy(item, target);
    },
    onDragEnd: () => {
      setDraggedId(null);
      setOverPath(null);
      onDragEndSpy?.();
    },
  });

  return (
    <div>
      <nav>
        <a
          href="#home"
          data-testid="breadcrumb-home"
          data-drop-target="true"
          data-target-path="/"
          data-over={overPath === "/" ? "true" : "false"}
        >
          Home
        </a>
        <a
          href="#team"
          data-testid="breadcrumb-team"
          data-drop-target="true"
          data-target-path="/Team/"
          data-over={overPath === "/Team/" ? "true" : "false"}
        >
          Team
        </a>
      </nav>
      <div ref={scrollRef} data-testid="scroll-container">
        <table>
          <tbody>
            {apps.map((app) => {
              const folderPath =
                app.type === "_folder" ? getFolderTargetPath(app) : "";
              return (
                <tr
                  key={app.id}
                  data-testid={`row-${app.id}`}
                  data-dragged={draggedId === app.id ? "true" : "false"}
                  data-over={
                    app.type === "_folder" && overPath === folderPath
                      ? "true"
                      : "false"
                  }
                  onTouchStart={(e) => handleRowTouchStart(e, app)}
                  {...(app.type === "_folder"
                    ? {
                        "data-drop-target": "true",
                        "data-target-path": folderPath,
                        "data-target-id": app.id,
                        "data-target-type": app.type,
                      }
                    : {})}
                >
                  <td>
                    <span
                      data-testid={`handle-${app.id}`}
                      data-drag-handle="true"
                      aria-hidden={true}
                      onTouchStart={(e) => handleHandleTouchStart(e, app)}
                    >
                      ::
                    </span>
                  </td>
                  <td>
                    <a
                      href={`#${app.id}`}
                      data-testid={`link-${app.id}`}
                      onClick={(e) => {
                        e.preventDefault();
                        onLinkClickSpy?.();
                      }}
                    >
                      {app.name}
                    </a>
                  </td>
                  <td>
                    <div data-no-drag>
                      <button type="button" data-testid={`delete-${app.id}`}>
                        Delete
                      </button>
                    </div>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
      {touchDraggedItem && (
        <div ref={ghostRef} data-testid="touch-ghost">
          {touchDraggedItem.name}
        </div>
      )}
    </div>
  );
}

describe("useFolderTouchDrag", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    Object.defineProperty(window, "innerWidth", {
      configurable: true,
      value: 375,
    });
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it("drags a dashboard into a folder via the drag handle and updates ghost transform", () => {
    const onDrop = vi.fn();
    const { getByTestId, queryByTestId } = render(
      <TestFolderList onDropSpy={onDrop} />,
    );

    const dashHandle = getByTestId("handle-dash-1");
    const folderRow = getByTestId("row-folder-1");

    document.elementFromPoint = vi.fn((_x: number, y: number) => {
      if (y <= 100) return folderRow;
      return dashHandle;
    });

    fireEvent.touchStart(dashHandle, {
      touches: [createTouchPoint(dashHandle, 20, 200)],
    });

    expect(getByTestId("row-dash-1").dataset.dragged).toBe("true");
    const ghost = getByTestId("touch-ghost");
    expect(ghost.textContent).toBe("KPI Dashboard");
    expect(ghost.style.transform).toBe(
      "translate3d(138px, 176px, 0) translate(-50%, -100%)",
    );

    act(() => {
      const moveEvent = dispatchWindowTouch("touchmove", [
        createTouchPoint(dashHandle, 180, 80),
      ]);
      expect(moveEvent.defaultPrevented).toBe(true);
    });

    expect(folderRow.dataset.over).toBe("true");
    // Re-render caused by overPath change must not reset the ghost transform
    expect(ghost.style.transform).toBe(
      "translate3d(180px, 56px, 0) translate(-50%, -100%)",
    );

    act(() => {
      dispatchWindowTouch(
        "touchend",
        [],
        [createTouchPoint(dashHandle, 180, 80)],
      );
    });

    expect(onDrop).toHaveBeenCalledTimes(1);
    expect(onDrop).toHaveBeenCalledWith(apps[1], {
      path: "/Team/Reports/",
      itemId: "folder-1",
      itemType: "_folder",
    });
    expect(queryByTestId("touch-ghost")).toBeNull();
  });

  it("drags a folder onto a parent breadcrumb via the drag handle", () => {
    const onDrop = vi.fn();
    const { getByTestId } = render(<TestFolderList onDropSpy={onDrop} />);

    const folderHandle = getByTestId("handle-folder-1");
    const homeBreadcrumb = getByTestId("breadcrumb-home");

    document.elementFromPoint = vi.fn((_x: number, y: number) => {
      if (y < 40) return homeBreadcrumb;
      return folderHandle;
    });

    fireEvent.touchStart(folderHandle, {
      touches: [createTouchPoint(folderHandle, 20, 120)],
    });

    act(() => {
      dispatchWindowTouch("touchmove", [
        createTouchPoint(folderHandle, 40, 20),
      ]);
    });

    expect(homeBreadcrumb.dataset.over).toBe("true");

    act(() => {
      dispatchWindowTouch(
        "touchend",
        [],
        [createTouchPoint(folderHandle, 40, 20)],
      );
    });

    expect(onDrop).toHaveBeenCalledTimes(1);
    expect(onDrop).toHaveBeenCalledWith(apps[0], {
      path: "/",
      itemId: undefined,
      itemType: undefined,
    });
  });

  it("supports long-press on a row (including Text node targets) and suppresses only synthetic post-drop click", () => {
    const onDrop = vi.fn();
    const onLinkClick = vi.fn();
    const { getByTestId, queryByTestId } = render(
      <TestFolderList onDropSpy={onDrop} onLinkClickSpy={onLinkClick} />,
    );

    const taskLink = getByTestId("link-task-1");
    const textNode = taskLink.firstChild as Text;
    const folderRow = getByTestId("row-folder-1");

    document.elementFromPoint = vi.fn((_x: number, y: number) => {
      if (y <= 100) return folderRow;
      return taskLink;
    });

    // Simulate iOS Safari firing touchstart on a Text node inside the link
    fireEvent.touchStart(textNode, {
      touches: [createTouchPoint(textNode, 100, 300)],
    });

    expect(queryByTestId("touch-ghost")).toBeNull();

    // Context menu during long-press must be suppressed
    const ctxEvent = new MouseEvent("contextmenu", {
      bubbles: true,
      cancelable: true,
    });
    window.dispatchEvent(ctxEvent);
    expect(ctxEvent.defaultPrevented).toBe(true);

    act(() => {
      vi.advanceTimersByTime(TOUCH_LONG_PRESS_MS);
    });

    expect(getByTestId("touch-ghost").textContent).toBe("Nightly ETL");

    act(() => {
      dispatchWindowTouch("touchmove", [createTouchPoint(taskLink, 100, 80)]);
    });

    act(() => {
      dispatchWindowTouch(
        "touchend",
        [],
        [createTouchPoint(taskLink, 100, 80)],
      );
    });

    expect(onDrop).toHaveBeenCalledWith(apps[2], {
      path: "/Team/Reports/",
      itemId: "folder-1",
      itemType: "_folder",
    });

    // Synthetic click fired right after touchend is suppressed
    fireEvent.click(taskLink);
    expect(onLinkClick).not.toHaveBeenCalled();
  });

  it("allows an immediate legitimate follow-up tap after a drag ends", () => {
    const onDrop = vi.fn();
    const onLinkClick = vi.fn();
    const { getByTestId } = render(
      <TestFolderList onDropSpy={onDrop} onLinkClickSpy={onLinkClick} />,
    );

    const dashHandle = getByTestId("handle-dash-1");
    const folderLink = getByTestId("link-folder-1");
    document.elementFromPoint = vi.fn().mockReturnValue(dashHandle);

    fireEvent.touchStart(dashHandle, {
      touches: [createTouchPoint(dashHandle, 20, 200)],
    });
    act(() => {
      dispatchWindowTouch(
        "touchend",
        [],
        [createTouchPoint(dashHandle, 20, 200)],
      );
    });

    // Within 50ms (< 400ms), user starts a new tap on a folder link:
    // touchstart disarms the post-drag click suppressor so the click succeeds.
    act(() => {
      vi.advanceTimersByTime(50);
    });
    fireEvent.touchStart(folderLink, {
      touches: [createTouchPoint(folderLink, 100, 100, 2)],
    });
    act(() => {
      dispatchWindowTouch(
        "touchend",
        [],
        [createTouchPoint(folderLink, 100, 100, 2)],
      );
    });
    fireEvent.click(folderLink);
    expect(onLinkClick).toHaveBeenCalledTimes(1);
  });

  it("cancels pending long-press on scroll movement or container scroll", () => {
    const onDrop = vi.fn();
    const { getByTestId, queryByTestId } = render(
      <TestFolderList onDropSpy={onDrop} />,
    );

    const dashLink = getByTestId("link-dash-1");
    fireEvent.touchStart(dashLink, {
      touches: [createTouchPoint(dashLink, 100, 200)],
    });

    act(() => {
      const moveEvent = dispatchWindowTouch("touchmove", [
        createTouchPoint(dashLink, 100, 220),
      ]);
      expect(moveEvent.defaultPrevented).toBe(false);
    });

    act(() => {
      vi.advanceTimersByTime(TOUCH_LONG_PRESS_MS + 100);
    });
    expect(queryByTestId("touch-ghost")).toBeNull();

    // Also cancels if scroll container scrolls during pending window
    const scrollContainer = getByTestId("scroll-container");
    fireEvent.touchStart(dashLink, {
      touches: [createTouchPoint(dashLink, 100, 200, 2)],
    });
    act(() => {
      fireEvent.scroll(scrollContainer);
      vi.advanceTimersByTime(TOUCH_LONG_PRESS_MS + 100);
    });
    expect(queryByTestId("touch-ghost")).toBeNull();
    expect(onDrop).not.toHaveBeenCalled();
  });

  it("cancels active drag if touchmove is non-cancelable (browser started native scroll)", () => {
    const onDrop = vi.fn();
    const onDragEnd = vi.fn();
    const { getByTestId, queryByTestId } = render(
      <TestFolderList onDropSpy={onDrop} onDragEndSpy={onDragEnd} />,
    );

    const dashHandle = getByTestId("handle-dash-1");
    document.elementFromPoint = vi.fn().mockReturnValue(dashHandle);

    fireEvent.touchStart(dashHandle, {
      touches: [createTouchPoint(dashHandle, 20, 200)],
    });
    expect(getByTestId("touch-ghost")).toBeTruthy();

    act(() => {
      dispatchWindowTouch(
        "touchmove",
        [createTouchPoint(dashHandle, 20, 240)],
        undefined,
        false,
      );
    });

    expect(queryByTestId("touch-ghost")).toBeNull();
    expect(onDragEnd).toHaveBeenCalledTimes(1);
    expect(onDrop).not.toHaveBeenCalled();
  });

  it("auto-scrolls the container near edges and stops cleanly on unmount", () => {
    const onDrop = vi.fn();
    const cancelRafSpy = vi.spyOn(window, "cancelAnimationFrame");
    const rafCallbacks: FrameRequestCallback[] = [];
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafCallbacks.push(cb);
      return rafCallbacks.length;
    });

    const { getByTestId, unmount } = render(
      <TestFolderList onDropSpy={onDrop} />,
    );

    const scrollContainer = getByTestId("scroll-container");
    scrollContainer.getBoundingClientRect = vi.fn().mockReturnValue({
      top: 100,
      bottom: 500,
      left: 0,
      right: 375,
      width: 375,
      height: 400,
      x: 0,
      y: 100,
      toJSON: () => ({}),
    });
    scrollContainer.scrollTop = 50;

    const dashHandle = getByTestId("handle-dash-1");
    document.elementFromPoint = vi.fn().mockReturnValue(dashHandle);

    fireEvent.touchStart(dashHandle, {
      touches: [createTouchPoint(dashHandle, 20, 300)],
    });

    // Move near bottom edge (490 is within 64px of bottom=500)
    act(() => {
      dispatchWindowTouch("touchmove", [createTouchPoint(dashHandle, 20, 490)]);
    });

    expect(rafCallbacks.length).toBe(1);
    act(() => {
      rafCallbacks[0](16);
    });
    expect(scrollContainer.scrollTop).toBeGreaterThan(50);

    // Unmounting mid-drag cancels scheduled rAF and cleans up listeners
    unmount();
    expect(cancelRafSpy).toHaveBeenCalled();
  });

  it("does not activate drag on quick tap or on action buttons", () => {
    const onDrop = vi.fn();
    const onLinkClick = vi.fn();
    const { getByTestId, queryByTestId } = render(
      <TestFolderList onDropSpy={onDrop} onLinkClickSpy={onLinkClick} />,
    );

    const dashLink = getByTestId("link-dash-1");
    fireEvent.touchStart(dashLink, {
      touches: [createTouchPoint(dashLink, 100, 200)],
    });
    act(() => {
      vi.advanceTimersByTime(100);
      dispatchWindowTouch(
        "touchend",
        [],
        [createTouchPoint(dashLink, 100, 200)],
      );
    });
    fireEvent.click(dashLink);
    expect(onLinkClick).toHaveBeenCalledTimes(1);

    const deleteBtn = getByTestId("delete-dash-1");
    fireEvent.touchStart(deleteBtn, {
      touches: [createTouchPoint(deleteBtn, 320, 200)],
    });
    act(() => {
      vi.advanceTimersByTime(TOUCH_LONG_PRESS_MS + 100);
    });
    expect(queryByTestId("touch-ghost")).toBeNull();
    expect(onDrop).not.toHaveBeenCalled();
  });

  it("does not drop onto invalid targets (current folder breadcrumb or itself)", () => {
    const onDrop = vi.fn();
    const { getByTestId, queryByTestId } = render(
      <TestFolderList onDropSpy={onDrop} />,
    );

    const folderHandle = getByTestId("handle-folder-1");
    const teamBreadcrumb = getByTestId("breadcrumb-team");
    const folderRow = getByTestId("row-folder-1");

    document.elementFromPoint = vi.fn((_x: number, y: number) => {
      if (y < 40) return teamBreadcrumb;
      return folderRow;
    });

    fireEvent.touchStart(folderHandle, {
      touches: [createTouchPoint(folderHandle, 20, 100)],
    });

    act(() => {
      dispatchWindowTouch("touchmove", [
        createTouchPoint(folderHandle, 80, 20),
      ]);
    });
    expect(teamBreadcrumb.dataset.over).toBe("false");

    act(() => {
      dispatchWindowTouch(
        "touchend",
        [],
        [createTouchPoint(folderHandle, 20, 100)],
      );
    });

    expect(onDrop).not.toHaveBeenCalled();
    expect(queryByTestId("touch-ghost")).toBeNull();
  });

  it("cancels drag cleanly on multi-touch, touchcancel, or when enabled toggles to false", () => {
    const onDrop = vi.fn();
    const { getByTestId, queryByTestId, rerender } = render(
      <TestFolderList enabled={true} onDropSpy={onDrop} />,
    );

    const dashHandle = getByTestId("handle-dash-1");
    document.elementFromPoint = vi.fn().mockReturnValue(dashHandle);

    fireEvent.touchStart(dashHandle, {
      touches: [createTouchPoint(dashHandle, 20, 200, 1)],
    });
    expect(getByTestId("touch-ghost")).toBeTruthy();

    act(() => {
      dispatchWindowTouch("touchmove", [
        createTouchPoint(dashHandle, 20, 200, 1),
        createTouchPoint(dashHandle, 80, 200, 2),
      ]);
    });
    expect(queryByTestId("touch-ghost")).toBeNull();

    fireEvent.touchStart(dashHandle, {
      touches: [createTouchPoint(dashHandle, 20, 200, 3)],
    });
    expect(getByTestId("touch-ghost")).toBeTruthy();

    act(() => {
      dispatchWindowTouch("touchcancel", []);
    });
    expect(queryByTestId("touch-ghost")).toBeNull();

    // Toggling enabled from true -> false mid-drag cleans up session
    fireEvent.touchStart(dashHandle, {
      touches: [createTouchPoint(dashHandle, 20, 200, 4)],
    });
    expect(getByTestId("touch-ghost")).toBeTruthy();

    rerender(<TestFolderList enabled={false} onDropSpy={onDrop} />);
    expect(queryByTestId("touch-ghost")).toBeNull();
    expect(onDrop).not.toHaveBeenCalled();
  });

  it("ignores touch drag when disabled (read-only mode)", () => {
    const onDrop = vi.fn();
    const { getByTestId, queryByTestId } = render(
      <TestFolderList enabled={false} onDropSpy={onDrop} />,
    );

    const dashHandle = getByTestId("handle-dash-1");
    fireEvent.touchStart(dashHandle, {
      touches: [createTouchPoint(dashHandle, 20, 200)],
    });
    expect(queryByTestId("touch-ghost")).toBeNull();
  });
});
