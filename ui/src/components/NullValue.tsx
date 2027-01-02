// SPDX-License-Identifier: MPL-2.0

import { NULL_DISPLAY, NULL_VALUE_CLASS } from "../lib/render";
import { cx } from "../lib/utils";

export function NullValue ({ className }: { className?: string }) {
  return (
    <span
      className={cx(NULL_VALUE_CLASS, className)}
      role="img"
      aria-label="null"
    >
      {NULL_DISPLAY}
    </span>
  );
}

export default NullValue;
