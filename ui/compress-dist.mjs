// SPDX-License-Identifier: MPL-2.0

import fs from "node:fs";
import path from "node:path";
import zlib from "node:zlib";

const DIST_DIR = path.resolve(import.meta.dirname, "../dist");
const TARGET_DIRS = ["assets", "embed"];
const COMPRESSIBLE_EXTS = new Set([
  ".js",
  ".css",
  ".ttf",
  ".svg",
  ".json",
  ".map",
]);

function compressDir(dir) {
  if (!fs.existsSync(dir)) return;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const fullPath = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      compressDir(fullPath);
      continue;
    }
    if (!entry.isFile() || !COMPRESSIBLE_EXTS.has(path.extname(entry.name))) {
      continue;
    }
    const raw = fs.readFileSync(fullPath);
    const gz = zlib.gzipSync(raw, { level: zlib.constants.Z_BEST_COMPRESSION });
    if (gz.length < raw.length) {
      fs.writeFileSync(`${fullPath}.gz`, gz);
      fs.unlinkSync(fullPath);
    }
  }
}

for (const sub of TARGET_DIRS) {
  compressDir(path.join(DIST_DIR, sub));
}
