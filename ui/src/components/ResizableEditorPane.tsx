// SPDX-License-Identifier: MPL-2.0

import type React from "react";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import {
  clampHeightPercent,
  computeKeyboardResizedHeightPercent,
  computeResizedHeightPercent,
  DEFAULT_EDITOR_HEIGHT_PERCENT,
  MAX_EDITOR_HEIGHT_PERCENT,
  MIN_EDITOR_HEIGHT_PERCENT,
} from "../lib/resizeUtils";
import { cx, focusRing } from "../lib/utils";

interface ResizableEditorPaneProps {
  children: React.ReactNode;
  resizable?: boolean;
  defaultHeightPercent?: number;
  minHeightPercent?: number;
  maxHeightPercent?: number;
}

interface DragState {
  pointerId: number;
  startY: number;
  startHeightPx: number;
  containerHeightPx: number;
  hasCapture: boolean;
}

export function ResizableEditorPane({
  children,
  resizable = true,
  defaultHeightPercent = DEFAULT_EDITOR_HEIGHT_PERCENT,
  minHeightPercent = MIN_EDITOR_HEIGHT_PERCENT,
  maxHeightPercent = MAX_EDITOR_HEIGHT_PERCENT,
}: ResizableEditorPaneProps) {
  const paneId = useId();
  const initialHeight = clampHeightPercent(
    defaultHeightPercent,
    minHeightPercent,
    maxHeightPercent,
  );
  const [heightPercent, setHeightPercent] = useState(initialHeight);
  const [isDragging, setIsDragging] = useState(false);

  const paneRef = useRef<HTMLDivElement>(null);
  const dragStateRef = useRef<DragState | null>(null);

  const endDrag = useCallback(() => {
    if (!dragStateRef.current) {
      return;
    }
    dragStateRef.current = null;
    setIsDragging(false);
  }, []);

  useEffect(() => {
    if (!resizable && dragStateRef.current) {
      dragStateRef.current = null;
      setIsDragging(false);
    }
  }, [resizable]);

  useEffect(() => {
    if (!isDragging || !resizable) {
      return;
    }
    const previousCursor = document.body.style.cursor;
    const previousUserSelect = document.body.style.userSelect;
    document.body.style.cursor = "row-resize";
    document.body.style.userSelect = "none";

    const needsWindowFallback = !dragStateRef.current?.hasCapture;
    const handleWindowMove = (e: PointerEvent) => {
      const dragState = dragStateRef.current;
      if (!dragState || e.pointerId !== dragState.pointerId) {
        return;
      }
      const nextPercent = computeResizedHeightPercent(
        dragState.startHeightPx,
        e.clientY - dragState.startY,
        dragState.containerHeightPx,
        minHeightPercent,
        maxHeightPercent,
      );
      setHeightPercent(nextPercent);
    };
    const handleWindowUp = (e: PointerEvent) => {
      const dragState = dragStateRef.current;
      if (!dragState || e.pointerId !== dragState.pointerId) {
        return;
      }
      endDrag();
    };

    if (needsWindowFallback) {
      window.addEventListener("pointermove", handleWindowMove);
      window.addEventListener("pointerup", handleWindowUp);
      window.addEventListener("pointercancel", handleWindowUp);
    }

    return () => {
      document.body.style.cursor = previousCursor;
      document.body.style.userSelect = previousUserSelect;
      if (needsWindowFallback) {
        window.removeEventListener("pointermove", handleWindowMove);
        window.removeEventListener("pointerup", handleWindowUp);
        window.removeEventListener("pointercancel", handleWindowUp);
      }
    };
  }, [isDragging, resizable, minHeightPercent, maxHeightPercent, endDrag]);

  const handlePointerDown = useCallback(
    (e: React.PointerEvent<HTMLDivElement>) => {
      if (!e.isPrimary || dragStateRef.current) {
        return;
      }
      if (e.pointerType === "mouse" && e.button !== 0) {
        return;
      }
      const pane = paneRef.current;
      if (!pane) {
        return;
      }
      e.preventDefault();
      const startHeightPx = pane.getBoundingClientRect().height;
      const containerHeightPx =
        pane.parentElement?.getBoundingClientRect().height ||
        window.innerHeight;

      let hasCapture = false;
      try {
        if (typeof e.currentTarget.setPointerCapture === "function") {
          e.currentTarget.setPointerCapture(e.pointerId);
          hasCapture = true;
        }
      } catch {
        hasCapture = false;
      }

      dragStateRef.current = {
        pointerId: e.pointerId,
        startY: e.clientY,
        startHeightPx,
        containerHeightPx,
        hasCapture,
      };
      setIsDragging(true);
    },
    [],
  );

  const handlePointerMove = useCallback(
    (e: React.PointerEvent<HTMLDivElement>) => {
      const dragState = dragStateRef.current;
      if (
        !dragState ||
        !dragState.hasCapture ||
        e.pointerId !== dragState.pointerId
      ) {
        return;
      }
      const nextPercent = computeResizedHeightPercent(
        dragState.startHeightPx,
        e.clientY - dragState.startY,
        dragState.containerHeightPx,
        minHeightPercent,
        maxHeightPercent,
      );
      setHeightPercent(nextPercent);
    },
    [minHeightPercent, maxHeightPercent],
  );

  const handlePointerUp = useCallback(
    (e: React.PointerEvent<HTMLDivElement>) => {
      const dragState = dragStateRef.current;
      if (!dragState || e.pointerId !== dragState.pointerId) {
        return;
      }
      try {
        if (
          dragState.hasCapture &&
          typeof e.currentTarget.hasPointerCapture === "function" &&
          e.currentTarget.hasPointerCapture(e.pointerId)
        ) {
          e.currentTarget.releasePointerCapture(e.pointerId);
        }
      } catch {
        // Ignore if pointer capture was already released.
      }
      endDrag();
    },
    [endDrag],
  );

  const handleDoubleClick = useCallback(() => {
    setHeightPercent(initialHeight);
  }, [initialHeight]);

  const handleKeyDown = useCallback(
    (e: React.KeyboardEvent<HTMLDivElement>) => {
      if (e.ctrlKey || e.metaKey || e.altKey) {
        return;
      }
      const nextPercent = computeKeyboardResizedHeightPercent(
        heightPercent,
        e.key,
        e.shiftKey,
        defaultHeightPercent,
        minHeightPercent,
        maxHeightPercent,
      );
      if (nextPercent !== null) {
        e.preventDefault();
        setHeightPercent(nextPercent);
      }
    },
    [heightPercent, defaultHeightPercent, minHeightPercent, maxHeightPercent],
  );

  const roundedHeight = Math.round(heightPercent);

  return (
    <>
      <div
        id={paneId}
        ref={paneRef}
        style={resizable ? { height: `${heightPercent}%` } : undefined}
        className={cx(
          "flex flex-col overflow-y-hidden",
          resizable ? "shrink-0 min-h-[6rem]" : "grow min-h-0",
        )}
      >
        {children}
      </div>
      {resizable && (
        // biome-ignore lint/a11y/useSemanticElements: interactive resize handle contains a visual grip element and cannot be an <hr>
        <div
          role="separator"
          aria-orientation="horizontal"
          aria-label="Resize editor"
          aria-controls={paneId}
          aria-valuenow={roundedHeight}
          aria-valuetext={`${roundedHeight}%`}
          aria-valuemin={minHeightPercent}
          aria-valuemax={maxHeightPercent}
          tabIndex={0}
          title="Drag to resize editor (double-click to reset)"
          onPointerDown={handlePointerDown}
          onPointerMove={handlePointerMove}
          onPointerUp={handlePointerUp}
          onPointerCancel={handlePointerUp}
          onLostPointerCapture={endDrag}
          onDoubleClick={handleDoubleClick}
          onKeyDown={handleKeyDown}
          className={cx(
            "group relative h-3 shrink-0 cursor-row-resize touch-none select-none flex items-center justify-center border-y transition-colors print:hidden focus-visible:z-10 focus-visible:outline-offset-[-2px]",
            focusRing,
            isDragging
              ? "bg-cbga dark:bg-dbga border-cprimary dark:border-dprimary"
              : "bg-cbgs dark:bg-dbgs border-cb dark:border-db hover:bg-cbga dark:hover:bg-dbga",
          )}
        >
          <div
            aria-hidden="true"
            className={cx(
              "h-1 rounded-full transition-all",
              isDragging
                ? "w-14 opacity-100 bg-cprimary dark:bg-dprimary"
                : "w-10 opacity-35 dark:opacity-40 bg-ctext2 dark:bg-dtext2 group-hover:w-14 group-hover:opacity-100 group-hover:bg-cprimary dark:group-hover:bg-dprimary group-focus-visible:w-14 group-focus-visible:opacity-100 group-focus-visible:bg-cprimary dark:group-focus-visible:bg-dprimary",
            )}
          />
        </div>
      )}
    </>
  );
}
