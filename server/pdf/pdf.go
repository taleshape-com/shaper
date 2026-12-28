// SPDX-License-Identifier: MPL-2.0

package pdf

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	chromeio "github.com/chromedp/cdproto/io"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/golang-jwt/jwt/v5"
)

var (
	PDF_STREAM_BATCH_SIZE = 1024 * 32 // 32kb
	PDF_SCALE             = 0.8341
	BROWSER_WIDTH         = 1020 // Matches print body width in index.css so charts are at correct size for print
	BROWSER_HEIGHT        = 500  // Limit height so cards use min-height
	PNG_BROWSER_WIDTH     = 670
	PREVIEW_WIDTH         = 1200 // Standard Open Graph / Twitter summary_large_image width
	PREVIEW_HEIGHT        = 630  // Standard 1.91:1 Open Graph aspect ratio
)

var chromeExecutableCandidates = []string{
	"headless-shell",
	"headless_shell",
	"chromium",
	"chromium-browser",
	"google-chrome",
	"google-chrome-stable",
	"google-chrome-beta",
	"google-chrome-unstable",
	"/usr/bin/google-chrome",
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"/Applications/Chromium.app/Contents/MacOS/Chromium",
	"chrome",
}

// IsChromeAvailable reports whether a Chrome/Chromium/headless-shell binary is available
// for chromedp to launch.
func IsChromeAvailable() bool {
	for _, candidate := range chromeExecutableCandidates {
		if filepath.IsAbs(candidate) {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return true
			}
			continue
		}
		if _, err := exec.LookPath(candidate); err == nil {
			return true
		}
	}
	return false
}

func StreamDashboardPdf(
	ctx context.Context,
	logger *slog.Logger,
	writer io.Writer,
	baseUrl string,
	pdfDateFormat string,
	dashboardId string,
	params url.Values,
	jwtToken *jwt.Token,
	noChromeSandbox bool,
) error {
	opts := append(
		chromedp.DefaultExecAllocatorOptions[:],
		chromedp.WindowSize(int(BROWSER_WIDTH), int(BROWSER_HEIGHT)),
	)
	if noChromeSandbox {
		opts = append(opts, chromedp.NoSandbox)
	}
	allocCtx, cancel := chromedp.NewExecAllocator(ctx, opts...)
	defer cancel()
	ctx, cancel = chromedp.NewContext(allocCtx)
	defer cancel()

	// capture pdf
	vars, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("failed to json marshal params: %w", err)
	}
	urlstr := baseUrl + "/_internal/pdfview/" + url.PathEscape(dashboardId) + "?vars=" + base64.StdEncoding.EncodeToString(vars) + "#jwt=" + jwtToken.Raw
	headerImage := ""
	footerLink := ""
	footerLinkText := ""
	err = chromedp.Do(ctx,
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			_, err := cdp.Call(ctx, t, emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{
				Media: "print",
			})
			return err
		}),
		chromedp.Navigate(urlstr),
		// Wait for either the dashboard to load or an error to appear
		chromedp.WaitReady(`.shaper-scope .shaper-custom-dashboard-header, #shaper-error-message`),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			// Check if error message is present
			nodes, err := chromedp.Nodes("#shaper-error-message", chromedp.AtLeast(0))(ctx, t)
			if err != nil {
				return err
			}
			if len(nodes) > 0 {
				errorMessage, err := chromedp.Text("#shaper-error-message")(ctx, t)
				if err != nil {
					return err
				}
				return fmt.Errorf("UI Error: %s", errorMessage)
			}
			return nil
		}),
		// Get header image and footer link from dashboard
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			headerRes, err := chromedp.AttributeValue(`.shaper-scope .shaper-custom-dashboard-header`, "data-header-image")(ctx, t)
			if err != nil {
				return err
			}
			headerImage = headerRes.Value

			footerRes, err := chromedp.AttributeValue(`.shaper-scope .shaper-custom-dashboard-footer`, "data-footer-link")(ctx, t)
			if err != nil {
				return err
			}
			footerLink = footerRes.Value

			footerLinkTextRes, err := chromedp.AttributeValue(`.shaper-scope .shaper-custom-dashboard-footer`, "data-footer-link-text")(ctx, t)
			if err != nil {
				return err
			}
			footerLinkText = footerLinkTextRes.Value
			return nil
		}),
		// Set margin-top if header image is set to avoid overlap
		// Also remove header and footer elements as we use PDF header+footer
		// Remove href from relative and query-only links so Chrome does not generate dead/internal PDF link annotations
		chromedp.Evaluate[chromedp.Void](`
			const el = document.querySelector('.shaper-scope .shaper-custom-dashboard-header');
			if (el && el.getAttribute('data-header-image')) {
				const style = document.createElement('style');
				style.textContent = '@page { margin-top: 20mm; }';
				document.head.appendChild(style);
			}
			const header = document.querySelector('.shaper-scope .shaper-custom-dashboard-header');
			if (header) header.remove();
			const footer = document.querySelector('.shaper-scope .shaper-custom-dashboard-footer');
			if (footer) footer.remove();

			document.querySelectorAll('a[href]').forEach(a => {
				const href = (a.getAttribute('href') || '').trim();
				if (href.startsWith('?') || href.startsWith('/') || href.startsWith('.')) {
					a.removeAttribute('href');
				}
			});
		`),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			h, err := header(headerImage)
			if err != nil {
				logger.Warn("failed to load header image for pdf", slog.String("image", headerImage), slog.String("dashboard", dashboardId), slog.Any("error", err))
			}
			res, err := cdp.Call(ctx, t, page.PrintToPDF, page.PrintToPDFParams{
				PrintBackground:     ptr(true),
				PreferCSSPageSize:   ptr(true),
				Scale:               PDF_SCALE,
				DisplayHeaderFooter: ptr(true),
				HeaderTemplate:      h,
				FooterTemplate:      footer(time.Now().Format(pdfDateFormat), footerLink, footerLinkText),
				TransferMode:        page.PrintToPDFTransferModeReturnAsStream,
			})
			if err != nil {
				return err
			}
			rawPdfStream := res.Stream
			defer func() { _, _ = cdp.Call(ctx, t, chromeio.Close, chromeio.CloseParams{Handle: rawPdfStream}) }()

			pdfReader := NewChromeReadAdapter(
				ctx,
				rawPdfStream,
				PDF_STREAM_BATCH_SIZE,
			)
			_, err = io.Copy(writer, pdfReader)
			return err
		}),
	)
	if err != nil {
		return fmt.Errorf("failed to generate pdf: %w", err)
	}
	return nil
}

func StreamDashboardPng(
	ctx context.Context,
	logger *slog.Logger,
	writer io.Writer,
	baseUrl string,
	dashboardId string,
	params url.Values,
	jwtToken *jwt.Token,
	noChromeSandbox bool,
) error {
	opts := append(
		chromedp.DefaultExecAllocatorOptions[:],
		chromedp.WindowSize(int(PNG_BROWSER_WIDTH), int(BROWSER_HEIGHT)),
	)
	if noChromeSandbox {
		opts = append(opts, chromedp.NoSandbox)
	}
	allocCtx, cancel := chromedp.NewExecAllocator(ctx, opts...)
	defer cancel()
	ctx, cancel = chromedp.NewContext(allocCtx)
	defer cancel()

	// capture png
	vars, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("failed to json marshal params: %w", err)
	}
	urlstr := baseUrl + "/_internal/pdfview/" + url.PathEscape(dashboardId) + "?vars=" + base64.StdEncoding.EncodeToString(vars) + "#jwt=" + jwtToken.Raw
	pngData := ""
	err = chromedp.Do(ctx,
		chromedp.Navigate(urlstr),
		// Wait for either the dashboard to load or an error to appear
		chromedp.WaitReady(`.shaper-scope .shaper-custom-dashboard-header, #shaper-error-message`),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			// Check if error message is present
			nodes, err := chromedp.Nodes("#shaper-error-message", chromedp.AtLeast(0))(ctx, t)
			if err != nil {
				return err
			}
			if len(nodes) > 0 {
				errorMessage, err := chromedp.Text("#shaper-error-message")(ctx, t)
				if err != nil {
					return err
				}
				return fmt.Errorf("UI Error: %s", errorMessage)
			}
			return nil
		}),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			// Assert that exactly 1 download button is present
			nodes, err := chromedp.Nodes(".shaper-chart-download-button", chromedp.AtLeast(0))(ctx, t)
			if err != nil {
				return err
			}
			if len(nodes) == 0 {
				return fmt.Errorf("PNG download is only supported for dashboards with 1 chart (found 0)")
			}
			if len(nodes) > 1 {
				return fmt.Errorf("PNG download is only supported for dashboards with exactly 1 chart (found %d)", len(nodes))
			}
			return nil
		}),
		// Monkey-patch download behavior
		chromedp.Evaluate[chromedp.Void](`
			window.shaper_captured_png = null;
			const originalClick = HTMLAnchorElement.prototype.click;
			HTMLAnchorElement.prototype.click = function() {
				if (this.download && this.href.startsWith('data:image/png')) {
					window.shaper_captured_png = this.href;
					return;
				}
				originalClick.apply(this, arguments);
			};
		`),
		// Trigger the click
		chromedp.Click(".shaper-chart-download-button"),
		// Poll for the captured png
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			timeout := time.After(10 * time.Second)
			for {
				select {
				case <-ticker.C:
					captured, err := chromedp.Evaluate[string](`window.shaper_captured_png || ""`)(ctx, t)
					if err != nil {
						return err
					}
					if captured != "" {
						pngData = captured
						return nil
					}
				case <-timeout:
					return fmt.Errorf("timeout waiting for PNG download")
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("failed to generate png: %w", err)
	}

	// pngData is a data URL like data:image/png;base64,...
	parts := strings.Split(pngData, ",")
	if len(parts) != 2 {
		return fmt.Errorf("invalid png data url")
	}
	data, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("failed to decode png base64: %w", err)
	}

	_, err = writer.Write(data)
	return err
}

// CaptureDashboardPreview renders the public interactive /view/:id page in headless Chrome
// at a standard 1200x630 Open Graph viewport (non-print layout, keeping filters and UI intact)
// and returns the PNG screenshot bytes.
func CaptureDashboardPreview(
	ctx context.Context,
	baseUrl string,
	dashboardId string,
	noChromeSandbox bool,
) ([]byte, error) {
	opts := append(
		chromedp.DefaultExecAllocatorOptions[:],
		chromedp.WindowSize(PREVIEW_WIDTH, PREVIEW_HEIGHT),
	)
	if noChromeSandbox {
		opts = append(opts, chromedp.NoSandbox)
	}
	allocCtx, allocCancel := chromedp.NewExecAllocator(ctx, opts...)
	defer allocCancel()
	chromeCtx, chromeCancel := chromedp.NewContext(allocCtx)
	defer chromeCancel()

	urlstr := strings.TrimRight(baseUrl, "/") + "/view/" + url.PathEscape(dashboardId)
	var screenshot []byte

	err := chromedp.Do(chromeCtx,
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			if _, err := cdp.Call(ctx, t, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{
				Width:             int64(PREVIEW_WIDTH),
				Height:            int64(PREVIEW_HEIGHT),
				DeviceScaleFactor: 1,
				Mobile:            false,
			}); err != nil {
				return err
			}
			_, err := cdp.Call(ctx, t, emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{
				Features: []*emulation.MediaFeature{
					{Name: "prefers-reduced-motion", Value: "reduce"},
				},
			})
			return err
		}),
		chromedp.Navigate(urlstr),
		chromedp.WaitReady(`.shaper-scope .shaper-custom-dashboard-header, #shaper-error-message`),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			nodes, err := chromedp.Nodes("#shaper-error-message", chromedp.AtLeast(0))(ctx, t)
			if err != nil {
				return err
			}
			if len(nodes) > 0 {
				errorMessage, err := chromedp.Text("#shaper-error-message")(ctx, t)
				if err != nil {
					return err
				}
				return fmt.Errorf("UI Error: %s", errorMessage)
			}
			return nil
		}),
		chromedp.Evaluate[chromedp.Void](`
			(async () => {
				if (document.fonts && document.fonts.ready) {
					await Promise.race([
						document.fonts.ready,
						new Promise(resolve => setTimeout(resolve, 2000)),
					]);
				}
				const imgs = Array.from(document.images || []).filter(img => !img.complete);
				if (imgs.length > 0) {
					await Promise.race([
						Promise.all(imgs.map(img => new Promise(resolve => {
							img.addEventListener("load", resolve, { once: true });
							img.addEventListener("error", resolve, { once: true });
						}))),
						new Promise(resolve => setTimeout(resolve, 2000)),
					]);
				}
				await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
			})()
		`, chromedp.EvalAwaitPromise),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			res, err := cdp.Call(ctx, t, page.CaptureScreenshot, page.CaptureScreenshotParams{
				Format:      page.CaptureScreenshotFormatPng,
				FromSurface: ptr(true),
			})
			if err != nil {
				return err
			}
			screenshot = res.Data
			return nil
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to capture dashboard preview: %w", err)
	}
	if len(screenshot) == 0 {
		return nil, fmt.Errorf("captured empty dashboard preview")
	}
	return screenshot, nil
}

func header(imageURL string) (string, error) {
	if imageURL == "" {
		return "<span></span>", nil
	}

	// Download and convert image to base64 data URL
	base64Image, err := downloadImageAsBase64(imageURL)
	if err != nil {
		return "<span></span>", err
	}

	return `<img src="` + base64Image + `" style="max-height: 40px; margin-left: 35px; object-fit: contain;" />`, nil
}

// isPrivateOrReservedIP checks if an IP address is in a private, loopback,
// link-local, or other reserved range that should not be accessed via SSRF.
func isPrivateOrReservedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	// Loopback (127.0.0.0/8, ::1)
	if ip.IsLoopback() {
		return true
	}
	// Link-local unicast (169.254.0.0/16, fe80::/10) - includes cloud metadata endpoints
	if ip.IsLinkLocalUnicast() {
		return true
	}
	// Link-local multicast
	if ip.IsLinkLocalMulticast() {
		return true
	}
	// Private networks (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7)
	if ip.IsPrivate() {
		return true
	}
	// Unspecified (0.0.0.0, ::)
	if ip.IsUnspecified() {
		return true
	}
	return false
}

// validateImageURLHost resolves the hostname and checks that none of the
// resolved IPs are private or reserved. Returns an error if the URL is unsafe.
func validateImageURLHost(imageURL string) error {
	parsed, err := url.Parse(imageURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}

	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("missing hostname")
	}

	// Check if host is already an IP address
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateOrReservedIP(ip) {
			return fmt.Errorf("private or reserved IP address not allowed: %s", ip)
		}
		return nil
	}

	// Resolve hostname to IP addresses
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("failed to resolve hostname: %w", err)
	}

	if len(ips) == 0 {
		return fmt.Errorf("hostname resolved to no addresses")
	}

	// Check all resolved IPs - reject if any are private/reserved
	for _, ip := range ips {
		if isPrivateOrReservedIP(ip) {
			return fmt.Errorf("hostname resolves to private or reserved IP address: %s", ip)
		}
	}

	return nil
}

func downloadImageAsBase64(imageURL string) (string, error) {
	if strings.HasPrefix(imageURL, "data:") {
		return imageURL, nil
	}

	parsed, err := url.Parse(imageURL)
	if err != nil {
		return "", fmt.Errorf("invalid image URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("unsupported image URL scheme: %s", parsed.Scheme)
	}

	// Validate that the URL doesn't point to a private/reserved IP (SSRF protection)
	if err := validateImageURLHost(imageURL); err != nil {
		return "", fmt.Errorf("URL validation failed: %w", err)
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
		// Disable redirects to prevent SSRF via redirect to internal IPs
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Get(imageURL)
	if err != nil {
		return "", fmt.Errorf("failed to fetch image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to fetch image: status %d", resp.StatusCode)
	}

	const maxImageSize = 10 << 20 // 10 MB
	imageData, err := io.ReadAll(io.LimitReader(resp.Body, maxImageSize))
	if err != nil {
		return "", fmt.Errorf("failed to read image data: %w", err)
	}

	// Determine content type from URL extension or response header
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		// Fallback to guessing from file extension
		ext := strings.ToLower(filepath.Ext(imageURL))
		switch ext {
		case ".jpg", ".jpeg":
			contentType = "image/jpeg"
		case ".png":
			contentType = "image/png"
		case ".gif":
			contentType = "image/gif"
		case ".webp":
			contentType = "image/webp"
		default:
			contentType = "image/jpeg" // Default fallback
		}
	}

	// Convert to base64
	base64String := base64.StdEncoding.EncodeToString(imageData)

	// Return as data URL
	return fmt.Sprintf("data:%s;base64,%s", contentType, base64String), nil
}

func footer(formattedDate string, footerLink string, footerLinkText string) string {
	content := ""
	if footerLink != "" {
		displayText := footerLinkText
		if strings.HasPrefix(footerLink, "https://") || strings.HasPrefix(footerLink, "http://") || strings.HasPrefix(footerLink, "mailto:") {
			if displayText == "" {
				displayText = strings.TrimPrefix(footerLink, "http://")
				displayText = strings.TrimPrefix(displayText, "https://")
				displayText = strings.TrimPrefix(displayText, "mailto:")
			}
			content = `<a href="` + html.EscapeString(footerLink) + `" style="color: var(--shaper-text-color-secondary); text-decoration: none;">` + html.EscapeString(displayText) + `</a>`
		} else {
			if displayText == "" {
				displayText = footerLink
			}
			content = `<span style="color: var(--shaper-text-color-secondary);">` + html.EscapeString(displayText) + `</span>`
		}
	}
	return `
<div style="font-family: var(--shaper-font), ui-sans-serif, system-ui, sans-serif; font-size:7px; width: 100%; margin: 0 35px; display: flex; justify-content: space-between;">
	<span style="color: var(--shaper-text-color-secondary);">` + formattedDate + `</span>
	` + content + `
	<span style="color: var(--shaper-text-color-secondary);">
		<span class="pageNumber"></span>
		<span>/</span>
		<span class="totalPages"></span>
	</span>
</div>`
}

func ptr[T any](v T) *T {
	return &v
}
