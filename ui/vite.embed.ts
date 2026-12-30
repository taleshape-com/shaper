// SPDX-License-Identifier: MPL-2.0

import { defineConfig, type PluginOption } from "vite";
import react from "@vitejs/plugin-react";
import { visualizer } from "rollup-plugin-visualizer";
import path from "path";
import cssInjectedByJsPlugin from "vite-plugin-css-injected-by-js";
import tailwindcss from "@tailwindcss/postcss";
import { postcssShaperScope } from "./postcss-shaper-scope.ts";

export default defineConfig({
  resolve: {
    alias: [
      {
        find: /^react-remove-scroll(\/.*)?$/,
        replacement: path.resolve(import.meta.dirname, "src/lib/noRemoveScroll.tsx"),
      },
    ],
  },
  plugins: [
    react(),
    // Include tailwind-generated CSS in the JS library
    cssInjectedByJsPlugin(),
    // Bundle analysis is slow; only generate it when ANALYZE=1 is set
    process.env.ANALYZE === "1" &&
      (visualizer({
        filename: ".vite-stats/stats-embed.html",
        gzipSize: true,
      }) as PluginOption),
  ],
  css: {
    postcss: {
      plugins: [
        tailwindcss(),
        postcssShaperScope(),
      ],
    },
  },
  build: {
    outDir: path.resolve(import.meta.dirname, "../dist/embed"),
    copyPublicDir: false,
    lib: {
      name: "shaper",
      entry: path.resolve(import.meta.dirname, "src/embed.tsx"),
      formats: ["umd"],
      fileName: () => "shaper.js",
    },
    sourcemap: false,
    // Gzipping every output file to print sizes is slow; only do it when analyzing
    reportCompressedSize: process.env.ANALYZE === "1",
  },
  define: {
    "process.env.NODE_ENV": JSON.stringify("production"),
  },
});
