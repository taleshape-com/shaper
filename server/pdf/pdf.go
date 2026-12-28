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
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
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
)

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
				logger.Warn("failed to load header image for pdf", slog.String("image", redactImageURLForLog(headerImage)), slog.String("dashboard", dashboardId), slog.Any("error", err))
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

func header(imageURL string) (string, error) {
	if imageURL == "" {
		return "<span></span>", nil
	}

	// Download and convert image to base64 data URL
	base64Image, err := downloadImageAsBase64(imageURL)
	if err != nil {
		return "<span></span>", err
	}

	return `<img src="` + html.EscapeString(base64Image) + `" style="max-height: 40px; margin-left: 35px; object-fit: contain;" />`, nil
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

const (
	maxHeaderImageSize        = 10 << 20 // 10 MB decoded image limit
	maxHeaderDataURLRawLength = 16 << 20 // 16 MB raw data URL cap before decoding
)

var allowedHeaderImageMIMETypes = map[string]bool{
	"image/png":                true,
	"image/jpeg":               true,
	"image/gif":                true,
	"image/webp":               true,
	"image/svg+xml":            true,
	"image/avif":               true,
	"image/bmp":                true,
	"image/x-icon":             true,
	"image/vnd.microsoft.icon": true,
}

func redactImageURLForLog(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= len("data:") && strings.EqualFold(trimmed[:len("data:")], "data:") {
		if meta, _, ok := strings.Cut(trimmed, ","); ok {
			if len(meta) > 128 {
				meta = meta[:128] + "..."
			}
			return meta + ",<redacted>"
		}
	}
	if len(trimmed) > 256 {
		return trimmed[:256] + "..."
	}
	return trimmed
}

func isSafeCharsetToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' && c != '.' && c != '+' {
			return false
		}
	}
	return true
}

func normalizeHeaderImageMIMEType(raw string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "", false
	}
	return canonicalHeaderImageMIMEType(mediaType)
}

func canonicalHeaderImageMIMEType(mediaType string) (string, bool) {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "image/jpg" {
		mediaType = "image/jpeg"
	}
	if !allowedHeaderImageMIMETypes[mediaType] {
		return "", false
	}
	return mediaType, true
}

// validateImageDataURL validates that raw is a safe base64-encoded image data URL
// (data:<allowed-image-mime>[;charset=...];base64,<valid-base64>) and returns a canonical
// re-encoded data URL that cannot break out of an HTML attribute.
func validateImageDataURL(raw string) (string, error) {
	if len(raw) > maxHeaderDataURLRawLength {
		return "", fmt.Errorf("data URL exceeds maximum size")
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < len("data:") || !strings.EqualFold(trimmed[:len("data:")], "data:") {
		return "", fmt.Errorf("invalid data URL prefix")
	}
	rest := trimmed[len("data:"):]
	meta, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return "", fmt.Errorf("malformed data URL: missing comma")
	}

	// Require ;base64 as the final metadata parameter.
	lastSemi := strings.LastIndex(meta, ";")
	if lastSemi < 0 || !strings.EqualFold(strings.TrimSpace(meta[lastSemi+1:]), "base64") {
		return "", fmt.Errorf("data URL must be base64-encoded")
	}
	rawMediaType := meta[:lastSemi]
	parsedType, params, parseErr := mime.ParseMediaType(rawMediaType)
	if parseErr != nil {
		return "", fmt.Errorf("invalid media type in data URL")
	}
	for k, v := range params {
		if !strings.EqualFold(k, "charset") {
			return "", fmt.Errorf("unsupported parameter %q in data URL", k)
		}
		if !isSafeCharsetToken(v) {
			return "", fmt.Errorf("invalid charset parameter in data URL")
		}
	}
	mediaType, ok := canonicalHeaderImageMIMEType(parsedType)
	if !ok {
		return "", fmt.Errorf("unsupported image MIME type in data URL")
	}

	// Strip ASCII whitespace allowed in base64 payloads, reject any other characters via strict decoding.
	cleanPayload := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, payload)
	if cleanPayload == "" {
		return "", fmt.Errorf("empty data URL payload")
	}
	// Reject oversized payloads before allocating a full decode buffer.
	if base64.StdEncoding.DecodedLen(len(cleanPayload)) > maxHeaderImageSize+3 {
		return "", fmt.Errorf("data URL image exceeds maximum size of %d bytes", maxHeaderImageSize)
	}

	decoded, err := base64.StdEncoding.DecodeString(cleanPayload)
	if err != nil {
		// Accept unpadded base64 only if strictly valid under RawStdEncoding.
		if !strings.Contains(cleanPayload, "=") {
			decoded, err = base64.RawStdEncoding.DecodeString(cleanPayload)
		}
		if err != nil {
			return "", fmt.Errorf("invalid base64 payload in data URL: %w", err)
		}
	}
	if len(decoded) == 0 {
		return "", fmt.Errorf("empty data URL payload")
	}
	if len(decoded) > maxHeaderImageSize {
		return "", fmt.Errorf("data URL image exceeds maximum size of %d bytes", maxHeaderImageSize)
	}

	return fmt.Sprintf("data:%s;base64,%s", mediaType, base64.StdEncoding.EncodeToString(decoded)), nil
}

func resolveFetchedImageMIMEType(headerContentType string, imageURL string, imageData []byte) (string, error) {
	if strings.TrimSpace(headerContentType) != "" {
		if mt, ok := normalizeHeaderImageMIMEType(headerContentType); ok {
			return mt, nil
		}
		// Allow generic octet-stream to fall back to sniffing/extension check;
		// reject explicitly non-image types (e.g. text/html) or malformed headers.
		mediaType, _, err := mime.ParseMediaType(headerContentType)
		if err != nil || !strings.EqualFold(mediaType, "application/octet-stream") {
			return "", fmt.Errorf("unsupported image Content-Type")
		}
	}

	detected := http.DetectContentType(imageData)
	if sniffed, ok := normalizeHeaderImageMIMEType(detected); ok {
		return sniffed, nil
	}

	// Only fall back to URL extension when sniffing returned a generic/ambiguous type
	// (e.g. SVG/AVIF sniffed as text/plain, text/xml, or application/octet-stream),
	// never for explicitly non-image sniffed payloads like text/html.
	detectedBase, _, _ := mime.ParseMediaType(detected)
	switch strings.ToLower(detectedBase) {
	case "application/octet-stream", "text/plain", "text/xml":
		if parsed, err := url.Parse(imageURL); err == nil {
			switch strings.ToLower(path.Ext(parsed.Path)) {
			case ".jpg", ".jpeg":
				return "image/jpeg", nil
			case ".png":
				return "image/png", nil
			case ".gif":
				return "image/gif", nil
			case ".webp":
				return "image/webp", nil
			case ".svg":
				return "image/svg+xml", nil
			case ".avif":
				return "image/avif", nil
			case ".bmp":
				return "image/bmp", nil
			case ".ico":
				return "image/x-icon", nil
			}
		}
	}

	return "", fmt.Errorf("could not determine supported image Content-Type")
}

func downloadImageAsBase64(imageURL string) (string, error) {
	trimmedURL := strings.TrimSpace(imageURL)
	if len(trimmedURL) >= len("data:") && strings.EqualFold(trimmedURL[:len("data:")], "data:") {
		return validateImageDataURL(trimmedURL)
	}

	parsed, err := url.Parse(trimmedURL)
	if err != nil {
		return "", fmt.Errorf("invalid image URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("unsupported image URL scheme: %s", parsed.Scheme)
	}

	// Validate that the URL doesn't point to a private/reserved IP (SSRF protection)
	if err := validateImageURLHost(trimmedURL); err != nil {
		return "", fmt.Errorf("URL validation failed: %w", err)
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
		// Disable redirects to prevent SSRF via redirect to internal IPs
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Get(trimmedURL)
	if err != nil {
		return "", fmt.Errorf("failed to fetch image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to fetch image: status %d", resp.StatusCode)
	}

	imageData, err := io.ReadAll(io.LimitReader(resp.Body, maxHeaderImageSize+1))
	if err != nil {
		return "", fmt.Errorf("failed to read image data: %w", err)
	}
	if len(imageData) == 0 {
		return "", fmt.Errorf("empty image response")
	}
	if len(imageData) > maxHeaderImageSize {
		return "", fmt.Errorf("image exceeds maximum size of %d bytes", maxHeaderImageSize)
	}

	contentType, err := resolveFetchedImageMIMEType(resp.Header.Get("Content-Type"), trimmedURL, imageData)
	if err != nil {
		return "", err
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
	<span style="color: var(--shaper-text-color-secondary);">` + html.EscapeString(formattedDate) + `</span>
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
