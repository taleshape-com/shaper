// SPDX-License-Identifier: MPL-2.0

package pdf

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsPrivateOrReservedIP(t *testing.T) {
	tests := []struct {
		name     string
		ip       string
		expected bool
	}{
		// Should be blocked (private/reserved)
		{"loopback IPv4", "127.0.0.1", true},
		{"loopback IPv4 alt", "127.0.0.2", true},
		{"loopback IPv6", "::1", true},
		{"private 10.x", "10.0.0.1", true},
		{"private 10.x alt", "10.255.255.255", true},
		{"private 172.16.x", "172.16.0.1", true},
		{"private 172.31.x", "172.31.255.255", true},
		{"private 192.168.x", "192.168.1.1", true},
		{"link-local IPv4 (metadata)", "169.254.169.254", true},
		{"link-local IPv4", "169.254.1.1", true},
		{"link-local IPv6", "fe80::1", true},
		{"unspecified IPv4", "0.0.0.0", true},
		{"unspecified IPv6", "::", true},

		// Should be allowed (public)
		{"public IPv4", "8.8.8.8", false},
		{"public IPv4 alt", "1.1.1.1", false},
		{"public IPv4 example", "93.184.216.34", false},
		{"public IPv6", "2001:4860:4860::8888", false},
		// Edge cases - 172.15.x and 172.32.x are public
		{"public 172.15.x", "172.15.255.255", false},
		{"public 172.32.x", "172.32.0.1", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip := net.ParseIP(tt.ip)
			assert.NotNil(t, ip, "failed to parse IP: %s", tt.ip)
			result := isPrivateOrReservedIP(ip)
			assert.Equal(t, tt.expected, result, "isPrivateOrReservedIP(%s)", tt.ip)
		})
	}

	// Test nil IP
	t.Run("nil IP", func(t *testing.T) {
		assert.True(t, isPrivateOrReservedIP(nil))
	})
}

func TestValidateImageURLHost(t *testing.T) {
	tests := []struct {
		name      string
		url       string
		wantError bool
	}{
		// Should be blocked
		{"localhost", "http://localhost/image.png", true},
		{"loopback IP", "http://127.0.0.1/image.png", true},
		{"loopback IP with port", "http://127.0.0.1:8080/image.png", true},
		{"AWS metadata", "http://169.254.169.254/latest/meta-data/", true},
		{"private 10.x", "http://10.0.0.1/internal.png", true},
		{"private 172.16.x", "http://172.16.0.1/internal.png", true},
		{"private 192.168.x", "http://192.168.1.1/internal.png", true},
		{"IPv6 loopback", "http://[::1]/image.png", true},
		{"missing hostname", "http:///path", true},

		// Should be allowed
		{"public domain", "https://example.com/image.png", false},
		{"public IP", "http://93.184.216.34/image.png", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateImageURLHost(tt.url)
			if tt.wantError {
				assert.Error(t, err, "expected error for URL: %s", tt.url)
			} else {
				assert.NoError(t, err, "unexpected error for URL: %s", tt.url)
			}
		})
	}
}

func TestDownloadImageAsBase64_DataURL(t *testing.T) {
	dataURL := "data:image/png;base64,iVBORw0KGgo="
	result, err := downloadImageAsBase64(dataURL)
	assert.NoError(t, err)
	assert.Equal(t, dataURL, result)
}

func TestDownloadImageAsBase64_InvalidScheme(t *testing.T) {
	_, err := downloadImageAsBase64("file:///etc/passwd")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported image URL scheme")
}

func TestDownloadImageAsBase64_PrivateIP(t *testing.T) {
	_, err := downloadImageAsBase64("http://127.0.0.1/image.png")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "private or reserved IP")
}

func TestDownloadImageAsBase64_MetadataEndpoint(t *testing.T) {
	_, err := downloadImageAsBase64("http://169.254.169.254/latest/meta-data/")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "private or reserved IP")
}

func TestValidateImageDataURL_AndHeaderInjection(t *testing.T) {
	t.Run("accepts valid base64 image data URLs and canonicalizes", func(t *testing.T) {
		valid := []struct {
			name string
			in   string
			want string
		}{
			{"png", "data:image/png;base64,iVBORw0KGgo=", "data:image/png;base64,iVBORw0KGgo="},
			{"uppercase prefix and MIME", "DATA:IMAGE/PNG;BASE64,iVBORw0KGgo=", "data:image/png;base64,iVBORw0KGgo="},
			{"jpg normalized to jpeg", "data:image/jpg;base64,iVBORw0KGgo=", "data:image/jpeg;base64,iVBORw0KGgo="},
			{"svg+xml with charset param", "data:image/svg+xml;charset=utf-8;base64,PHN2Zz48L3N2Zz4=", "data:image/svg+xml;base64,PHN2Zz48L3N2Zz4="},
			{"whitespace in base64 stripped", "data:image/png;base64, iVBOR\nw0KGgo= ", "data:image/png;base64,iVBORw0KGgo="},
			{"unpadded base64 canonicalized", "data:image/png;base64,iVBORw0KGgo", "data:image/png;base64,iVBORw0KGgo="},
		}
		for _, tc := range valid {
			t.Run(tc.name, func(t *testing.T) {
				got, err := validateImageDataURL(tc.in)
				assert.NoError(t, err)
				assert.Equal(t, tc.want, got)

				h, err := header(context.Background(), tc.in)
				assert.NoError(t, err)
				assert.Contains(t, h, `<img src="`+tc.want+`"`)
			})
		}
	})

	t.Run("rejects markup injection and unsafe data URLs", func(t *testing.T) {
		malicious := []struct {
			name string
			in   string
		}{
			{"attribute breakout in data URL", `data:image/png;base64,iVBORw0KGgo=" /><h1>INJECTED</h1><img src="`},
			{"attribute breakout without base64", `data:," /><h1>INJECTED</h1><img src="`},
			{"attribute breakout in MIME params", `data:image/png;x="/><b>hi</b>";base64,iVBORw0KGgo=`},
			{"attribute breakout in charset param", `data:image/png;charset="/><h1>INJECTED</h1>";base64,iVBORw0KGgo=`},
			{"text/html data URL", `data:text/html;base64,PGgxPmh5PC9oMT4=`},
			{"non-base64 svg markup", `data:image/svg+xml,<svg onload=alert(1)></svg>`},
			{"javascript-like payload after data:", `data:image/png;base64,not!valid@base64`},
			{"invalid base64 padding only", `data:image/png;base64,====`},
			{"misplaced base64 padding", `data:image/png;base64,iVB=ORw0KGgo=`},
			{"excess base64 padding", `data:image/png;base64,iVBORw0KGgo===`},
			{"control char in base64", "data:image/png;base64,iVBOR\x00w0KGgo="},
			{"missing comma", `data:image/png;base64`},
			{"empty payload", `data:image/png;base64,`},
			{"uppercase DATA: markup injection", `DATA:," /><div style="color:red">PWN</div>`},
		}
		for _, tc := range malicious {
			t.Run(tc.name, func(t *testing.T) {
				h, err := header(context.Background(), tc.in)
				assert.Error(t, err)
				assert.Equal(t, "<span></span>", h)
				assert.NotContains(t, h, "INJECTED")
				assert.NotContains(t, h, "PWN")
			})
		}
	})

	t.Run("rejects oversized data URL before decoding", func(t *testing.T) {
		oversized := "data:image/png;base64," + strings.Repeat(" ", maxHeaderDataURLRawLength)
		_, err := validateImageDataURL(oversized)
		assert.Error(t, err)
	})

	t.Run("redacts data URL payload for logs", func(t *testing.T) {
		assert.Equal(t, "data:image/png;base64,<redacted>", redactImageURLForLog("data:image/png;base64,SECRET_PAYLOAD"))
	})
}

func TestResolveFetchedImageMIMEType(t *testing.T) {
	pngMagic := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	icoMagic := []byte{0x00, 0x00, 0x01, 0x00, 0x01, 0x00}
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)

	t.Run("strips MIME parameters and accepts valid image types", func(t *testing.T) {
		mt, err := resolveFetchedImageMIMEType(`image/png; charset=binary`, "https://example.com/logo", pngMagic)
		assert.NoError(t, err)
		assert.Equal(t, "image/png", mt)

		mt, err = resolveFetchedImageMIMEType(`image/png; x="/><h1>INJECTED</h1>"`, "https://example.com/logo", pngMagic)
		assert.NoError(t, err)
		assert.Equal(t, "image/png", mt)

		mt, err = resolveFetchedImageMIMEType(`image/jpg`, "https://example.com/logo", pngMagic)
		assert.NoError(t, err)
		assert.Equal(t, "image/jpeg", mt)
	})

	t.Run("rejects malicious Content-Type header injection", func(t *testing.T) {
		_, err := resolveFetchedImageMIMEType(`image/png" /><h1>INJECTED</h1>`, "https://example.com/logo.png", pngMagic)
		assert.Error(t, err)
	})

	t.Run("rejects non-image Content-Type", func(t *testing.T) {
		_, err := resolveFetchedImageMIMEType(`text/html; charset=utf-8`, "https://example.com/logo.png", pngMagic)
		assert.Error(t, err)
	})

	t.Run("sniffs valid image when Content-Type is empty or octet-stream", func(t *testing.T) {
		mt, err := resolveFetchedImageMIMEType("", "https://example.com/logo", pngMagic)
		assert.NoError(t, err)
		assert.Equal(t, "image/png", mt)

		mt, err = resolveFetchedImageMIMEType("application/octet-stream", "https://example.com/logo", icoMagic)
		assert.NoError(t, err)
		assert.Equal(t, "image/x-icon", mt)

		mt, err = resolveFetchedImageMIMEType("application/octet-stream", "https://example.com/logo.svg?v=1#frag", svgBytes)
		assert.NoError(t, err)
		assert.Equal(t, "image/svg+xml", mt)
	})

	t.Run("rejects HTML body even when URL has image extension and Content-Type is empty", func(t *testing.T) {
		_, err := resolveFetchedImageMIMEType("", "https://example.com/logo.png", []byte("<html><body>login</body></html>"))
		assert.Error(t, err)

		_, err = resolveFetchedImageMIMEType("application/octet-stream", "https://example.com/logo.svg", []byte("<!DOCTYPE html><html></html>"))
		assert.Error(t, err)
	})
}

func TestFooter_EscapesAllFields(t *testing.T) {
	out := footer(`<script>alert(1)</script>`, `https://example.com/" onclick="alert(1)`, `<img src=x onerror=alert(1)>`)
	assert.NotContains(t, out, `<script>`)
	assert.NotContains(t, out, `" onclick="`)
	assert.NotContains(t, out, `<img src=x`)
	assert.Contains(t, out, `&lt;script&gt;alert(1)&lt;/script&gt;`)
	assert.Contains(t, out, `&lt;img src=x onerror=alert(1)&gt;`)

	jsLink := footer("2026-01-01", "javascript:alert(1)", "Click")
	assert.NotContains(t, jsLink, `href=`)
	assert.Contains(t, jsLink, `<span`)
}
