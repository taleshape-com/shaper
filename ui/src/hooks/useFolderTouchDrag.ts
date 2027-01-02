// SPDX-License-Identifier: MPL-2.0

import type React from "react";
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import {
  computeAutoScrollDelta,
  DEFAULT_TOUCH_GHOST_WIDTH_PX,
  type DropTargetInfo,
  findDropTargetAtPoint,
  getTouchGhostTransform,
  TOUCH_LONG_PRESS_MS,
  TOUCH_MOVE_CANCEL_PX,
  validateDropTarget,
} from "../lib/folderDragUtils";
import type { IApp } from "../lib/types";

export interface UseFolderTouchDragOptions {
  enabled: boolean;
  scrollContainerRef: React.RefObject<HTMLElement | null>;
  onDragStart: (item: IApp) => void;
  onDragOverChange: (targetPath: string | null) => void;
  onDrop: (item: IApp, target: DropTargetInfo) => void;
  onDragEnd: () => void;
}

export interface UseFolderTouchDragResult {
  touchDraggedItem: IApp | null;
  ghostRef: React.RefObject<HTMLDivElement | null>;
  isTouchDragActive: () => boolean;
  handleRowTouchStart: (e: React.TouchEvent, item: IApp) => void;
  handleHandleTouchStart: (e: React.TouchEvent, item: IApp) => void;
}

interface TouchDragSession {
  item: IApp;
  touchId: number;
  startX: number;
  startY: number;
  lastX: number;
  lastY: number;
  active: boolean;
  timerId: number | null;
  rafId: number | null;
  currentTargetPath: string | null;
}

const RECENT_TOUCH_GUARD_MS = 500;

function findTouchById(touches: TouchList, id: number): Touch | undefined {
  for (let i = 0; i < touches.length; i++) {
    if (touches[i].identifier === id) {
      return touches[i];
    }
  }
  return undefined;
}

function getEventElement(target: EventTarget | null): Element | null {
  if (target instanceof Element) {
    return target;
  }
  if (target && typeof target === "object" && "parentElement" in target) {
    const parent = (target as Node).parentElement;
    return parent instanceof Element ? parent : null;
  }
  return null;
}

export function useFolderTouchDrag({
  enabled,
  scrollContainerRef,
  onDragStart,
  onDragOverChange,
  onDrop,
  onDragEnd,
}: UseFolderTouchDragOptions): UseFolderTouchDragResult {
  const [touchDraggedItem, setTouchDraggedItem] = useState<IApp | null>(null);
  const ghostRef = useRef<HTMLDivElement | null>(null);
  const sessionRef = useRef<TouchDragSession | null>(null);
  const lastTouchEndedAtRef = useRef<number>(0);
  const removeListenersRef = useRef<(() => void) | null>(null);
  const clearClickSuppressRef = useRef<(() => void) | null>(null);

  const callbacksRef = useRef({
    onDragStart,
    onDragOverChange,
    onDrop,
    onDragEnd,
  });

  useEffect(() => {
    callbacksRef.current = {
      onDragStart,
      onDragOverChange,
      onDrop,
      onDragEnd,
    };
  }, [onDragStart, onDragOverChange, onDrop, onDragEnd]);

  const applyGhostPosition = useCallback((clientX: number, clientY: number) => {
    const ghostEl = ghostRef.current;
    if (!ghostEl) return;
    const width = ghostEl.offsetWidth || DEFAULT_TOUCH_GHOST_WIDTH_PX;
    ghostEl.style.transform = getTouchGhostTransform(
      clientX,
      clientY,
      window.innerWidth || 375,
      width,
    );
  }, []);

  // Synchronize ghost position immediately on mount (before paint) using the
  // latest touch coordinates and measured ghost width.
  useLayoutEffect(() => {
    if (!touchDraggedItem || !sessionRef.current) return;
    applyGhostPosition(sessionRef.current.lastX, sessionRef.current.lastY);
  }, [touchDraggedItem, applyGhostPosition]);

  const installClickSuppressor = useCallback(() => {
    clearClickSuppressRef.current?.();

    const suppressClick = (e: MouseEvent) => {
      e.preventDefault();
      e.stopPropagation();
      cleanup();
    };

    // Disarm as soon as the user initiates a new touch/pointer gesture so
    // legitimate follow-up taps within the timeout window are never swallowed.
    const disarm = () => {
      cleanup();
    };

    const timerId = window.setTimeout(() => {
      cleanup();
    }, 400);

    const cleanup = () => {
      window.clearTimeout(timerId);
      window.removeEventListener("click", suppressClick, true);
      window.removeEventListener("touchstart", disarm, true);
      window.removeEventListener("pointerdown", disarm, true);
      if (clearClickSuppressRef.current === cleanup) {
        clearClickSuppressRef.current = null;
      }
    };

    window.addEventListener("click", suppressClick, true);
    window.addEventListener("touchstart", disarm, true);
    window.addEventListener("pointerdown", disarm, true);
    clearClickSuppressRef.current = cleanup;
  }, []);

  const stopSession = useCallback((notifyEnd: boolean) => {
    const session = sessionRef.current;
    if (!session) return;

    if (session.timerId !== null) {
      window.clearTimeout(session.timerId);
      session.timerId = null;
    }
    if (session.rafId !== null) {
      window.cancelAnimationFrame(session.rafId);
      session.rafId = null;
    }

    const wasActive = session.active;
    sessionRef.current = null;
    lastTouchEndedAtRef.current = Date.now();

    removeListenersRef.current?.();
    removeListenersRef.current = null;

    if (wasActive) {
      setTouchDraggedItem(null);
      if (notifyEnd) {
        callbacksRef.current.onDragEnd();
      }
    }
  }, []);

  useEffect(() => {
    if (!enabled) {
      stopSession(true);
    }
  }, [enabled, stopSession]);

  useEffect(() => {
    return () => {
      stopSession(false);
      clearClickSuppressRef.current?.();
    };
  }, [stopSession]);

  const updateDropTarget = useCallback(
    (session: TouchDragSession, clientX: number, clientY: number) => {
      const candidate = findDropTargetAtPoint(clientX, clientY);
      const nextPath =
        candidate && validateDropTarget(session.item, candidate).valid
          ? candidate.path
          : null;

      if (nextPath !== session.currentTargetPath) {
        session.currentTargetPath = nextPath;
        callbacksRef.current.onDragOverChange(nextPath);
      }
    },
    [],
  );

  const ensureAutoScroll = useCallback(
    (session: TouchDragSession) => {
      const container = scrollContainerRef.current;
      if (!container) return;

      const delta = computeAutoScrollDelta(
        session.lastY,
        container.getBoundingClientRect(),
      );

      if (delta === 0) {
        if (session.rafId !== null) {
          window.cancelAnimationFrame(session.rafId);
          session.rafId = null;
        }
        return;
      }

      if (session.rafId !== null) return;

      const step = () => {
        if (sessionRef.current !== session || !session.active) {
          session.rafId = null;
          return;
        }
        const el = scrollContainerRef.current;
        if (!el) {
          session.rafId = null;
          return;
        }
        const currentDelta = computeAutoScrollDelta(
          session.lastY,
          el.getBoundingClientRect(),
        );
        if (currentDelta === 0) {
          session.rafId = null;
          return;
        }
        const prevTop = el.scrollTop;
        el.scrollTop += currentDelta;
        if (el.scrollTop === prevTop) {
          session.rafId = null;
          return;
        }
        updateDropTarget(session, session.lastX, session.lastY);
        session.rafId = window.requestAnimationFrame(step);
      };

      session.rafId = window.requestAnimationFrame(step);
    },
    [scrollContainerRef, updateDropTarget],
  );

  const activateSession = useCallback(
    (session: TouchDragSession) => {
      if (sessionRef.current !== session || session.active) return;

      session.active = true;
      session.timerId = null;

      try {
        if (
          typeof navigator !== "undefined" &&
          typeof navigator.vibrate === "function"
        ) {
          navigator.vibrate(20);
        }
      } catch {
        // Ignore vibration failures on unsupported devices
      }

      setTouchDraggedItem(session.item);
      callbacksRef.current.onDragStart(session.item);
      updateDropTarget(session, session.lastX, session.lastY);
    },
    [updateDropTarget],
  );

  const startTouchSession = useCallback(
    (e: React.TouchEvent, item: IApp, immediate: boolean) => {
      if (!enabled || e.touches.length !== 1) return;

      const touch = e.touches[0];
      if (!touch) return;

      if (sessionRef.current) {
        stopSession(true);
      }

      const session: TouchDragSession = {
        item,
        touchId: touch.identifier,
        startX: touch.clientX,
        startY: touch.clientY,
        lastX: touch.clientX,
        lastY: touch.clientY,
        active: false,
        timerId: null,
        rafId: null,
        currentTargetPath: null,
      };
      sessionRef.current = session;

      const handleWindowTouchMove = (moveEvent: TouchEvent) => {
        if (sessionRef.current !== session) return;

        if (moveEvent.touches.length > 1) {
          stopSession(true);
          return;
        }

        const activeTouch = findTouchById(moveEvent.touches, session.touchId);
        if (!activeTouch) return;

        session.lastX = activeTouch.clientX;
        session.lastY = activeTouch.clientY;

        if (!session.active) {
          const distance = Math.hypot(
            activeTouch.clientX - session.startX,
            activeTouch.clientY - session.startY,
          );
          if (distance > TOUCH_MOVE_CANCEL_PX) {
            stopSession(false);
          }
          return;
        }

        // If the browser already took over the gesture for native scrolling,
        // cancel drag instead of dual-dragging while scrolling.
        if (!moveEvent.cancelable) {
          stopSession(true);
          return;
        }
        moveEvent.preventDefault();

        applyGhostPosition(activeTouch.clientX, activeTouch.clientY);
        updateDropTarget(session, activeTouch.clientX, activeTouch.clientY);
        ensureAutoScroll(session);
      };

      const handleWindowTouchEnd = (endEvent: TouchEvent) => {
        if (sessionRef.current !== session) return;

        const endedTouch = findTouchById(
          endEvent.changedTouches,
          session.touchId,
        );
        if (!endedTouch) return;

        if (!session.active) {
          stopSession(false);
          return;
        }

        if (endEvent.cancelable) {
          endEvent.preventDefault();
        }
        installClickSuppressor();

        const finalCandidate = findDropTargetAtPoint(
          endedTouch.clientX,
          endedTouch.clientY,
        );
        const dropTarget =
          finalCandidate &&
          validateDropTarget(session.item, finalCandidate).valid
            ? finalCandidate
            : null;
        const droppedItem = session.item;

        if (dropTarget) {
          stopSession(false);
          callbacksRef.current.onDrop(droppedItem, dropTarget);
        } else {
          stopSession(true);
        }
      };

      const handleWindowTouchCancel = () => {
        if (sessionRef.current !== session) return;
        stopSession(true);
      };

      const handleWindowContextMenu = (ctxEvent: MouseEvent) => {
        if (sessionRef.current !== session) return;
        ctxEvent.preventDefault();
      };

      const handleScrollWhilePending = () => {
        if (sessionRef.current === session && !session.active) {
          stopSession(false);
        }
      };

      const scrollContainer = scrollContainerRef.current;

      window.addEventListener("touchmove", handleWindowTouchMove, {
        passive: false,
      });
      window.addEventListener("touchend", handleWindowTouchEnd, {
        passive: false,
      });
      window.addEventListener("touchcancel", handleWindowTouchCancel);
      window.addEventListener("contextmenu", handleWindowContextMenu);
      window.addEventListener("scroll", handleScrollWhilePending, {
        passive: true,
      });
      scrollContainer?.addEventListener("scroll", handleScrollWhilePending, {
        passive: true,
      });

      removeListenersRef.current = () => {
        window.removeEventListener("touchmove", handleWindowTouchMove);
        window.removeEventListener("touchend", handleWindowTouchEnd);
        window.removeEventListener("touchcancel", handleWindowTouchCancel);
        window.removeEventListener("contextmenu", handleWindowContextMenu);
        window.removeEventListener("scroll", handleScrollWhilePending);
        scrollContainer?.removeEventListener(
          "scroll",
          handleScrollWhilePending,
        );
      };

      if (immediate) {
        activateSession(session);
      } else {
        session.timerId = window.setTimeout(() => {
          activateSession(session);
        }, TOUCH_LONG_PRESS_MS);
      }
    },
    [
      enabled,
      scrollContainerRef,
      stopSession,
      applyGhostPosition,
      updateDropTarget,
      ensureAutoScroll,
      installClickSuppressor,
      activateSession,
    ],
  );

  const handleHandleTouchStart = useCallback(
    (e: React.TouchEvent, item: IApp) => {
      if (!enabled) return;
      e.stopPropagation();
      startTouchSession(e, item, true);
    },
    [enabled, startTouchSession],
  );

  const handleRowTouchStart = useCallback(
    (e: React.TouchEvent, item: IApp) => {
      if (!enabled) return;
      const target = getEventElement(e.target);
      if (
        target?.closest("[data-no-drag]") ||
        target?.closest("[data-drag-handle]")
      ) {
        return;
      }
      startTouchSession(e, item, false);
    },
    [enabled, startTouchSession],
  );

  const isTouchDragActive = useCallback(() => {
    return (
      sessionRef.current !== null ||
      Date.now() - lastTouchEndedAtRef.current < RECENT_TOUCH_GUARD_MS
    );
  }, []);

  return {
    touchDraggedItem,
    ghostRef,
    isTouchDragActive,
    handleRowTouchStart,
    handleHandleTouchStart,
  };
}
