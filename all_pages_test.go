package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 所有页面与当前页面+子链的区别：输入深层页且该页没有回首页/兄弟链接时，
// 子链只采输入分支；所有页面额外从站点首页整站递归，同时保留输入页。
func TestAllPagesModeSeedsSiteRoot(t *testing.T) {
	pages := map[string]string{
		"https://example.com/deep/page": `<html><body><img src="/img/deep.jpg"></body></html>`,
		"https://example.com/":          `<html><body><img src="/img/root.jpg"><a href="/other">其他分类</a></body></html>`,
		"https://example.com/other":     `<html><body><img src="/img/other.jpg"></body></html>`,
	}
	fetched := map[string]int{}
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		fetched[rawURL]++
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
	itemURLs := func(items []imgItem) map[string]bool {
		out := map[string]bool{}
		for _, it := range items {
			out[it.URL] = true
		}
		return out
	}

	sub := itemURLs(collectFromURLFetch("https://example.com/deep/page", depthSublink, 0, func(string) {}, nil, nil, fetchFn))
	if len(sub) != 1 || !sub["https://example.com/img/deep.jpg"] {
		t.Fatalf("当前页面+子链应只采输入分支，实际 %v", sub)
	}

	fetched = map[string]int{}
	all := itemURLs(collectFromURLFetch("https://example.com/deep/page", depthAll, 0, func(string) {}, nil, nil, fetchFn))
	for _, want := range []string{
		"https://example.com/img/deep.jpg",
		"https://example.com/img/root.jpg",
		"https://example.com/img/other.jpg",
	} {
		if !all[want] {
			t.Fatalf("所有页面应采到 %s，实际 %v", want, all)
		}
	}
	if fetched["https://example.com/"] != 1 {
		t.Fatalf("所有页面应从首页整站递归一次，抓取记录 %v", fetched)
	}

	// 输入本身就是首页时不重复种子首页。
	fetched = map[string]int{}
	_ = collectFromURLFetch("https://example.com/", depthAll, 0, func(string) {}, nil, nil, fetchFn)
	if fetched["https://example.com/"] != 1 {
		t.Fatalf("所有页面输入首页不应重复抓首页，抓取记录 %v", fetched)
	}
}

// 所有页面提取标签从站点首页建整站树；当前页面+子链只从输入深层页往下提。
func TestAllPagesTagExtractionStartsAtSiteRoot(t *testing.T) {
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	pages := map[string]string{
		"https://example.com/deep/page":   `<html><head><title>深层页</title></head><body><img src="/img/deep.jpg"></body></html>`,
		"https://example.com/":            `<html><head><title>示例站</title></head><body><nav><a href="/cat/other">其他分类</a></nav><img src="/img/root.jpg"></body></html>`,
		"https://example.com/cat/other":   `<html><head><title>其他分类</title></head><body><a href="/album/12345">示例图集 12张</a><img src="/img/other.jpg"></body></html>`,
		"https://example.com/album/12345": `<html><head><title>示例图集</title></head><body><h1>示例图集</h1><img src="/img/album1.jpg"><img src="/img/album2.jpg"></body></html>`,
	}
	var fetched []string
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		fetched = append(fetched, rawURL)
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}

	out := probeURLTagsDepth("", "https://example.com/deep/page", depthAll)
	joined := strings.Join(fetched, "\n")
	if !strings.Contains(joined, "https://example.com/\n") && !strings.HasPrefix(joined, "https://example.com/\n") {
		t.Fatalf("所有页面提取应抓站点首页，实际 %v", fetched)
	}
	if !strings.Contains(joined, "https://example.com/cat/other") {
		t.Fatalf("所有页面提取应顺首页采到兄弟分类，实际 %v", fetched)
	}
	if out["depth"] != depthAll || out["final_url"] != "https://example.com/" {
		t.Fatalf("所有页面提取应以首页为根，实际 depth=%v final_url=%v", out["depth"], out["final_url"])
	}

	fetched = nil
	_ = probeURLTagsDepth("", "https://example.com/deep/page", depthSublink)
	if len(fetched) != 1 || fetched[0] != "https://example.com/deep/page" {
		t.Fatalf("当前页面+子链提取应只从输入页往下提，实际 %v", fetched)
	}
}

// /api/url-tags 的新旧模式字段映射：-3/旧 crawl_all=所有页面，-1+crawl_all 仍是子链。
func TestAllPagesURLTagsModeParse(t *testing.T) {
	old := probeURLTagsFn
	t.Cleanup(func() { probeURLTagsFn = old })
	var gotDepth int
	probeURLTagsFn = func(proxyStr, rawURL string, depth int) map[string]any {
		gotDepth = depth
		return map[string]any{"url": rawURL, "final_url": rawURL, "image_count": 0,
			"tags": []urlTag{}, "tag_total": 0, "truncated": false, "error": ""}
	}
	cases := []struct {
		body map[string]any
		want int
	}{
		{map[string]any{"depth": float64(-3), "crawl_all": true}, depthAll},
		{map[string]any{"depth": "all"}, depthAll},
		{map[string]any{"depth": float64(0), "crawl_all": true}, depthAll},
		{map[string]any{"crawl_all": true}, depthAll},
		{map[string]any{"depth": float64(-1), "crawl_all": true}, depthSublink},
		{map[string]any{"depth": float64(-2), "crawl_all": true}, depthSublink},
		{map[string]any{"depth": float64(0)}, depthCurrent},
	}
	for i, c := range cases {
		body := map[string]any{"urls": []any{"https://example.com/deep/page"}}
		for k, v := range c.body {
			body[k] = v
		}
		handleURLTags(httptest.NewRecorder(), body)
		if gotDepth != c.want {
			t.Errorf("case %d depth=%d want %d", i, gotDepth, c.want)
		}
	}
}
