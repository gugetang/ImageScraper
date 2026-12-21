package main

import (
	"strings"
	"testing"
	"time"
)

const bingFixture = `<div class="imgpt"><a class="iusc" m="{&quot;mid&quot;:&quot;abc&quot;,&quot;murl&quot;:&quot;https://example.com/a.jpg?x=1&amp;y=2&quot;,&quot;turl&quot;:&quot;https://tse1.mm.bing.net/th?id=OIP.a&quot;}" href="/images/search?view=detail"><img src="thumb"></a><div class="img_info"><span>1920 x 1080 · jpeg</span></div></div>
<div class="imgpt"><a class="iusc" m="{&quot;murl&quot;:&quot;https://example.com/a.jpg?x=1&amp;y=2&quot;,&quot;turl&quot;:&quot;https://tse2.mm.bing.net/th?id=OIP.a2&quot;}"></a><div class="img_info">1920 x 1080</div></div>
<div class="imgpt"><a class="iusc" m='{"murl":"https://cdn.example.org/b.png","turl":"https://tse3.mm.bing.net/th?id=OIP.b"}'></a><div class="img_info">800 × 600 · png</div></div>
<div class="imgpt"><a class="iusc" m="{&quot;murl&quot;:&quot;https://example.com/c.webp&quot;}"></a></div>`

func TestParseBingImages(t *testing.T) {
	hits := parseBingImages(bingFixture)
	if len(hits) != 3 {
		t.Fatalf("应解析 3 张（去重后）， got %d: %+v", len(hits), hits)
	}
	if hits[0].URL != "https://example.com/a.jpg?x=1&y=2" {
		t.Errorf("murl 实体解码错误: %s", hits[0].URL)
	}
	if !hits[0].Known || hits[0].Width != 1920 || hits[0].Height != 1080 {
		t.Errorf("宽高提取错误: %+v", hits[0])
	}
	if hits[1].URL != "https://cdn.example.org/b.png" || hits[1].Width != 800 || hits[1].Height != 600 {
		t.Errorf("单引号 m 属性解析错误: %+v", hits[1])
	}
	if hits[2].Known {
		t.Errorf("无尺寸信息不应 Known: %+v", hits[2])
	}
	for _, h := range hits {
		if strings.Contains(h.URL, "mm.bing.net") {
			t.Errorf("不应取缩略图 turl: %s", h.URL)
		}
	}
}

func TestBingBlocked(t *testing.T) {
	if !bingBlocked("<html>Please complete the captcha</html>") {
		t.Error("验证页应识别")
	}
	if bingBlocked(bingFixture) {
		t.Error("正常结果页不应误判")
	}
}

const googleFixture = `<script>AF_initDataCallback({data:[["https://example.com/big.jpg",2560,1440],["https://encrypted-tbn0.gstatic.com/images?q=tbn:abc",300,200],["https://www.google.com/logo.png",500,200],["https://fonts.gstatic.com/s/x.png",100,100],["https://example.com/page.html",800,600],["https://cdn.example.org/photo.png?x=1\u0026y=2",1024,768]]})</script>
<img src="https://example.com/extra.webp">
<a href="https://example.com/big.jpg">dup</a>`

func TestParseGoogleImages(t *testing.T) {
	hits := parseGoogleImages(googleFixture)
	urls := map[string]googleHit{}
	for _, h := range hits {
		urls[h.URL] = h
		if strings.Contains(h.URL, "gstatic.com") || strings.Contains(h.URL, "google.com") {
			t.Errorf("应排除 Google/缩略图域名: %s", h.URL)
		}
	}
	big, ok := urls["https://example.com/big.jpg"]
	if !ok || !big.Known || big.Width != 2560 || big.Height != 1440 {
		t.Errorf("三元组原图解析错误: %+v ok=%v", big, ok)
	}
	if _, ok := urls["https://cdn.example.org/photo.png?x=1&y=2"]; !ok {
		t.Errorf("\\u0026 转义应还原, got %v", urls)
	}
	if _, ok := urls["https://example.com/extra.webp"]; !ok {
		t.Errorf("直链兜底应补漏 extra.webp, got %v", urls)
	}
	if _, ok := urls["https://example.com/page.html"]; ok {
		t.Error("非图片三元组不应收")
	}
	if len(hits) != 3 {
		t.Errorf("应共 3 张, got %d: %+v", len(hits), hits)
	}
}

func TestGoogleBlocked(t *testing.T) {
	if !googleBlocked(`<a href="https://consent.google.com/s">Before you continue</a>`) {
		t.Error("consent 页应识别")
	}
	if googleBlocked(googleFixture) {
		t.Error("正常结果页不应误判")
	}
}

func TestNormalizeSources(t *testing.T) {
	got := normalizeSources([]string{"wikimedia", "Bing", "bing", "unknown", " wallhaven "})
	want := []string{"bing", "wallhaven", "wikimedia"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("normalizeSources=%v want %v", got, want)
	}
	if normalizeSources(nil) != nil || normalizeSources([]string{"nope"}) != nil {
		t.Error("空/全未知应返回 nil=全部源")
	}
	if !sourceEnabled(nil, "google") || sourceEnabled([]string{"bing"}, "google") || !sourceEnabled([]string{"bing"}, "bing") {
		t.Error("sourceEnabled 逻辑错误")
	}
}

// 兜底链只跑所选源：只选 wikimedia 时不应请求 bing/google/wallhaven/openverse
func TestCollectFromCategorySourceFilter(t *testing.T) {
	old := taskFetchFn
	defer func() { taskFetchFn = old }()
	var requested []string
	taskFetchFn = func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		requested = append(requested, rawURL)
		return []byte(`{"query":{"pages":{}}}`), "application/json", rawURL, nil
	}
	log := func(string) {}
	collectFromCategory(nil, nil, "cat", "", 5, 0, -1, log, nil, nil, []string{"wikimedia"})
	if len(requested) != 1 || !strings.Contains(requested[0], "commons.wikimedia.org") {
		t.Errorf("只选 wikimedia 应只请求它, got %v", requested)
	}

	// sources 为空=全部：bing 先行，bing 有结果就不再往后
	requested = nil
	taskFetchFn = func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		requested = append(requested, rawURL)
		if strings.Contains(rawURL, "bing.com") {
			return []byte(bingFixture), "text/html", rawURL, nil
		}
		return []byte(`{}`), "application/json", rawURL, nil
	}
	results := collectFromCategory(nil, nil, "cat", "", 2, 0, -1, log, nil, nil, nil)
	if len(results) != 2 || len(requested) != 1 || !strings.Contains(requested[0], "bing.com") {
		t.Errorf("全部源应 Bing 先行且够数即停, results=%d requested=%v", len(results), requested)
	}
}

// buildCrawlOpts 解析 sources 并清洗
func TestBuildCrawlOptsSources(t *testing.T) {
	opts, _, errStr := buildCrawlOpts(map[string]any{
		"keyword": "cat",
		"sources": []any{"google", "bing", "bogus"},
	})
	if errStr != "" {
		t.Fatal(errStr)
	}
	if strings.Join(opts.Sources, ",") != "bing,google" {
		t.Errorf("opts.Sources=%v", opts.Sources)
	}
	opts2, _, _ := buildCrawlOpts(map[string]any{"keyword": "cat"})
	if opts2.Sources != nil {
		t.Errorf("旧任务无 sources 应为 nil=全部, got %v", opts2.Sources)
	}
}

// 采集模式三档：当前页面/当前页面+子链(默认,不限深度)/选中页面；旧值映射
func TestDepthMode(t *testing.T) {
	cases := []struct {
		body map[string]any
		want int
	}{
		{map[string]any{"categories": []any{"scenery"}}, -1}, // 缺失=默认当前页面+子链
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(-1)}, -1},
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(0)}, 0},
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(1)}, -1},                     // 旧子链1并入子链不限深度
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(2)}, -1},                     // 旧子链2
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(3)}, -1},                     // 旧子链3
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(99)}, -1},                    // 旧大深度并入子链
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(-2), "crawl_all": true}, -2}, // 选中优先
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(0), "crawl_all": true}, -1},  // 旧所有页面
		{map[string]any{"categories": []any{"scenery"}, "depth": "all"}, -1},
		{map[string]any{"categories": []any{"scenery"}, "depth": "sublink"}, -1},
		{map[string]any{"categories": []any{"scenery"}, "depth": "selected"}, -2},
		{map[string]any{"categories": []any{"scenery"}, "depth": "bogus"}, -1}, // 非法=默认子链
		{map[string]any{"categories": []any{"scenery"}, "depth": float64(-5)}, -1},
	}
	for i, c := range cases {
		opts, _, errStr := buildCrawlOpts(c.body)
		if errStr != "" {
			t.Fatalf("case %d: %s", i, errStr)
		}
		if opts.Depth != c.want {
			t.Errorf("case %d depth=%d want %d", i, opts.Depth, c.want)
		}
		if opts.RetryCount != 0 {
			t.Errorf("case %d retry_count 缺失应默认 0, got %d", i, opts.RetryCount)
		}
	}
	if depthPageLimit(-1) != 0 || depthPageLimit(0) != 1 ||
		depthPageLimit(1) != 0 || depthPageLimit(3) != 0 || depthPageLimit(-2) != 1 {
		t.Error("depthPageLimit 逻辑错误")
	}
	if depthModeName(-1) != "当前页面+子链" || depthModeName(0) != "当前页面" ||
		depthModeName(2) != "当前页面+子链" || depthModeName(-2) != "选中页面" {
		t.Error("depthModeName 错误")
	}
}

// 当前页面模式只翻 1 页；子链不限深度翻页（本夹具第 2 页全重复才停）
func TestCollectDepthPageLimit(t *testing.T) {
	old := taskFetchFn
	defer func() { taskFetchFn = old }()
	var requested []string
	taskFetchFn = func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		requested = append(requested, rawURL)
		return []byte(bingFixture), "text/html", rawURL, nil
	}
	log := func(string) {}
	collectFromCategory(nil, nil, "cat", "", 100, 0, 0, log, nil, nil, []string{"bing"})
	if len(requested) != 1 {
		t.Errorf("当前页面应只请求 1 页, got %d %v", len(requested), requested)
	}
	requested = nil
	collectFromCategory(nil, nil, "cat", "", 100, 0, 1, log, nil, nil, []string{"bing"})
	if len(requested) != 2 {
		t.Errorf("旧子链1并入子链不限深度应翻到重复页才停（2 页）, got %d %v", len(requested), requested)
	}
}
