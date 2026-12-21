package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// 选中页面模式（depth=-2）：只采勾选页面本身+同图集分页 ?p=N，
// 推荐/兄弟图集不采；勾选分类页也只采该页本身，不跟子链图集。
func TestSelectedPageMode(t *testing.T) {
	forced := "www.xsnvshen.com/高清套图"
	items := collectFromURLFetch("https://www.xsnvshen.com/album/23861", depthSelected, 0, func(string) {}, nil, &forced, fakeAlbumPages())
	if len(items) != 2 {
		t.Fatalf("选中图集应采本页+分页共 2 张，实际 %d: %+v", len(items), items)
	}
	albumA := "王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出"
	for _, it := range items {
		if strings.Contains(it.URL, "23862") {
			t.Fatalf("推荐图集不应采: %+v", it)
		}
		if it.Sub != forced || it.Album != albumA {
			t.Fatalf("分页应归同一图集 %s/%s，实际 %+v", forced, albumA, it)
		}
	}
	// 勾选分类/标签页：只采该页封面，不跟子链下的图集
	items = collectFromURLFetch("https://www.xsnvshen.com/album/t108/", depthSelected, 0, func(string) {}, nil, &forced, fakeAlbumPages())
	if len(items) != 1 || !strings.Contains(items[0].URL, "cover/1.jpg") {
		t.Fatalf("选中分类页应只采本页 1 张封面，实际 %+v", items)
	}
}

func TestPaginationLink(t *testing.T) {
	cases := []struct {
		start, cand string
		want        bool
	}{
		{"https://example.com/album/23861", "https://example.com/album/23861?p=2", true},
		{"https://example.com/album/23861?p=2", "https://example.com/album/23861?p=3", true},
		{"https://example.com/album/23861?p=2", "https://example.com/album/23861", true},
		{"https://example.com/album/23861", "https://example.com/album/23862", false},          // 推荐/兄弟
		{"https://example.com/album/23861", "https://example.com/album/23861?sort=hot", false}, // 非分页参数
		{"https://example.com/album/23861", "https://other.com/album/23861?p=2", false},        // 跨域
	}
	for _, c := range cases {
		if got := isPaginationLink(c.start, c.cand); got != c.want {
			t.Errorf("isPaginationLink(%q,%q)=%v，期望 %v", c.start, c.cand, got, c.want)
		}
	}
}

// depth=-2/selected_only 解析为选中页面且不整站；提取标签时按子链不限深度递归建树
func TestSelectedModeParse(t *testing.T) {
	opts, _, errStr := buildCrawlOpts(map[string]any{
		"urls": []any{"https://example.com/album/1"}, "depth": float64(-2), "crawl_all": true,
	})
	if errStr != "" || opts.Depth != depthSelected || opts.CrawlAll {
		t.Fatalf("depth=-2 应为选中页面且 crawl_all=false: %+v err=%s", opts, errStr)
	}
	opts, _, _ = buildCrawlOpts(map[string]any{
		"urls": []any{"https://example.com/album/1"}, "selected_only": true,
	})
	if opts.Depth != depthSelected || opts.CrawlAll {
		t.Fatalf("selected_only 应为选中页面: %+v", opts)
	}
	if depthPageLimit(depthSelected) != 1 || depthModeName(depthSelected) != "选中页面" {
		t.Fatal("选中页面翻页上限/模式名错误")
	}
	old := probeURLTagsFn
	t.Cleanup(func() { probeURLTagsFn = old })
	var gotDepth int
	probeURLTagsFn = func(proxyStr, rawURL string, depth int) map[string]any {
		gotDepth = depth
		return map[string]any{"url": rawURL, "final_url": rawURL, "image_count": 0,
			"tags": []urlTag{}, "tag_total": 0, "truncated": false, "error": ""}
	}
	handleURLTags(httptest.NewRecorder(), map[string]any{
		"urls": []any{"https://example.com/"}, "depth": float64(-2),
	})
	if gotDepth != depthSublink {
		t.Fatalf("选中页面提取标签应按子链不限深度递归（depth=-1），实际 %d", gotDepth)
	}
}
