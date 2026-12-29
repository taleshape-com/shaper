// SPDX-License-Identifier: MPL-2.0
/* eslint-disable react-refresh/only-export-components */

import * as React from "react";

type NoRemoveScrollProps = {
  children?: React.ReactNode;
  as?: React.ElementType;
  forwardProps?: boolean;
  className?: string;
  // Accepted and ignored react-remove-scroll props
  enabled?: boolean;
  removeScrollBar?: boolean;
  allowPinchZoom?: boolean;
  noRelative?: boolean;
  noIsolation?: boolean;
  inert?: boolean;
  shards?: Array<React.RefObject<any> | HTMLElement>;
  gapMode?: "padding" | "margin";
  sideCar?: React.ElementType;
} & Record<string, any>;

// No-op replacement for react-remove-scroll so Radix Dialog/Select overlays
// never lock host-page body scroll or inject scrollbar padding when embedded.
const RemoveScrollBase = React.forwardRef<HTMLElement, NoRemoveScrollProps>(
  (
    {
      children,
      as: Container = "div",
      forwardProps,
      className,
      enabled: _enabled,
      removeScrollBar: _removeScrollBar,
      allowPinchZoom: _allowPinchZoom,
      noRelative: _noRelative,
      noIsolation: _noIsolation,
      inert: _inert,
      shards: _shards,
      gapMode: _gapMode,
      sideCar: _sideCar,
      ...rest
    },
    ref,
  ) => {
    void _enabled;
    void _removeScrollBar;
    void _allowPinchZoom;
    void _noRelative;
    void _noIsolation;
    void _inert;
    void _shards;
    void _gapMode;
    void _sideCar;

    if (forwardProps && React.isValidElement(children)) {
      const child = children as React.ReactElement<any>;
      const existingRef = child.props?.ref;
      const mergedRef =
        ref && existingRef
          ? (node: HTMLElement | null) => {
            if (typeof existingRef === "function") existingRef(node);
            else if (existingRef && typeof existingRef === "object") existingRef.current = node;
            if (typeof ref === "function") ref(node);
            else if (ref && typeof ref === "object") ref.current = node;
          }
          : ref ?? existingRef;
      return React.cloneElement(child, {
        ...rest,
        ...(mergedRef !== undefined ? { ref: mergedRef } : {}),
      });
    }

    return (
      <Container {...rest} className={className} ref={ref}>
        {children}
      </Container>
    );
  },
);

RemoveScrollBase.displayName = "RemoveScroll";

const RemoveScroll = Object.assign(RemoveScrollBase, {
  classNames: {
    fullWidth: "width-before-scroll-bar",
    zeroRight: "right-scroll-bar-position",
  },
});

export { RemoveScroll };
export default RemoveScroll;
