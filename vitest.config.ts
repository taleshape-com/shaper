// SPDX-License-Identifier: MPL-2.0

import path from "node:path";
import { defineConfig } from "vitest/config";

export default defineConfig({
  resolve: {
    alias: [
      {
        find: /^react-remove-scroll(\/.*)?$/,
        replacement: path.resolve(import.meta.dirname, "ui/src/lib/noRemoveScroll.tsx"),
      },
    ],
  },
  test: {
    server: {
      deps: {
        inline: [/@radix-ui\//],
      },
    },
  },
});
