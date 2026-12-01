// SPDX-License-Identifier: MPL-2.0

import React from "react";
import type { DateFormatOptions } from "../lib/render";

export const DateFormatContext = React.createContext<DateFormatOptions>({});

export const useDateFormats = (): DateFormatOptions => {
  return React.useContext(DateFormatContext);
};
