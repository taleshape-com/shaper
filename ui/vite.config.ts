// SPDX-License-Identifier: MPL-2.0

import tailwindcss from "@tailwindcss/postcss";
import { tanstackRouter } from "@tanstack/router-plugin/vite";
import react from "@vitejs/plugin-react";
import path from "path";
import { visualizer } from "rollup-plugin-visualizer";
import { defineConfig, type PluginOption } from "vite";
import { postcssShaperScope } from "./postcss-shaper-scope.ts";

// https://vite.dev/config/
export default defineConfig({
  base: "./",
  resolve: {
    alias: [
      {
        find: /^react-remove-scroll(\/.*)?$/,
        replacement: path.join(
          import.meta.dirname,
          "src/lib/noRemoveScroll.tsx",
        ),
      },
    ],
  },
  build: {
    modulePreload: false,
    outDir: path.join(import.meta.dirname, "../dist"),
    emptyOutDir: true,
    // Gzipping every output file to print sizes is slow; only do it when analyzing
    reportCompressedSize: process.env.ANALYZE === "1",
  },
  plugins: [
    tanstackRouter({
      target: "react",
      autoCodeSplitting: true,
      routesDirectory: path.join(import.meta.dirname, "src/routes"),
      generatedRouteTree: path.join(
        import.meta.dirname,
        "src/routeTree.gen.ts",
      ),
    }),
    react(),
    // Bundle analysis is slow; only generate it when ANALYZE=1 is set
    process.env.ANALYZE === "1" &&
      (visualizer({
        filename: path.join(import.meta.dirname, "../.vite-stats/stats.html"),
        gzipSize: true,
      }) as PluginOption),
  ],
  css: {
    postcss: {
      plugins: [tailwindcss(), postcssShaperScope()],
    },
  },
  server: {
    host: "0.0.0.0",
    port: 5453,
    proxy: {
      "/api": {
        target: "http://localhost:5454",
        changeOrigin: true,
        secure: false,
      },
      "/embed": {
        target: "http://localhost:5454",
        changeOrigin: true,
        secure: false,
      },
      "/view": {
        target: "http://localhost:5454",
        changeOrigin: true,
        secure: false,
      },
    },
  },
});
