package main

import (
	"context"
	"testing"
	"time"
)

// Lang 截图形态：高清套图页子链2提取，台湾女神分类在
// 女神图集→地域→台湾 三层后，其图集（50张/28张）没进标签树；
// 女神情报→美女图片 下的文章子链接也没进树。
// 规格：子链/所有页面模式下分类页子链接（图集+文章）都进树，带名称张数。
func TestProbeURLTagsCategorySublinksDepth2(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/album/hd/": `<h1>秀色女神</h1>` +
			`<a href="/album/">女神图集</a><a href="/news/">女神情报</a>` +
			`<a href="/album/9001"><img src="/thumb_205x308/9001.jpg" alt="台湾图集甲 50张"></a>`,
		"https://www.example.com/album/":        `<a href="/album/region/">地域</a>`,
		"https://www.example.com/news/":         `<a href="/news/pic/">美女图片</a>`,
		"https://www.example.com/album/region/": `<a href="/album/taiwan/">台湾</a>`,
		"https://www.example.com/album/taiwan/": `<a href="https://example.com/album/9001"><img src="/thumb_205x308/9001.jpg" alt="台湾图集甲 50张"></a>` +
			`<a href="/album/9001">台湾图集甲</a>` +
			`<a href="/album/9002"><img src="/thumb_205x308/9002.jpg" alt="台湾图集乙 28张"></a>` +
			`<a href="/album/9002">台湾图集乙</a>`,
		"https://www.example.com/news/pic/": `<a href="/news/51441"><img src="/thumb_205x308/n1.jpg" alt="校花教室自拍 12张"></a>` +
			`<a href="/news/51441">校花教室自拍</a>` +
			`<a href="/news/51442">和服少女写真</a>`,
		"https://www.example.com/album/9001": `<h1>台湾图集甲</h1><img src="/i/1.jpg">`,
		"https://www.example.com/album/9002": `<h1>台湾图集乙</h1><img src="/i/2.jpg">`,
		"https://www.example.com/news/51441": `<h1>校花教室自拍</h1><img src="/i/n1.jpg"><img src="/i/n2.jpg">`,
		"https://www.example.com/news/51442": `<h1>和服少女写真</h1><img src="/i/n3.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}

	collect := func(out map[string]any) (map[string]*urlTagNode, map[string]*urlTagNode) {
		tree := out["tree"].([]*urlTagNode)
		byURL := map[string]*urlTagNode{}
		parentOf := map[string]*urlTagNode{}
		var walk func(n, p *urlTagNode)
		walk = func(n, p *urlTagNode) {
			byURL[n.URL] = n
			parentOf[n.URL] = p
			for _, c := range n.Children {
				walk(c, n)
			}
		}
		walk(tree[0], nil)
		return byURL, parentOf
	}

	// 子链2：台湾分类页在三层后，其图集子链接仍应进树并挂台湾下
	out := probeURLTagsDepth("", "https://www.example.com/album/hd/", 2)
	byURL, parentOf := collect(out)
	taiwan := byURL["https://www.example.com/album/taiwan/"]
	if taiwan == nil {
		t.Fatalf("子链2应含台湾分类节点: %+v", byURL)
	}
	for u, want := range map[string]int{
		"https://www.example.com/album/9001": 50,
		"https://www.example.com/album/9002": 28,
	} {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != want {
			t.Fatalf("子链2台湾图集 %s 应进树带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p != taiwan {
			t.Fatalf("台湾图集 %s 应挂台湾分类下，实际父级 %+v", u, p)
		}
	}
	// 美女图片文章子链接进树（图集 chip），带名称张数
	art := byURL["https://www.example.com/news/51441"]
	if art == nil || art.Kind != "album" || art.ImageCount != 12 {
		t.Fatalf("子链2文章子链接应进树带张数 12: %+v", art)
	}
	if p := parentOf[art.URL]; p == nil || p.URL != "https://www.example.com/news/pic/" {
		t.Fatalf("文章应挂美女图片下，实际父级 %+v", p)
	}
	if byURL["https://www.example.com/news/51442"] == nil {
		t.Fatalf("子链2应含第二篇文章子链接: %+v", byURL)
	}

	// 所有页面：文章详情抓到后数量取名称张数优先，其余文章按实际图片数
	out = probeURLTagsDepth("", "https://www.example.com/album/hd/", -1)
	byURL, _ = collect(out)
	if art := byURL["https://www.example.com/news/51441"]; art == nil || art.ImageCount != 12 {
		t.Fatalf("所有页面文章应进树带张数 12: %+v", art)
	}
	if art := byURL["https://www.example.com/news/51442"]; art == nil || art.ImageCount != 1 {
		t.Fatalf("所有页面无张数文章应按实际图片数 1: %+v", art)
	}
	if node := byURL["https://www.example.com/album/9001"]; node == nil || node.ImageCount != 50 {
		t.Fatalf("所有页面台湾图集应带张数 50: %+v", node)
	}
}

// 线上实测形态：起始页是首页，子链2提取 220 标签，台湾 /album/t165/
// 与最新美女图片 /album/new/ 节点都在，但右侧无图集/文章标签，
// 带张数图集只挂首页。分类层级比子链深：首页→女神图集→岛国美女
// →地域筛选→台湾，台湾节点在深度外一层才被发现，旧逻辑只多抓
// 一层分类页，台湾页本身永不抓取，其图集子链接进不了树。
// /album/new/ 是列表页但有 h1，还会被误判为图集节点排除为父级。
func TestProbeURLTagsHomeDepth2TaiwanAndNew(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/": `<h1>秀色女神</h1>` +
			`<a href="/album/">女神图集</a><a href="/news/">女神情报</a>` +
			`<a href="/album/9001"><img src="/thumb_205x308/9001.jpg" alt="台湾图集甲 50张"></a>`,
		"https://www.example.com/album/":       `<a href="/album/t108/">岛国美女</a>`,
		"https://www.example.com/news/":        `<a href="/album/new/">最新美女图片</a>`,
		"https://www.example.com/album/t108/":  `<a href="/album/region/">地域</a>`,
		"https://www.example.com/album/region/": `<a href="/album/t165/">台湾</a>` +
			`<a href="/album/new/">最新美女图片</a>`,
		"https://www.example.com/album/t165/": `<h1>台湾女神</h1>` +
			`<a href="/album/9001"><img src="/thumb_205x308/9001.jpg" alt="台湾图集甲 50张"></a>` +
			`<a href="/album/9001">台湾图集甲</a>` +
			`<a href="/album/9002"><img src="/thumb_205x308/9002.jpg" alt="台湾图集乙 28张"></a>` +
			`<a href="/album/9002">台湾图集乙</a>`,
		"https://www.example.com/album/new/": `<h1>最新美女图片</h1>` +
			`<a href="/news/51441"><img src="/thumb_205x308/n1.jpg" alt="校花教室自拍 12张"></a>` +
			`<a href="/news/51441">校花教室自拍</a>` +
			`<a href="/news/51442">和服少女写真 9张</a>` +
			`<a href="/news/51443">清新摄影唯美写真 7张</a>`,
		"https://www.example.com/album/9001": `<h1>台湾图集甲</h1><img src="/i/1.jpg">`,
		"https://www.example.com/album/9002": `<h1>台湾图集乙</h1><img src="/i/2.jpg">`,
		"https://www.example.com/news/51441": `<h1>校花教室自拍</h1><img src="/i/n1.jpg">`,
		"https://www.example.com/news/51442": `<h1>和服少女写真</h1><img src="/i/n2.jpg">`,
		"https://www.example.com/news/51443": `<h1>清新摄影唯美写真</h1><img src="/i/n3.jpg">`,
	}
	fetched := map[string]bool{}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		fetched[rawURL] = true
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", 2)
	tree := out["tree"].([]*urlTagNode)
	byURL := map[string]*urlTagNode{}
	parentOf := map[string]*urlTagNode{}
	var walk func(n, p *urlTagNode)
	walk = func(n, p *urlTagNode) {
		byURL[n.URL] = n
		parentOf[n.URL] = p
		for _, c := range n.Children {
			walk(c, n)
		}
	}
	walk(tree[0], nil)
	taiwan := byURL["https://www.example.com/album/t165/"]
	if taiwan == nil {
		t.Fatalf("应含台湾节点: %+v", byURL)
	}
	if !fetched[taiwan.URL] {
		t.Fatalf("子链2应抓到台湾分类页本身，否则其图集子链接进不了树")
	}
	for u, want := range map[string]int{
		"https://www.example.com/album/9001": 50,
		"https://www.example.com/album/9002": 28,
	} {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != want {
			t.Fatalf("台湾图集 %s 应进树带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p != taiwan {
			t.Fatalf("台湾图集 %s 应挂台湾下（首页推荐不抢），实际父级 %+v", u, p)
		}
	}
	if fetched["https://www.example.com/album/9002"] {
		t.Fatalf("子链2不应抓台湾图集详情页 9002")
	}
	newPage := byURL["https://www.example.com/album/new/"]
	if newPage == nil || newPage.Kind == "album" {
		t.Fatalf("最新美女图片是列表页，不应判为图集节点: %+v", newPage)
	}
	if !fetched[newPage.URL] {
		t.Fatalf("子链2应抓到最新美女图片页本身")
	}
	for u, want := range map[string]int{
		"https://www.example.com/news/51441": 12,
		"https://www.example.com/news/51442": 9,
		"https://www.example.com/news/51443": 7,
	} {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != want {
			t.Fatalf("美女图片文章 %s 应进树带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p != newPage {
			t.Fatalf("文章 %s 应挂最新美女图片下，实际父级 %+v", u, p)
		}
	}
}

// 台湾页先被导航链接（文字「首页」被过滤、不建节点）抓到，子图集挂首页；
// 后来分类页链接「台湾」建节点时页面已抓过不重抓，要回放发现关系挂台湾。
func TestProbeURLTagsFetchedBeforeNodeReplay(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/": `<h1>秀色女神</h1><a href="/album/t165/">首页</a>` +
			`<a href="/album/">女神图集</a>`,
		"https://www.example.com/album/": `<a href="/album/t165/">台湾</a>`,
		"https://www.example.com/album/t165/": `<h1>台湾女神</h1>` +
			`<a href="/album/9001"><img src="/thumb_205x308/9001.jpg" alt="台湾图集甲 50张"></a>`,
		"https://www.example.com/album/9001": `<h1>台湾图集甲</h1><img src="/i/1.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", 2)
	byURL := map[string]*urlTagNode{}
	parentOf := map[string]*urlTagNode{}
	var walk func(n, p *urlTagNode)
	walk = func(n, p *urlTagNode) {
		byURL[n.URL] = n
		parentOf[n.URL] = p
		for _, c := range n.Children {
			walk(c, n)
		}
	}
	walk(out["tree"].([]*urlTagNode)[0], nil)
	alb := byURL["https://www.example.com/album/9001"]
	if alb == nil || alb.ImageCount != 50 {
		t.Fatalf("台湾图集应进树带张数 50: %+v", alb)
	}
	if p := parentOf[alb.URL]; p == nil || p.URL != "https://www.example.com/album/t165/" {
		t.Fatalf("台湾图集应挂台湾下，实际父级 %+v", p)
	}
}
