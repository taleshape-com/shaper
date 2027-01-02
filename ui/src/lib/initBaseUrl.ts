// SPDX-License-Identifier: MPL-2.0

import "./globals";

// Initialize window.shaper.defaultBaseUrl from the server-rendered
// <meta name="shaper-base-url" content="..." /> tag so index.html requires no
// inline <script> (compatible with strict CSP `script-src 'self'`).
// Imported only by the main SPA entrypoint (never by embed.tsx, which derives
// its defaultBaseUrl from the <script src=".../embed/shaper.js"> element).
if (typeof window !== "undefined") {
  const metaBaseUrl =
    typeof document !== "undefined"
      ? document.querySelector<HTMLMetaElement>('meta[name="shaper-base-url"]')
          ?.content
      : undefined;
  if (!window.shaper) {
    window.shaper = { defaultBaseUrl: metaBaseUrl || "/" };
  } else if (!window.shaper.defaultBaseUrl) {
    window.shaper.defaultBaseUrl = metaBaseUrl || "/";
  }
}
