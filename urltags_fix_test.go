package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fixSite 注入假站点：pages 为 URL->HTML，redirects 为 URL->最终 URL。
func fixSite(t *testing.T, pages map[string]string, redirects map[string]string) map[string]int {
	t.Helper()
	counts := map[string]int{}
	oldFetch, oldSlow, oldBypass := urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay
	t.Cleanup(func() { urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay = oldFetch, oldSlow, oldBypass })
	urlTagsSlowDelay, urlTagsBypassDelay = 0, 0
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		counts[rawURL]++
		final := rawURL
		if r, ok := redirects[rawURL]; ok {
			final = r
		}
		if htmlText, ok := pages[final]; ok {
			return []byte(htmlText), "text/html", final, nil
		}
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", final, nil
		}
		return []byte("<html></html>"), "text/html", final, nil
	}
	return counts
}

func fixNodes(out map[string]any) (map[string][]*urlTagNode, map[*urlTagNode]*urlTagNode) {
	byURL := map[string][]*urlTagNode{}
	parent := map[*urlTagNode]*urlTagNode{}
	var walk func(n, p *urlTagNode)
	walk = func(n, p *urlTagNode) {
		byURL[n.URL] = append(byURL[n.URL], n)
		parent[n] = p
		for _, c := range n.Children {
			walk(c, n)
		}
	}
	if roots, ok := out["tree"].([]*urlTagNode); ok {
		for _, r := range roots {
			walk(r, nil)
		}
	}
	return byURL, parent
}

func TestCanonicalTagURLKeyVariants(t *testing.T) {
	base := canonicalTagURLKey("https://www.example.com/album/taiwan/")
	for _, u := range []string{
		"http://example.com/album/taiwan",
		"https://EXAMPLE.com:443/album/taiwan/?utm_source=x&fbclid=y#top",
		"http://www.example.com:80/album/taiwan/?gclid=z&utm_medium=m",
		"https://example.com/album//taiwan//",
		"https://example.com/album/./taiwan/",
	} {
		if got := canonicalTagURLKey(u); got != base {
			t.Fatalf("canonical(%s)=%q，应与 %q 相同", u, got, base)
		}
	}
	// 查询型文章 ?p=101/102 不能合并；分类分页 ?p=2/3 应合并到分类
	if canonicalTagURLKey("https://example.com/?p=101") == canonicalTagURLKey("https://example.com/?p=102") {
		t.Fatal("?p=101 与 ?p=102 是不同文章，不能合并")
	}
	if canonicalTagURLKey("https://example.com/index.php?p=101") == canonicalTagURLKey("https://example.com/") {
		t.Fatal("index.php?p=101 不能合并到首页")
	}
	cat := canonicalTagURLKey("https://example.com/album/taiwan/")
	if canonicalTagURLKey("https://example.com/album/taiwan/?p=2") != cat ||
		canonicalTagURLKey("https://example.com/album/taiwan/?p=101") != cat {
		t.Fatal("分类分页 ?p=N 应归一到分类页")
	}
	// 单数字图集与 slug 图集分页保留页码
	if canonicalTagURLKey("https://example.com/album/5?p=2") == canonicalTagURLKey("https://example.com/album/5") {
		t.Fatal("/album/5?p=2 是图集第二页，不能与第一页合并")
	}
	// 非数字 p 不是分页，不能剥掉合并
	if canonicalTagURLKey("https://example.com/cat/?p=abc") == canonicalTagURLKey("https://example.com/cat/?p=xyz") {
		t.Fatal("非数字 p 参数不能当分页剥掉")
	}
	if isListPaginationURL("https://example.com/cat/?p=abc") {
		t.Fatal("?p=abc 不应判列表分页")
	}
	if isListPaginationURL("https://example.com/?p=101") {
		t.Fatal("/?p=101 文章不应判列表分页")
	}
	if isListPaginationURL("https://example.com/album/5?p=2") {
		t.Fatal("/album/5?p=2 图集分页不应判列表分页")
	}
}

func TestExtractIgnoresCommentsAndTemplates(t *testing.T) {
	htmlText := `<!-- <a href="/album/11111">注释图集</a> -->` +
		`<template><a href="/album/22222">模板图集</a><div data-href="/album/33333">模板卡片</div></template>` +
		`<a href="/album/44444">真实图集</a>` +
		`<script type="text/template"><a href="/album/55555">脚本模板</a></script>`
	tags, _, _ := extractURLTagsRaw(htmlText, "https://example.com/")
	if len(tags) != 1 || tags[0].URL != "https://example.com/album/44444" {
		t.Fatalf("注释/template 内链接不应提取，实际 %+v", tags)
	}
}

func TestExtractOneImageOnlyDropsAlbums(t *testing.T) {
	htmlText := `<a href="/tag/one">1张图看懂摄影</a>` +
		`<a href="/album/taiwan/">台湾 1张</a>` +
		`<a href="/album/9001">第1张封面图集</a>` +
		`<a href="/album/9002">单图图集 1张</a>` +
		`<a href="/cat/a">分类甲</a><span>1张</span>`
	tags, _, _ := extractURLTagsRaw(htmlText, "https://example.com/")
	byURL := map[string]urlTag{}
	for _, tg := range tags {
		byURL[tg.URL] = tg
	}
	for _, u := range []string{"/tag/one", "/album/taiwan/", "/album/9001", "/cat/a"} {
		if _, ok := byURL["https://example.com"+u]; !ok {
			t.Fatalf("不应因 1张 误删 %s，实际 %+v", u, tags)
		}
	}
	if _, ok := byURL["https://example.com/album/9002"]; ok {
		t.Fatalf("自带 1张 的图集应不列，实际 %+v", tags)
	}
	if declaredAlbumImageCount("第1张封面") != 0 {
		t.Fatal("第1张是序号不是张数")
	}
}

func TestCountOwnPageImagesVariants(t *testing.T) {
	htmlText := `<picture><source srcset="/img/a.webp"><img src="/img/a.jpg"></picture>` +
		`<picture><source srcset="/img/b.webp 800w"></picture>` +
		`<div style="background-image:url('/img/c.jpg')"></div>` +
		`<img src="/thumbs/full/d.jpg">` +
		`<img src="/img/iconic-photo.jpg">` +
		`<img src="/img/placeholder.gif" data-src="/img/e.jpg">` +
		`<img src="/img/f.jpg?utm_source=x"><img src="https://www.example.com/img/f.jpg">`
	if got := countOwnPageImages(htmlText, "https://example.com/album/9001", map[string]bool{}); got != 7 {
		t.Fatalf("picture/source/CSS背景/thumbs-full/iconic/懒加载应计 7 张，实际 %d", got)
	}
}

func TestProbeCrossDomainRedirectNotCrawled(t *testing.T) {
	pages := map[string]string{
		"https://example.com/":           `<a href="/cat/a">分类</a>`,
		"https://example.com/cat/a":      `<a href="/album/9001">图集</a>`,
		"https://evil.example.net/cat/":  `<a href="/album/6666">外域图集</a>`,
		"https://example.com/album/9001": `<h1>图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
	}
	counts := fixSite(t, pages, map[string]string{
		"https://example.com/cat/a": "https://evil.example.net/cat/",
	})
	out := probeURLTagsDepth("", "https://example.com/", -1)
	for u := range counts {
		if strings.Contains(u, "evil.example.net") {
			t.Fatalf("跨域重定向后不应继续爬外域: %v", counts)
		}
	}
	for u := range tagURLsOf(out) {
		if strings.Contains(u, "evil") || strings.Contains(u, "6666") {
			t.Fatalf("外域标签不应进结果: %v", tagURLsOf(out))
		}
	}
	// 起始页跨域重定向：不爬外站并明示
	fixSite(t, pages, map[string]string{"https://example.com/": "https://evil.example.net/cat/"})
	out = probeURLTagsDepth("", "https://example.com/", -1)
	if out["error"] == "" {
		t.Fatalf("起始页跨域重定向应报错明示，实际 %+v", out)
	}
}

func TestProbeAlbumNumericRedirectSlugAlias(t *testing.T) {
	pages := map[string]string{
		"https://example.com/":                       `<a href="/album/taiwan/">台湾</a>`,
		"https://example.com/album/taiwan/":          `<a href="/album/23861"><img src="/thumb/a.jpg" alt="图集甲 50张"></a><a href="/album/wang-yuchun/">图集甲别名</a>`,
		"https://example.com/album/wang-yuchun/":     `<h1>图集甲全集</h1><img src="/i/1.jpg"><img src="/i/2.jpg"><a href="/album/wang-yuchun/?p=2">下一页</a>`,
		"https://example.com/album/wang-yuchun/?p=2": `<h1>图集甲全集</h1><img src="/i/3.jpg">`,
	}
	fixSite(t, pages, map[string]string{
		"https://example.com/album/23861": "https://example.com/album/wang-yuchun/",
	})
	out := probeURLTagsDepth("", "https://example.com/", -1)
	byURL, _ := fixNodes(out)
	nodes := byURL["https://example.com/album/wang-yuchun/"]
	if len(nodes) != 1 {
		t.Fatalf("数字 ID 重定向 slug 后应只有一个别名节点，实际 %d: %+v", len(nodes), byURL)
	}
	if nodes[0].Kind != "album" || nodes[0].Name != "图集甲全集" {
		t.Fatalf("别名节点应回填图集名: %+v", nodes[0])
	}
	if len(byURL["https://example.com/album/23861"]) != 0 {
		t.Fatalf("旧数字 ID 节点不应与 slug 重复: %+v", byURL)
	}
	if _, ok := tagURLsOf(out)["https://example.com/album/23861"]; ok {
		t.Fatalf("平铺标签不应保留旧别名: %v", tagURLsOf(out))
	}
	if out["tag_total"] != len(out["tags"].([]urlTag)) {
		t.Fatalf("tag_total 应与返回标签数一致: total=%v tags=%d", out["tag_total"], len(out["tags"].([]urlTag)))
	}
}

func TestProbeSlugCategoryBannerNotAlbum(t *testing.T) {
	albums := `<a href="/album/9001"><img src="/thumb/1.jpg" alt="图集一 50张"></a>` +
		`<a href="/album/9002"><img src="/thumb/2.jpg" alt="图集二 40张"></a>`
	pages := map[string]string{
		"https://example.com/":                 `<a href="/tag/taiwan">台湾标签</a><a href="/girl/taiwan">台湾女神</a><a href="/album/hd/102/">高清分页</a><a href="/album/hd/">高清套图</a>`,
		"https://example.com/album/hd/":        `<a href="/album/5">单数字图集</a><a href="/album/23861.html">Html图集</a>`,
		"https://example.com/tag/taiwan":       `<h1>台湾</h1><img src="/banner/a.jpg"><img src="/banner/b.jpg">` + albums,
		"https://example.com/girl/taiwan":      `<h1>台湾女神</h1><img src="/banner/c.jpg"><img src="/banner/d.jpg">` + albums,
		"https://example.com/album/hd/102/":    `<h1>高清套图</h1><img src="/banner/e.jpg">` + albums,
		"https://example.com/album/5":          `<h1>单数字图集</h1><img src="/i/5a.jpg"><img src="/i/5b.jpg"><a href="/album/5?p=2">下一页</a>`,
		"https://example.com/album/5?p=2":      `<h1>单数字图集</h1><img src="/i/5c.jpg">`,
		"https://example.com/album/23861.html": `<h1>Html图集全集</h1><img src="/i/h1.jpg"><img src="/i/h2.jpg">`,
		"https://example.com/album/9001":       `<h1>图集一</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://example.com/album/9002":       `<h1>图集二</h1><img src="/i/3.jpg"><img src="/i/4.jpg">`,
	}
	fixSite(t, pages, nil)
	out := probeURLTagsDepth("", "https://example.com/", -1)
	byURL, parent := fixNodes(out)
	for _, u := range []string{"/tag/taiwan", "/girl/taiwan"} {
		nodes := byURL["https://example.com"+u]
		if len(nodes) != 1 || nodes[0].Kind == "album" {
			t.Fatalf("slug 分类页 %s 不应误判图集: %+v", u, nodes)
		}
		foundAlbumChild := false
		for _, c := range nodes[0].Children {
			if c.Kind == "album" {
				foundAlbumChild = true
			}
		}
		if !foundAlbumChild {
			t.Fatalf("分类 %s 下应挂图集: %+v", u, nodes[0])
		}
	}
	if nodes := byURL["https://example.com/album/hd/102/"]; len(nodes) != 0 {
		t.Fatalf("/album/hd/102/ 列表分页不应建节点: %+v", nodes)
	}
	single := byURL["https://example.com/album/5"]
	if len(single) != 1 || single[0].Kind != "album" || single[0].ImageCount != 3 {
		t.Fatalf("/album/5 应为图集且含第二页 3 张: %+v parent=%+v", single, parent)
	}
	htmlAlb := byURL["https://example.com/album/23861.html"]
	if len(htmlAlb) != 1 || htmlAlb[0].Kind != "album" || htmlAlb[0].Name != "Html图集全集" {
		t.Fatalf("/album/23861.html 应为图集: %+v", htmlAlb)
	}
}

func TestProbeSlugAlbumSecondPageFollowed(t *testing.T) {
	pages := map[string]string{
		"https://example.com/album/hd/":              `<a href="/album/wang-yuchun/"><img src="/thumb/w.jpg" alt="Slug图集 50张"></a>`,
		"https://example.com/album/wang-yuchun/":     `<h1>Slug图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg"><a href="/album/wang-yuchun/?p=2">下一页</a>`,
		"https://example.com/album/wang-yuchun/?p=2": `<h1>Slug图集</h1><img src="/i/3.jpg">`,
	}
	counts := fixSite(t, pages, nil)
	out := probeURLTagsDepth("", "https://example.com/album/hd/", -1)
	if counts["https://example.com/album/wang-yuchun/?p=2"] != 1 {
		t.Fatalf("slug 图集第二页应抓取，counts=%v", counts)
	}
	byURL, _ := fixNodes(out)
	nodes := byURL["https://example.com/album/wang-yuchun/"]
	if len(nodes) != 1 || nodes[0].ImageCount != 50 {
		t.Fatalf("slug 图集应保留自带张数 50: %+v", nodes)
	}
}

func TestProbeAlbumH1SiteNameExcluded(t *testing.T) {
	pages := map[string]string{
		"https://example.com/album/taiwan/": `<html><head><title>台湾_宅男女神写真</title></head><body><h1>宅男女神写真</h1>` +
			`<a href="/album/9001"><img src="/thumb/1.jpg" alt="图集甲"></a></body></html>`,
		"https://example.com/album/9001": `<html><head><title>图集甲全集_宅男女神写真</title></head><body><h1>宅男女神写真</h1><img src="/i/1.jpg"><img src="/i/2.jpg"></body></html>`,
	}
	fixSite(t, pages, nil)
	out := probeURLTagsDepth("", "https://example.com/album/taiwan/", -1)
	byURL, _ := fixNodes(out)
	root := out["tree"].([]*urlTagNode)[0]
	if root.Name == "宅男女神写真" {
		t.Fatalf("根分类名不应取 h1 站名: %+v", root)
	}
	nodes := byURL["https://example.com/album/9001"]
	if len(nodes) != 1 || nodes[0].Name != "图集甲全集" {
		t.Fatalf("图集 h1 站名应排除取 title 图集名: %+v", nodes)
	}
}

func TestProbeRecommendedDataHrefAndFunctionalSingleSeg(t *testing.T) {
	pages := map[string]string{
		"https://example.com/": `<a href="/album/taiwan/">台湾</a><a href="/about">关于</a><a href="/login">登录</a>`,
		"https://example.com/album/taiwan/": `<a href="/album/9001"><img src="/thumb/1.jpg" alt="台湾图集 50张"></a>` +
			`<div class="related"><div data-href="/album/9002" title="推荐图集 40张"></div></div>`,
		"https://example.com/album/9001": `<h1>台湾图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://example.com/album/9002": `<h1>推荐图集</h1><img src="/i/3.jpg"><img src="/i/4.jpg">`,
		"https://example.com/about":      `<a href="/album/9002">推荐</a>`,
		"https://example.com/login":      `<a href="/album/9002">推荐</a>`,
	}
	fixSite(t, pages, nil)
	out := probeURLTagsDepth("", "https://example.com/", -1)
	byURL, parent := fixNodes(out)
	if len(byURL["https://example.com/about"]) != 0 || len(byURL["https://example.com/login"]) != 0 {
		t.Fatalf("单段功能页不应进树: %+v", byURL)
	}
	rec := byURL["https://example.com/album/9002"]
	for _, n := range rec {
		if p := parent[n]; p != nil && p.URL == "https://example.com/album/taiwan/" {
			t.Fatalf("推荐区 data-href 图集不应挂当前分类: %+v", n)
		}
	}
}

func TestProbeNavOrderPreserved(t *testing.T) {
	pages := map[string]string{
		"https://example.com/": `<div class="nav"><ul>` +
			`<li><a href="/girl/">美女大全</a></li><li><a href="/album/">女神图集</a></li>` +
			`<li><a href="/news/">资讯</a></li><li><a href="/album/hd/">高清套图</a></li></ul></div>`,
		"https://example.com/girl/":     `<h1>美女大全</h1>`,
		"https://example.com/album/":    `<h1>女神图集</h1>`,
		"https://example.com/news/":     `<h1>资讯</h1>`,
		"https://example.com/album/hd/": `<h1>高清套图</h1>`,
	}
	fixSite(t, pages, nil)
	out := probeURLTagsDepth("", "https://example.com/", -1)
	root := out["tree"].([]*urlTagNode)[0]
	var got []string
	for _, c := range root.Children {
		got = append(got, c.URL)
	}
	want := []string{"https://example.com/girl/", "https://example.com/album/", "https://example.com/news/", "https://example.com/album/hd/"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("导航顺序应保留: got=%v want=%v", got, want)
	}
}

func TestProbeAlbumTwoCategoriesTotalNotDoubleCounted(t *testing.T) {
	album := `<a href="/album/9001"><img src="/thumb/1.jpg" alt="共享图集 50张"></a>`
	pages := map[string]string{
		"https://example.com/":             `<a href="/girl/taiwan/">台湾</a><a href="/album/hd/">高清</a>`,
		"https://example.com/girl/taiwan/": album,
		"https://example.com/album/hd/":    album,
		"https://example.com/album/9001":   `<h1>共享图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
	}
	fixSite(t, pages, nil)
	out := probeURLTagsDepth("", "https://example.com/", -1)
	byURL, _ := fixNodes(out)
	if len(byURL["https://example.com/album/9001"]) != 2 {
		t.Fatalf("同一图集应挂两分类，实际 %+v", byURL["https://example.com/album/9001"])
	}
	root := out["tree"].([]*urlTagNode)[0]
	if root.TotalImageCount != 50 {
		t.Fatalf("根合计不应把共享图集双计 50，实际 %d", root.TotalImageCount)
	}
	for _, u := range []string{"https://example.com/girl/taiwan/", "https://example.com/album/hd/"} {
		if byURL[u][0].TotalImageCount != 50 {
			t.Fatalf("分类 %s 合计应含共享图集 50，实际 %d", u, byURL[u][0].TotalImageCount)
		}
	}
}

func TestRateLimitPhraseInNormalPageNotLimited(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<html><head><title>Rate Limit 专题</title></head><body><article>本文讨论 rate limit 与请求过于频繁的治理。</article>`)
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, `<a href="/album/%d">图集%d</a><p>正文内容填充填充填充填充填充填充填充填充</p>`, 9000+i, i)
	}
	b.WriteString(`</body></html>`)
	if pageRateLimited(probeFetchedPage{htmlText: b.String()}) {
		t.Fatal("正常长页面含限流词不应判限流")
	}
	if !pageRateLimited(probeFetchedPage{htmlText: `<script>alert("您的请求过于频繁，请稍后再试")</script>`}) {
		t.Fatal("短限流提示页应判限流")
	}
}

func TestHandleURLTagsCanonicalDedupeAndProxyContract(t *testing.T) {
	oldFn := probeURLTagsFn
	cfgMu.Lock()
	oldProxy := cfg.Proxy
	cfg.Proxy = ""
	cfgMu.Unlock()
	t.Cleanup(func() {
		probeURLTagsFn = oldFn
		cfgMu.Lock()
		cfg.Proxy = oldProxy
		cfgMu.Unlock()
	})
	var got []string
	probeURLTagsFn = func(proxyStr, rawURL string, depth int) map[string]any {
		got = append(got, rawURL)
		return map[string]any{"url": rawURL, "tags": []urlTag{}, "tag_total": 0}
	}
	rec := httptest.NewRecorder()
	handleURLTags(rec, map[string]any{"urls": []any{
		"https://www.example.com/album/taiwan/?utm_source=x",
		"http://example.com/album/taiwan",
		"https://example.com/album/taiwan/#top",
		"https://example.com/album/hongkong/",
	}})
	if len(got) != 2 {
		t.Fatalf("相同网址 canonical 变体应只提取一次，实际 %v", got)
	}
	// 开启代理但未配置代理：不能静默直连
	rec = httptest.NewRecorder()
	handleURLTags(rec, map[string]any{"urls": []any{"https://example.com/"}, "proxy": "__config__"})
	if rec.Code == 200 || !strings.Contains(rec.Body.String(), "代理") {
		t.Fatalf("开启代理未配置应报错，实际 %d %s", rec.Code, rec.Body.String())
	}
}

func TestURLTagsJobCancelAndTTL(t *testing.T) {
	oldFetch, oldTTL := urlTagsFetchFn, urlTagsJobTTL
	t.Cleanup(func() { urlTagsFetchFn, urlTagsJobTTL = oldFetch, oldTTL })
	var fetches int64
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		atomic.AddInt64(&fetches, 1)
		if rawURL == "https://cancel.example/" {
			var b strings.Builder
			for i := 0; i < 20; i++ {
				fmt.Fprintf(&b, `<a href="/cat/%d">分类%d</a>`, i, i)
			}
			return []byte(b.String()), "text/html", rawURL, nil
		}
		select {
		case <-time.After(50 * time.Millisecond):
			return []byte(`<h1>图集</h1><img src="/i/1.jpg">`), "text/html", rawURL, nil
		case <-ctx.Done():
			return nil, "", rawURL, ctx.Err()
		}
	}
	rec := httptest.NewRecorder()
	handleURLTags(rec, map[string]any{"urls": []any{"https://cancel.example/"}, "depth": float64(-1), "async": true})
	var started map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	jobID, _ := started["job_id"].(string)
	// 暂停后取消：不能永久留驻
	handleURLTagsPause(httptest.NewRecorder(), map[string]any{"job_id": jobID, "paused": true})
	time.Sleep(80 * time.Millisecond)
	prec := httptest.NewRecorder()
	handleURLTagsPause(prec, map[string]any{"job_id": jobID, "cancelled": true})
	deadline := time.Now().Add(3 * time.Second)
	for {
		srec := httptest.NewRecorder()
		handleURLTagsStatus(srec, map[string]any{"job_id": jobID})
		var st map[string]any
		_ = json.Unmarshal(srec.Body.Bytes(), &st)
		if st["status"] == "done" {
			if st["cancelled"] != true {
				t.Fatalf("取消后 status 应明示 cancelled: %v", st)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("暂停后取消应结束任务，实际 %v fetches=%d", st, atomic.LoadInt64(&fetches))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// TTL 到期后 status 不应再返回旧结果
	urlTagsJobTTL = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	srec := httptest.NewRecorder()
	handleURLTagsStatus(srec, map[string]any{"job_id": jobID})
	if srec.Code != 404 {
		t.Fatalf("TTL 过期 job 应 404，实际 %d %s", srec.Code, srec.Body.String())
	}
}

func TestRunURLTagsProgressMonotonic(t *testing.T) {
	pages := map[string]string{"https://example.com/": `<a href="/cat/a">分类</a>`}
	var b strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&b, `<a href="/album/%d">图集%d</a>`, 9000+i, i)
	}
	pages["https://example.com/cat/a"] = b.String()
	fixSite(t, pages, nil)
	var percents []int
	var pagesSeen []int
	runURLTags("", []string{"https://example.com/"}, -1, func(round, pagesFetched, tagTotal, percent, enqueued int, current string) {
		percents = append(percents, percent)
		pagesSeen = append(pagesSeen, pagesFetched)
	}, nil)
	for i := 1; i < len(percents); i++ {
		if percents[i] < percents[i-1] {
			t.Fatalf("进度百分比不应倒退: %v", percents)
		}
	}
	for _, p := range percents[:10] {
		if p > 50 {
			t.Fatalf("发现大量新网址前百分比不应冲高: %v pages=%v", percents, pagesSeen)
		}
	}
}

func TestExtractCoverSameURLNameUpgrade(t *testing.T) {
	htmlText := `<a href="/album/9001" title="宅男女神写真"><img src="/thumb/1.jpg" alt=""></a>` +
		`<a href="http://www.example.com/album/9001?utm_source=x">图集甲全集 50张</a>` +
		`<div class="related"><a href="/album/9002">推荐图集</a></div>` +
		`<a href="/album/9002">主列表图集 40张</a>`
	tags, _, _ := extractURLTagsRaw(htmlText, "https://example.com/album/taiwan/")
	byURL := map[string]urlTag{}
	for _, tg := range tags {
		byURL[tg.URL] = tg
	}
	if tg := byURL["https://example.com/album/9001"]; tg.Name != "图集甲全集 50张" || tg.Count != 2 {
		t.Fatalf("封面+标题同 URL 应合并并升级名称: %+v", tg)
	}
	if tg := byURL["https://example.com/album/9002"]; tg.Chrome {
		t.Fatalf("推荐区+主列表同 URL 不应判 chrome: %+v", tg)
	}
}

func TestProbeQueryArticleIDsDistinct(t *testing.T) {
	pages := map[string]string{
		"https://example.com/news/":  `<a href="/?p=101">文章甲</a><a href="/?p=102">文章乙</a>`,
		"https://example.com/?p=101": `<h1>文章甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://example.com/?p=102": `<h1>文章乙</h1><img src="/i/3.jpg"><img src="/i/4.jpg">`,
	}
	fixSite(t, pages, nil)
	out := probeURLTagsDepth("", "https://example.com/news/", -1)
	byURL := tagURLsOf(out)
	if _, ok := byURL["https://example.com/?p=101"]; !ok {
		t.Fatalf("?p=101 文章应记录: %v", byURL)
	}
	if _, ok := byURL["https://example.com/?p=102"]; !ok {
		t.Fatalf("?p=102 文章应记录且不与 101 合并: %v", byURL)
	}
}

func TestURLTagsJobSupersedeAndAbandon(t *testing.T) {
	oldFetch, oldAbandon := urlTagsFetchFn, urlTagsJobAbandonTTL
	t.Cleanup(func() { urlTagsFetchFn, urlTagsJobAbandonTTL = oldFetch, oldAbandon })
	urlTagsJobAbandonTTL = 120 * time.Millisecond
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if rawURL == "https://abandon.example/" {
			return []byte(`<a href="/cat/a">分类</a>`), "text/html", rawURL, nil
		}
		<-ctx.Done()
		return nil, "", rawURL, ctx.Err()
	}
	job1 := startURLTagsJob("", []string{"https://abandon.example/"}, -1)
	time.Sleep(30 * time.Millisecond)
	job2 := startURLTagsJob("", []string{"http://www.abandon.example/?utm_source=x"}, -1)
	// 同 canonical 网址新 job 取代旧 job
	deadline := time.Now().Add(2 * time.Second)
	for {
		job1.mu.Lock()
		done1, cancelled1 := job1.done, job1.cancelled
		job1.mu.Unlock()
		if done1 && cancelled1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("旧 job 应被新 job 取消: done=%v cancelled=%v", done1, cancelled1)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// job2 无人轮询（不 touch）超时自动取消，不永久留驻
	deadline = time.Now().Add(3 * time.Second)
	for {
		job2.mu.Lock()
		done2, cancelled2 := job2.done, job2.cancelled
		job2.mu.Unlock()
		if done2 && cancelled2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("放弃 job 应自动取消: done=%v cancelled=%v", done2, cancelled2)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHandleURLTagsDirectOnlyNoProxyFallback(t *testing.T) {
	oldFetch, oldSlow, oldBypass := urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay
	cfgMu.Lock()
	oldProxy := cfg.Proxy
	cfg.Proxy = "socks5://127.0.0.1:1080"
	cfgMu.Unlock()
	t.Cleanup(func() {
		urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay = oldFetch, oldSlow, oldBypass
		cfgMu.Lock()
		cfg.Proxy = oldProxy
		cfgMu.Unlock()
	})
	urlTagsSlowDelay, urlTagsBypassDelay = 0, 0
	var exits []string
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		exits = append(exits, proxyStr)
		return []byte(`<script>alert("请求过于频繁")</script>`), "text/html", rawURL, nil
	}
	rec := httptest.NewRecorder()
	handleURLTags(rec, map[string]any{"urls": []any{"https://example.com/"}, "proxy": "__direct__"})
	for _, e := range exits {
		if e != "" {
			t.Fatalf("__direct__ 不应自动切设置代理，出口序列 %v", exits)
		}
	}
	if !strings.Contains(rec.Body.String(), "限流") {
		t.Fatalf("直连限流应明示，实际 %s", rec.Body.String())
	}
}
