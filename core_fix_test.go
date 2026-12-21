package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSafePathsRejectEscape(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"../config.json", "/etc/passwd", "a/../../b", ".hidden/x.jpg", ""} {
		if _, ok := safeJoinWithin(root, rel); ok {
			t.Fatalf("safeJoinWithin accepted %q", rel)
		}
	}
	if p, ok := safeJoinWithin(root, "a/b.jpg"); !ok || !strings.HasPrefix(p, root) {
		t.Fatalf("valid path rejected: %s %v", p, ok)
	}
	if got := sanitizeRelDir("../../etc"); got != "etc" {
		t.Fatalf("sanitizeRelDir=%q", got)
	}
	if got := itemSaveDir(root, "..", true, "../x", true); !strings.HasPrefix(got, root) {
		t.Fatalf("itemSaveDir escape: %s", got)
	}
}

func TestBoundedIntOverflow(t *testing.T) {
	if boundedInt(1e100, 1000) != 1000 || boundedInt(-5, 1000) != 0 {
		t.Fatal("boundedInt overflow/negative")
	}
	opts, _, errStr := buildCrawlOpts(map[string]any{"keyword": "x", "count": 1e100, "min_size_kb": 1e100})
	if errStr != "" || opts.Count > 10000000 || opts.MinSizeKB > 1073741824 {
		t.Fatalf("opts overflow: %+v %s", opts, errStr)
	}
}

func TestTrustedProxyXFF(t *testing.T) {
	req, _ := http.NewRequest("GET", "http://x/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	t.Setenv("IMAGE_SCRAPER_TRUSTED_PROXIES", "")
	if got := clientIPFromRequest(req); got != "203.0.113.9" {
		t.Fatalf("untrusted XFF trusted: %s", got)
	}
	t.Setenv("IMAGE_SCRAPER_TRUSTED_PROXIES", "203.0.113.0/24")
	if got := clientIPFromRequest(req); got != "198.51.100.7" {
		t.Fatalf("trusted XFF ignored: %s", got)
	}
}

func TestNonstandardIPRejected(t *testing.T) {
	for _, h := range []string{"2130706433", "0x7f000001", "127.1", "0177.0.0.1"} {
		if !looksLikeNonstandardIP(h) {
			t.Fatalf("%s not detected", h)
		}
		if err := validateFetchURLContext(context.Background(), "http://"+h+"/x.jpg", ""); err == nil {
			t.Fatalf("%s accepted", h)
		}
	}
}

func TestCancelThenPauseNoDeadlock(t *testing.T) {
	task := newTask("t")
	task.cancel()
	task.pause()
	done := make(chan struct{})
	go func() { task.waitIfPaused(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waitIfPaused deadlock after cancel+pause")
	}
	if !task.isCancelled() || task.paused {
		t.Fatal("cancel state wrong")
	}
}

func TestCanonicalPageURLDedupe(t *testing.T) {
	a := canonicalPageURL("HTTPS://WWW.Example.com:443/album/1/?utm_source=x&b=2&a=1#frag")
	b := canonicalPageURL("http://example.com/album/1?a=1&b=2")
	if a != b {
		t.Fatalf("%s != %s", a, b)
	}
	if !sameSiteURL("https://www.example.com/a", "http://example.com:80/b") {
		t.Fatal("sameSite www/port")
	}
}

func TestConfigCorruptFailsClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldPath, oldErr := configPath, configLoadErr
	defer func() { configPath, configLoadErr = oldPath, oldErr }()
	configPath = path
	configLoadErr = nil
	loadConfig()
	if configLoadErr == nil {
		t.Fatal("corrupt config not flagged")
	}
	if err := saveConfig(); err == nil {
		t.Fatal("saveConfig overwrote corrupt config")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "{broken" {
		t.Fatal("corrupt config overwritten")
	}
}

func TestScheduleTimeValidation(t *testing.T) {
	if _, _, ok := parseScheduleTime("24:99"); ok {
		t.Fatal("invalid schedule time accepted")
	}
	if h, m, ok := parseScheduleTime("08:30"); !ok || h != 8 || m != 30 {
		t.Fatal("valid schedule time rejected")
	}
}

func TestVP8XDimensions(t *testing.T) {
	// VP8X: RIFF....WEBP VP8X size(4) flags(1) reserved(3) width-1(3 LE) height-1(3 LE)
	data := []byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00")
	data = append(data, 0x7f, 0x07, 0x00) // 1920-1
	data = append(data, 0x37, 0x04, 0x00) // 1080-1
	w, h, ok := imageDimensions(data)
	if !ok || w != 1920 || h != 1080 {
		t.Fatalf("VP8X %dx%d ok=%v", w, h, ok)
	}
}

func TestParsePageImagesLazyBasePicture(t *testing.T) {
	html := `<html><head><base href="https://cdn.example.com/imgs/"><link rel="icon" href="/favicon.ico"></head><body>
	<!-- <img src="comment.jpg"> --><template><img src="tpl.jpg"></template>
	<img src="placeholder.gif" data-src="real.jpg">
	<picture><source srcset="small.jpg 400w, big.jpg 1600w"><img src="mid.jpg"></picture>
	<div style="background-image:url(bg.jpg)"></div>
	<a data-href="/album/2">x</a><a rel="next" href="/page/2">next</a>
	</body></html>`
	images, links, base := parsePageImagesBase(html)
	if base != "https://cdn.example.com/imgs/" {
		t.Fatalf("base=%s", base)
	}
	joined := strings.Join(images, " ")
	for _, want := range []string{"real.jpg", "big.jpg", "bg.jpg"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s in %v", want, images)
		}
	}
	for _, bad := range []string{"placeholder", "favicon", "comment.jpg", "tpl.jpg", "mid.jpg", "small.jpg"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("unexpected %s in %v", bad, images)
		}
	}
	lj := strings.Join(links, " ")
	if !strings.Contains(lj, "/album/2") || !strings.Contains(lj, "/page/2") {
		t.Fatalf("links missing: %v", links)
	}
}

func TestExplicitEmptySources(t *testing.T) {
	opts, _, errStr := buildCrawlOpts(map[string]any{"keyword": "x", "sources": []any{}})
	if errStr == "" {
		t.Fatalf("explicit empty sources accepted as all: %+v", opts.Sources)
	}
	opts, _, errStr = buildCrawlOpts(map[string]any{"keyword": "x"})
	if errStr != "" || opts.Sources != nil {
		t.Fatalf("missing sources should mean all (nil): %+v %s", opts.Sources, errStr)
	}
}

func TestListAllLocalFilesDeep(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "a", "b", "c", "d", "e")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 130; i++ {
		name := filepath.Join(deep, strings.Repeat("x", 1)+filepath.Base(deep)+string(rune('a'+i%26))+string(rune('0'+i/26))+".jpg")
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(listAllLocalFiles(root)); got != 130 {
		t.Fatalf("listAllLocalFiles=%d want 130", got)
	}
}
