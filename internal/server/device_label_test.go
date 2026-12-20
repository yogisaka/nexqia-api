// internal/server/device_label_test.go
package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// helper: build a gin test context carrying X-Device-Id and the given User-Agent.
func newDeviceContext(t *testing.T, ua string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/x", nil)
	c.Request.Header.Set("X-Device-Id", "device-123")
	if ua != "" {
		c.Request.Header.Set("User-Agent", ua)
	}
	return c
}

// @AC-1 Chrome on Linux → "Chrome on Linux"
func TestDeviceLabelChromeOnLinux(t *testing.T) {
	c := newDeviceContext(t, "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	_, label, _, err := deviceHeaders(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if label != "Chrome on Linux" {
		t.Errorf("expected %q, got %q", "Chrome on Linux", label)
	}
}

// @AC-1 Edge on Windows → "Edge on Windows"
func TestDeviceLabelEdgeOnWindows(t *testing.T) {
	c := newDeviceContext(t, "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Edg/120.0.0.0")
	_, label, _, err := deviceHeaders(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if label != "Edge on Windows" {
		t.Errorf("expected %q, got %q", "Edge on Windows", label)
	}
}

// @AC-1 Firefox on Mac → "Firefox on macOS"
func TestDeviceLabelFirefoxOnMac(t *testing.T) {
	c := newDeviceContext(t, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:120.0) Gecko/20100101 Firefox/120.0")
	_, label, _, err := deviceHeaders(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if label != "Firefox on macOS" {
		t.Errorf("expected %q, got %q", "Firefox on macOS", label)
	}
}

// @AC-1 Safari on iPhone → "Safari on iPhone"
func TestDeviceLabelSafariOnIPhone(t *testing.T) {
	c := newDeviceContext(t, "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1")
	_, label, _, err := deviceHeaders(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if label != "Safari on iPhone" {
		t.Errorf("expected %q, got %q", "Safari on iPhone", label)
	}
}

// @AC-2 empty UA → "Perangkat tidak dikenal" (fallback bahasa Indonesia tunggal)
func TestDeviceLabelEmptyUserAgent(t *testing.T) {
	c := newDeviceContext(t, "")
	_, label, _, err := deviceHeaders(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if label != "Perangkat tidak dikenal" {
		t.Errorf("expected %q, got %q", "Perangkat tidak dikenal", label)
	}
}

// @AC-1 unrecognized UA → fallback tunggal "Perangkat tidak dikenal"
func TestDeviceLabelUnknownUserAgent(t *testing.T) {
	c := newDeviceContext(t, "TestAgent/1.0")
	_, label, _, err := deviceHeaders(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "Perangkat tidak dikenal"
	if label != want {
		t.Errorf("expected %q, got %q", want, label)
	}
}

// @AC-2 UA longer than 255 chars → final label truncated to ≤255
func TestDeviceLabelTruncatedTo255(t *testing.T) {
	longUA := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0.0.0 " + strings.Repeat("x", 300)
	c := newDeviceContext(t, longUA)
	_, label, _, err := deviceHeaders(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(label) > 255 {
		t.Errorf("expected label ≤255 chars, got %d", len(label))
	}
	if !strings.HasPrefix(label, "Chrome on Windows") {
		t.Errorf("expected prefix %q, got %q", "Chrome on Windows", label)
	}
}
