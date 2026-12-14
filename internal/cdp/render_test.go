package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCDPRendererRealChromium is the gated integration proof for the Phase 3
// renderer: real Chromium, isolated contexts through the SSRF proxy, no
// leftover targets, prompt disposal on cancel. It needs a Chromium binary
// and public-internet egress (example.com), so it runs only under
// DAD_CDP_RENDER_TEST=1 — the docker e2e (scripts/e2e.sh) covers the same
// ground in CI against the real image.
func TestCDPRendererRealChromium(t *testing.T) {
	if os.Getenv("DAD_CDP_RENDER_TEST") != "1" {
		t.Skip("set DAD_CDP_RENDER_TEST=1 to run against a real Chromium")
	}
	bin := ""
	for _, name := range []string{"chromium", "google-chrome", "google-chrome-stable", "chrome", "/usr/bin/chromium"} {
		if p, err := exec.LookPath(name); err == nil {
			bin = p
			break
		}
	}
	if bin == "" {
		t.Skip("no chromium binary on PATH")
	}
	const port = "127.0.0.1:9223"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
		"--disable-quic",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		// Isolated profile: the default profile dir can carry a stale
		// singleton lock from a killed browser, which makes Chromium exit
		// immediately and the debugging endpoint never come up.
		"--user-data-dir="+filepath.Join(t.TempDir(), "chrome"),
		"--remote-debugging-address=127.0.0.1", "--remote-debugging-port=9223",
		"about:blank")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("launch chromium: %v", err)
	}
	defer func() { _ = cmd.Process.Kill() }()

	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get("http://" + port + "/json/version")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("chromium debugging endpoint never came up: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	pageTargets := func() int {
		resp, err := http.Get("http://" + port + "/json/list")
		if err != nil {
			return -1
		}
		defer resp.Body.Close()
		var targets []struct {
			Type string `json:"type"`
		}
		if json.NewDecoder(resp.Body).Decode(&targets) != nil {
			return -1
		}
		n := 0
		for _, tg := range targets {
			if tg.Type == "page" {
				n++
			}
		}
		return n
	}
	baseline := pageTargets()
	if baseline < 1 {
		t.Fatalf("baseline page targets = %d", baseline)
	}

	r := NewCDPRenderer(port)

	t.Run("renders public page", func(t *testing.T) {
		rctx, rcancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer rcancel()
		page, err := r.Render(rctx, "https://example.com/")
		if err != nil {
			t.Fatalf("render example.com: %v", err)
		}
		if page.StatusCode != 200 {
			t.Fatalf("status = %d, want 200", page.StatusCode)
		}
		if !strings.Contains(page.HTML, "Example Domain") {
			t.Fatalf("html missing expected content: %.200s", page.HTML)
		}
		if !strings.Contains(page.FinalURL, "example.com") {
			t.Fatalf("final URL = %q", page.FinalURL)
		}
	})

	t.Run("renders plaintext http via proxy absolute-form", func(t *testing.T) {
		rctx, rcancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer rcancel()
		page, err := r.Render(rctx, "http://example.com/")
		if err != nil {
			t.Fatalf("render http example.com: %v", err)
		}
		if page.StatusCode != 200 || !strings.Contains(page.HTML, "Example Domain") {
			t.Fatalf("status=%d html=%.120s", page.StatusCode, page.HTML)
		}
	})

	t.Run("blocks loopback and metadata", func(t *testing.T) {
		for _, u := range []string{"http://127.0.0.1:9223/json/version", "http://169.254.169.254/"} {
			rctx, rcancel := context.WithTimeout(context.Background(), 15*time.Second)
			_, err := r.Render(rctx, u)
			rcancel()
			if !errors.Is(err, ErrRenderBlocked) {
				t.Errorf("render %s: err = %v, want ErrRenderBlocked", u, err)
			}
		}
		if _, err := r.Render(context.Background(), "file:///etc/passwd"); !errors.Is(err, ErrRenderBlocked) {
			t.Errorf("render file://: err = %v, want ErrRenderBlocked", err)
		}
	})

	t.Run("cancel disposes context promptly", func(t *testing.T) {
		rctx, rcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, err := r.Render(rctx, "https://en.wikipedia.org/wiki/Internet")
		rcancel()
		if err == nil {
			t.Fatal("cancelled render returned no error")
		}
		// Context disposal is deferred with a fresh context: the target
		// must vanish promptly even though the render ctx is dead.
		limit := time.Now().Add(3 * time.Second)
		for time.Now().Before(limit) {
			if pageTargets() <= baseline {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("page targets did not return to baseline %d within 3s of cancel (now %d)", baseline, pageTargets())
	})

	// Sequential renders must not accumulate targets.
	for i := 0; i < 3; i++ {
		rctx, rcancel := context.WithTimeout(context.Background(), 25*time.Second)
		_, err := r.Render(rctx, "https://example.com/")
		rcancel()
		if err != nil {
			t.Fatalf("sequential render %d: %v", i, err)
		}
	}
	if got := pageTargets(); got != baseline {
		t.Fatalf("page targets after sequential renders = %d, want baseline %d", got, baseline)
	}
}
