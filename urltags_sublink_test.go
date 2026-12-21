package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Lang 截图形态：高清套图页子链2提取，台湾女神分类在
// 女神图集→地域→台湾 三层后，其图集（50张/28张）没进标签树；
// 女神情报→美女图片 下的文章子链接也没进树。
// 规格：子链模式下分类页子链接（图集+文章）都进树，带名称张数。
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
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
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
		t.Fatalf("子链应含台湾分类节点: %+v", byURL)
	}
	for u, want := range map[string]int{
		"https://www.example.com/album/9001": 50,
		"https://www.example.com/album/9002": 28,
	} {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != want {
			t.Fatalf("子链台湾图集 %s 应进树带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p != taiwan {
			t.Fatalf("台湾图集 %s 应挂台湾分类下，实际父级 %+v", u, p)
		}
	}
	// 美女图片文章子链接进树（图集 chip），带名称张数
	art := byURL["https://www.example.com/news/51441"]
	if art == nil || art.Kind != "album" || art.ImageCount != 12 {
		t.Fatalf("子链文章子链接应进树带张数 12: %+v", art)
	}
	if p := parentOf[art.URL]; p == nil || p.URL != "https://www.example.com/news/pic/" {
		t.Fatalf("文章应挂美女图片下，实际父级 %+v", p)
	}
	if byURL["https://www.example.com/news/51442"] == nil {
		t.Fatalf("子链应含第二篇文章子链接: %+v", byURL)
	}

	// 子链：分类下详情抓取回填，名称张数优先，无张数按实际图片数
	out = probeURLTagsDepth("", "https://www.example.com/album/hd/", -1)
	byURL, _ = collect(out)
	if art := byURL["https://www.example.com/news/51441"]; art == nil || art.ImageCount != 12 {
		t.Fatalf("子链文章应进树带张数 12: %+v", art)
	}
	if art := byURL["https://www.example.com/news/51442"]; art == nil || art.ImageCount != 1 {
		t.Fatalf("子链无张数文章应按实际图片数 1: %+v", art)
	}
	if node := byURL["https://www.example.com/album/9001"]; node == nil || node.ImageCount != 50 {
		t.Fatalf("子链台湾图集应带张数 50: %+v", node)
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
		"https://www.example.com/album/":      `<a href="/album/t108/">岛国美女</a>`,
		"https://www.example.com/news/":       `<a href="/album/new/">最新美女图片</a>`,
		"https://www.example.com/album/t108/": `<a href="/album/region/">地域</a>`,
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
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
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
		t.Fatalf("子链应抓到台湾分类页本身，否则其图集子链接进不了树")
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
	if !fetched["https://www.example.com/album/9002"] {
		t.Fatalf("子链不限深度应顺网址抓到台湾图集详情页 9002")
	}
	newPage := byURL["https://www.example.com/album/new/"]
	if newPage == nil || newPage.Kind == "album" {
		t.Fatalf("最新美女图片是列表页，不应判为图集节点: %+v", newPage)
	}
	if !fetched[newPage.URL] {
		t.Fatalf("子链应抓到最新美女图片页本身")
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
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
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

// 真实站点形态（xsnvshen 首页实测）：首页一页链 45 图集+161 模特+20 文章
// 详情页，分类入口只有 /album/ /album/hd/ /album/t108/ /girl/ /news/；
// 分类页筛选区单引号链接 /album/t165/ 台湾，列表分页 /album/hd/102/ 与
// ?p=2。旧逻辑逐个抓详情页再跟推荐链接，子链2 爆炸/被限流，
// 结果只剩首页约 220 标签、台湾下为空。
// 规格：首页推荐详情不抓、分页不跟，分类页全展开，台湾图集进树带张数。
func TestProbeURLTagsRealShapeHomeDepth2(t *testing.T) {
	home := `<h1>秀色女神</h1><a href="/album/">女神图集</a><a href="/album/hd/">高清套图</a>` +
		`<a href="/album/t108/">岛国美女</a><a href="/girl/">美女大全</a><a href="/news/">女神情报</a>`
	for i := 0; i < 45; i++ {
		home += `<a href="/album/` + itoa(58672+i) + `"><img src="/thumb_205x308/a.jpg" alt="首页图集 40张"></a>`
	}
	for i := 0; i < 161; i++ {
		home += `<a href="/girl/` + itoa(27000+i) + `">模特</a>`
	}
	for i := 0; i < 20; i++ {
		home += `<a href="/news/` + itoa(51441+i) + `">文章</a>`
	}
	filter := `<dd><a href='/album/t155/' title='香港'>香港</a></dd>` +
		`<dd><a href='/album/t165/' title='台湾'>台湾</a></dd>` +
		`<dd><a href='/album/t108/' title='日本'>日本</a></dd>`
	pages := map[string]string{
		"https://www.example.com/":          home,
		"https://www.example.com/album/":    filter + `<a href="/album/hd/102/">102</a><a href="/album/?p=2">2</a>`,
		"https://www.example.com/album/hd/": filter,
		"https://www.example.com/album/t108/": filter +
			`<a href="/album/9003"><img src="/thumb_205x308/a.jpg" alt="日本图集 33张"></a>`,
		"https://www.example.com/album/t155/": filter,
		"https://www.example.com/album/t165/": filter +
			`<a href="/album/23533"><img src="/thumb_205x308/a.jpg" alt="米妮甜心 家居唯美系写真"></a>` +
			`<a href="/album/23533">50 张</a>` +
			`<a href="/album/29425"><img src="/thumb_205x308/b.jpg" alt="邻家女孩依梨"></a>` +
			`<a href="/album/29425">28 张</a>` +
			`<a href="/album/t165/?p=2">2</a><a href="/album/t165/?p=69">69</a>`,
		"https://www.example.com/girl/": `<a href="/girl/t79/">台湾正妹</a>`,
		"https://www.example.com/news/": `<a href="/album/new/">最新美女图片</a>`,
		"https://www.example.com/album/new/": `<h1>最新美女图片</h1>` +
			`<a href="/news/51441">校花教室自拍 12张</a>`,
		"https://www.example.com/girl/t79/": `<a href="/girl/27408">模特甲</a>`,
	}
	fetched := []string{}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		fetched = append(fetched, rawURL)
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", 2)
	// 只抓分类/列表页：首页+分类入口+筛选分类，远少于 220 详情页
	if len(fetched) > 20 {
		t.Fatalf("提取应只抓分类页，实际抓 %d 页: %v", len(fetched), fetched)
	}
	for _, u := range fetched {
		if isListPaginationURL(u) {
			t.Fatalf("不应抓列表分页页 %s", u)
		}
		// 首页推荐详情（58672+/27000+/51441+ 首页直链）不抓；
		// 分类下发现的图集/文章（9003/23533/29425 等）子链不限深度可抓回填
		if isDetailLikeURL(u) && u != "https://www.example.com/album/9003" &&
			u != "https://www.example.com/album/23533" && u != "https://www.example.com/album/29425" &&
			u != "https://www.example.com/news/51441" && u != "https://www.example.com/girl/27408" {
			t.Fatalf("不应抓首页推荐详情页 %s", u)
		}
	}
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
	taiwan := byURL["https://www.example.com/album/t165/"]
	if taiwan == nil {
		t.Fatalf("应含台湾节点: %v", fetched)
	}
	for u, want := range map[string]int{
		"https://www.example.com/album/23533": 50,
		"https://www.example.com/album/29425": 28,
	} {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != want {
			t.Fatalf("台湾图集 %s 应进树带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p != taiwan {
			t.Fatalf("台湾图集 %s 应挂台湾下，实际父级 %+v", u, p)
		}
	}
	if byURL["https://www.example.com/album/hd/102/"] != nil {
		t.Fatalf("列表分页 /album/hd/102/ 不应建节点")
	}
	if out["tag_total"].(int) <= 220 {
		t.Fatalf("标签总数应超过首页单页 220，实际 %v", out["tag_total"])
	}
}

// Lang 层级定义（2026-12-21）：本站首页那行（顶导航）才是 1 级，
// 点击下拉才是 2 级，2 级下面 3/4/5/6 级，最后套图。
// 真实首页 HTML 里顶导航每个 li 带下拉面板（着装/风格/地域/机构
// 等筛选分类 dd 链接），下拉链接与顶导航链接同在首页被发现；
// 旧规则「首页链到的分类都是 1 级」把下拉分类全平铺到根下
// （线上实测 209 标签平铺、台湾下 0 图集）。
func TestProbeURLTagsHomeNavDropdownLevels(t *testing.T) {
	home := `<div class="header"><div class="nav"><ul>` +
		`<li><a href="/">本站首页</a></li>` +
		`<li><a href="/girl/">美女大全</a><div class="sub"><dl><dt>地域</dt>` +
		`<dd><a href='/girl/t79/' title='台湾正妹'>台湾正妹</a></dd></dl></div></li>` +
		`<li><a href="/album/">女神图集</a><div class="sub">` +
		`<dl><dt>地域</dt><dd><a href='/album/t155/' title='香港'>香港</a></dd>` +
		`<dd><a href='/album/t165/' title='台湾'>台湾</a></dd>` +
		`<dd><a href='/album/t108/' title='日本'>日本</a></dd></dl>` +
		`<dl><dt>机构</dt><dd><a href='/album/t201/' title='爱蜜社'>爱蜜社</a></dd></dl>` +
		`</div></li>` +
		`<li><a href="/album/t108/">岛国美女</a></li>` +
		`<li><a href="/album/hd/">高清套图</a></li>` +
		`<li><a href="/news/">女神情报</a><div class="sub"><dl><dt>栏目</dt>` +
		`<dd><a href='/news/pic/' title='美女图片'>美女图片</a></dd></dl></div></li>` +
		`</ul></div></div>` +
		`<a href="/album/58672"><img src="/thumb_205x308/a.jpg" alt="首页推荐图集 40张"></a>`
	pages := map[string]string{
		"https://www.example.com/": home,
		"https://www.example.com/album/t165/": `<h1>台湾女神</h1>` +
			`<a href="/album/23533"><img src="/thumb_205x308/a.jpg" alt="米妮甜心 家居唯美系写真"></a>` +
			`<a href="/album/23533">50 张</a>` +
			`<a href="/album/29425"><img src="/thumb_205x308/b.jpg" alt="邻家女孩依梨"></a>` +
			`<a href="/album/29425">28 张</a>`,
		"https://www.example.com/news/pic/": `<a href="/news/51441">校花教室自拍 12张</a>`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", 2)
	root := out["tree"].([]*urlTagNode)[0]
	byURL := map[string]*urlTagNode{}
	parentOf := map[string]*urlTagNode{}
	depthOf := map[string]int{}
	var walk func(n, p *urlTagNode, d int)
	walk = func(n, p *urlTagNode, d int) {
		byURL[n.URL] = n
		parentOf[n.URL] = p
		depthOf[n.URL] = d
		for _, c := range n.Children {
			walk(c, n, d+1)
		}
	}
	walk(root, nil, 0)
	// 1 级只有顶导航行：美女大全/女神图集/岛国美女/高清套图/女神情报
	if len(root.Children) != 5 {
		names := []string{}
		for _, c := range root.Children {
			names = append(names, c.Name+" "+c.URL)
		}
		t.Fatalf("1 级应只有 5 个顶导航项，实际 %d: %v", len(root.Children), names)
	}
	// 下拉分类是 2 级，挂各自顶导航项下
	for u, wantParent := range map[string]string{
		"https://www.example.com/album/t165/": "https://www.example.com/album/",
		"https://www.example.com/album/t155/": "https://www.example.com/album/",
		"https://www.example.com/album/t201/": "https://www.example.com/album/",
		"https://www.example.com/girl/t79/":   "https://www.example.com/girl/",
		"https://www.example.com/news/pic/":   "https://www.example.com/news/",
	} {
		if byURL[u] == nil {
			t.Fatalf("下拉分类 %s 应进树", u)
		}
		if p := parentOf[u]; p == nil || p.URL != wantParent {
			t.Fatalf("下拉分类 %s 应挂 %s 下，实际父级 %+v", u, wantParent, p)
		}
		if depthOf[u] != 2 {
			t.Fatalf("下拉分类 %s 应为 2 级，实际深度 %d", u, depthOf[u])
		}
	}
	// 岛国美女同为 t108：顶导航行里是 1 级（下拉里的日本同一 URL 不重复建）
	if depthOf["https://www.example.com/album/t108/"] != 1 {
		t.Fatalf("岛国美女应为 1 级，实际深度 %d 父级 %+v",
			depthOf["https://www.example.com/album/t108/"], parentOf["https://www.example.com/album/t108/"])
	}
	// 台湾下套图叶子带张数
	for u, want := range map[string]int{
		"https://www.example.com/album/23533": 50,
		"https://www.example.com/album/29425": 28,
	} {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != want {
			t.Fatalf("台湾套图 %s 应进树带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p == nil || p.URL != "https://www.example.com/album/t165/" {
			t.Fatalf("台湾套图 %s 应挂台湾下，实际父级 %+v", u, p)
		}
	}
	// 首页推荐图集不进树
	if byURL["https://www.example.com/album/58672"] != nil {
		t.Fatalf("首页推荐图集不应进树")
	}
}

// 导航结构变体：header 包 logo + ul.menu 嵌套 ul.submenu 下拉
func TestParseNavAnchorsVariants(t *testing.T) {
	htmlText := `<header><a href="/" class="logo">站名</a><ul class="menu">` +
		`<li><a href="/album/">女神图集</a><ul class="submenu">` +
		`<li><a href="/album/t165/">台湾</a></li><li><a href="/album/t155/">香港</a></li></ul></li>` +
		`<li><a href="/news/">女神情报</a></li><li><a href="/girl/">美女大全</a></li>` +
		`</ul></header><a href="/album/t165/">台湾</a>`
	info := parseNavAnchors(htmlText, "https://www.example.com/")
	if !info["https://www.example.com/album/"].top {
		t.Fatalf("女神图集应为顶行: %+v", info)
	}
	tw := info["https://www.example.com/album/t165/"]
	if tw.top || tw.parent != "https://www.example.com/album/" {
		t.Fatalf("台湾应为女神图集下拉: %+v", tw)
	}
	if !info["https://www.example.com/news/"].top || !info["https://www.example.com/girl/"].top {
		t.Fatalf("情报/大全应为顶行: %+v", info)
	}
	// 无导航容器：返回空，调用方回退旧规则
	if got := parseNavAnchors(`<a href="/album/">女神图集</a><a href="/news/">情报</a>`,
		"https://www.example.com/"); len(got) != 0 {
		t.Fatalf("裸链接不应识别导航: %+v", got)
	}
}

// Lang BFS 逻辑（2026-12-21）：提取有网址就记录，再顺网址往下提，
// 不只提取填写的网址；相同网址对比去重。首页一层 209 标签、
// 1 级平铺、台湾下 0，就是没顺网址往下提。
// 夹具：首页 nav 下拉台湾 + 220 个首页链接，台湾页再链图集，
// 同一图集以 www/裸域/http/尾斜杠/分页变体重复出现，只抓一次。
func TestProbeURLTagsBFSRecordAndFollowDedupe(t *testing.T) {
	home := `<div class="nav"><ul>` +
		`<li><a href="/">本站首页</a></li>` +
		`<li><a href="/album/">女神图集</a><div class="sub"><dl><dt>地域</dt>` +
		`<dd><a href='/album/t165/' title='台湾'>台湾</a></dd></dl></div></li>` +
		`<li><a href="/news/">女神情报</a></li></ul></div>`
	for i := 0; i < 220; i++ {
		home += `<a href="/album/` + itoa(60000+i) + `">首页图集` + itoa(i) + ` 40张</a>`
	}
	pages := map[string]string{
		"https://www.example.com/": home,
		"https://www.example.com/album/": `<a href="/album/t165/">台湾</a>` +
			`<a href="https://example.com/album/t165">台湾</a>` +
			`<a href="http://www.example.com/album/t165/?p=2">台湾2</a>`,
		"https://www.example.com/album/t165/": `<h1>台湾女神</h1>` +
			`<a href="/album/23533">米妮甜心 50张</a>` +
			`<a href="https://example.com/album/23533/">米妮甜心 50张</a>` +
			`<a href="/album/29425">邻家女孩 28张</a>` +
			`<a href="/album/t165/?p=2">2</a><a href="/album/t165/2/">2</a>`,
		"https://www.example.com/news/":     `<a href="/news/pic/">美女图片</a>`,
		"https://www.example.com/news/pic/": `<a href="/news/51441">校花教室自拍 12张</a>`,
	}
	fetched := map[string]int{}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		fetched[canonicalTagURLKey(rawURL)]++
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", 2)
	if out["tag_total"].(int) <= 220 {
		t.Fatalf("BFS 往下提后标签总数应 >220，实际 %v pages=%v", out["tag_total"], out["pages_fetched"])
	}
	for k, n := range fetched {
		if n > 1 {
			t.Fatalf("相同网址 %s 应只抓一次，实际 %d 次", k, n)
		}
	}
	if fetched[canonicalTagURLKey("https://www.example.com/album/t165/")] != 1 {
		t.Fatalf("台湾页应被顺网址抓到一次: %v", fetched)
	}
	byURL := map[string]*urlTagNode{}
	parentOf := map[string]*urlTagNode{}
	depthOf := map[string]int{}
	var walk func(n, p *urlTagNode, d int)
	walk = func(n, p *urlTagNode, d int) {
		byURL[n.URL] = n
		parentOf[n.URL] = p
		depthOf[n.URL] = d
		for _, c := range n.Children {
			walk(c, n, d+1)
		}
	}
	walk(out["tree"].([]*urlTagNode)[0], nil, 0)
	taiwan := byURL["https://www.example.com/album/t165/"]
	if taiwan == nil || depthOf[taiwan.URL] != 2 {
		t.Fatalf("台湾应嵌套为 2 级: %+v depth=%d", taiwan, depthOf["https://www.example.com/album/t165/"])
	}
	for u, want := range map[string]int{
		"https://www.example.com/album/23533": 50,
		"https://www.example.com/album/29425": 28,
	} {
		node := byURL[u]
		if node == nil || node.ImageCount != want {
			t.Fatalf("台湾图集 %s 应进树带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p != taiwan {
			t.Fatalf("台湾图集 %s 应挂台湾下，实际父级 %+v", u, p)
		}
	}
}

// 线上形态（3轮/已采209页/标签树209/台湾下0图集）：外层 div.header
// 包住整页（导航+图集列表），旧 parseNavAnchors 选链接最多的外层容器，
// 图集卡片 li 被误判导航顶行，发现父级只记根，rebuild 按「只被首页
// 链到」把分类下图集整批剔除。规格：详情链接永不是导航项，图集
// 记录实际发现页，台湾图集进树挂台湾下。
func TestProbeURLTagsWrapperHeaderAlbumsNotExcluded(t *testing.T) {
	nav := `<div class="nav"><ul>` +
		`<li><a href="/">本站首页</a></li>` +
		`<li><a href="/girl/">美女大全</a></li>` +
		`<li><a href="/album/">女神图集</a><div class="sub"><dl><dt>地域</dt>` +
		`<dd><a href='/album/t165/'>台湾</a></dd><dd><a href='/album/t155/'>香港</a></dd></dl></div></li>` +
		`<li><a href="/album/t108/">岛国美女</a></li>` +
		`<li><a href="/news/">女神情报</a></li></ul></div>`
	wrap := func(body string) string { return `<div class="header">` + nav + body + `</div>` }
	pages := map[string]string{
		"https://www.example.com/": wrap(`<h1>秀色女神</h1><ul>` +
			`<li><a href="/album/58672"><img src="/thumb/a.jpg" alt="首页图集"></a></li></ul>`),
		"https://www.example.com/album/t165/": wrap(`<h1>台湾女神</h1><ul>` +
			`<li><a href="/album/23533"><img src="/thumb/a.jpg" alt="米妮甜心"><span>50张</span></a>` +
			`<a href="/album/23533">米妮甜心</a></li>` +
			`<li><a href="/album/29425"><img src="/thumb/b.jpg" alt="邻家女孩"><span>28张</span></a>` +
			`<a href="/album/29425">邻家女孩</a></li></ul>`),
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if h, ok := pages[rawURL]; ok {
			return []byte(h), "text/html", rawURL, nil
		}
		return []byte(wrap(`<h1>详情</h1><img src="/i/1.jpg">`)), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", -1)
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
	taiwan := byURL["https://www.example.com/album/t165/"]
	if taiwan == nil {
		t.Fatalf("应含台湾节点: %+v", byURL)
	}
	for u, want := range map[string]int{
		"https://www.example.com/album/23533": 50,
		"https://www.example.com/album/29425": 28,
	} {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != want {
			t.Fatalf("台湾图集 %s 应进树带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p != taiwan {
			t.Fatalf("台湾图集 %s 应挂台湾下，实际父级 %+v", u, p)
		}
	}
	if byURL["https://www.example.com/album/58672"] != nil {
		t.Fatalf("首页推荐图集不应进树")
	}
}

// 子页抓取失败不能静默：page_errors 计数 + 服务端日志记原因（脱敏），
// 前端靠 pages_fetched/page_errors 提示（见 web/ui.html probeUrlTags）。
func TestProbeURLTagsSubpageErrorLogged(t *testing.T) {
	pages := map[string]string{
		"https://example.com/":       `<a href="/cat/ok">正常分类</a><a href="/cat/bad?token=secret123">失败分类</a>`,
		"https://example.com/cat/ok": `<a href="/album/1">图集一</a>`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if rawURL == "https://example.com/cat/bad?token=secret123" {
			return nil, "", rawURL, &httpStatusError{Code: 403}
		}
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	out := probeURLTagsDepth("", "https://example.com/", -1)
	if out["error"] != "" {
		t.Fatalf("子页失败不应让整次提取失败: %+v", out)
	}
	if out["page_errors"] != 1 {
		t.Fatalf("page_errors 应为 1，实际 %v pages=%v", out["page_errors"], out["pages_fetched"])
	}
	logged := buf.String()
	if !strings.Contains(logged, "标签提取子页抓取失败") || !strings.Contains(logged, "HTTP 403") ||
		!strings.Contains(logged, "https://example.com/cat/bad") {
		t.Fatalf("日志应记失败 URL 与原因，实际: %s", logged)
	}
	if strings.Contains(logged, "secret123") {
		t.Fatalf("日志不应带 query 里的 token: %s", logged)
	}
}

func TestSafeProbeErrForLogRedactsProxyCredentials(t *testing.T) {
	err := errors.New(`Get "https://example.com/cat/bad": proxyconnect tcp: dial socks5://user:pass@127.0.0.1:1080: connection refused`)
	got := safeProbeErrForLog(err)
	if strings.Contains(got, "user:pass") || !strings.Contains(got, "socks5://127.0.0.1:1080") {
		t.Fatalf("代理凭据应脱敏: %s", got)
	}
}

// 逐轮提取：第1轮填写网址，第2轮子链接，第3轮再下级，直到图片页为止
func TestProbeURLTagsRoundsToImages(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/":         `<a href="/cat/">分类</a>`,
		"https://www.example.com/cat/":     `<a href="/cat/sub/">子类</a>`,
		"https://www.example.com/cat/sub/": `<a href="/pic/1">图片页一</a><a href="https://other.example.com/x">跨域</a>`,
		"https://www.example.com/pic/1":    `<img src="/img/a.jpg"><img src="/img/b.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return nil, "", rawURL, errors.New("not found")
	}
	var roundsSeen []int
	out := probeURLTagsDepthProgress("", "https://www.example.com/", depthSublink, func(round, pagesFetched, tagTotal, enqueued int, current string) {
		if len(roundsSeen) == 0 || roundsSeen[len(roundsSeen)-1] != round {
			roundsSeen = append(roundsSeen, round)
		}
	})
	if out["rounds"].(int) < 4 {
		t.Fatalf("应逐轮提到图片页（>=4轮），实际 rounds=%v pages=%v", out["rounds"], out["pages_fetched"])
	}
	if len(roundsSeen) < 4 || roundsSeen[0] != 1 {
		t.Fatalf("进度应逐轮回报 1,2,3...，实际 %v", roundsSeen)
	}
}

// 图片少于2张不列标签
func TestProbeURLTagsSmallAlbumNotListed(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/": `<a href="/album/111">单图图集 1张</a><a href="/album/222">多图图集 5张</a>`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", depthSublink)
	for _, tg := range out["tags"].([]urlTag) {
		if strings.Contains(tg.URL, "/album/111") {
			t.Fatalf("1张图集不应列标签: %+v", tg)
		}
	}
	found := false
	for _, tg := range out["tags"].([]urlTag) {
		if strings.Contains(tg.URL, "/album/222") {
			found = true
		}
	}
	if !found {
		t.Fatal("5张图集应列标签")
	}
}

// Lang 实测：美女大全只提内地女神，香港/台湾同级分类没提。
// 同级三分类都抓、图集都进树（每页带全站导航下拉的真实形态）。
func TestProbeURLTagsSiblingCategoriesAllFetched(t *testing.T) {
	nav := `<div class="header"><div class="nav"><ul>` +
		`<li><a href="/">本站首页</a></li>` +
		`<li><a href="/girl/">美女大全</a><div class="sub"><dl><dt>地域</dt>` +
		`<dd><a href='/girl/t79/' title='内地女神'>内地女神</a></dd>` +
		`<dd><a href='/girl/t80/' title='香港女神'>香港女神</a></dd>` +
		`<dd><a href='/girl/t81/' title='台湾正妹'>台湾正妹</a></dd>` +
		`</dl></div></li>` +
		`<li><a href="/album/">女神图集</a><div class="sub"><dl><dt>地域</dt>` +
		`<dd><a href='/album/t155/' title='香港'>香港</a></dd>` +
		`<dd><a href='/album/t165/' title='台湾'>台湾</a></dd>` +
		`</dl></div></li>` +
		`<li><a href="/news/">女神情报</a></li>` +
		`</ul></div></div>`
	album := func(id, name string) string {
		return `<a href="/album/` + id + `"><img src="/thumb_205x308/` + id + `.jpg" alt="` + name + `"></a>` +
			`<a href="/album/` + id + `">50 张</a>`
	}
	pages := map[string]string{
		"https://www.example.com/":            nav + album("90001", "首页推荐"),
		"https://www.example.com/girl/":       nav,
		"https://www.example.com/girl/t79/":   nav + `<h1>内地女神</h1>` + album("91001", "内地图集"),
		"https://www.example.com/girl/t80/":   nav + `<h1>香港女神</h1>` + album("91002", "香港图集"),
		"https://www.example.com/girl/t81/":   nav + `<h1>台湾正妹</h1>` + album("91003", "台湾图集"),
		"https://www.example.com/album/":      nav,
		"https://www.example.com/album/t155/": nav + `<h1>香港女神</h1>` + album("91004", "香港套图"),
		"https://www.example.com/album/t165/": nav + `<h1>台湾女神</h1>` + album("91005", "台湾套图"),
		"https://www.example.com/news/":       nav,
	}
	fetched := map[string]int{}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		fetched[rawURL]++
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", depthSublink)
	root := out["tree"].([]*urlTagNode)[0]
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
	walk(root, nil)
	for cat, alb := range map[string]string{
		"https://www.example.com/girl/t79/":   "https://www.example.com/album/91001",
		"https://www.example.com/girl/t80/":   "https://www.example.com/album/91002",
		"https://www.example.com/girl/t81/":   "https://www.example.com/album/91003",
		"https://www.example.com/album/t155/": "https://www.example.com/album/91004",
		"https://www.example.com/album/t165/": "https://www.example.com/album/91005",
	} {
		if fetched[cat] == 0 {
			t.Fatalf("同级分类 %s 应被抓取，fetched=%v", cat, fetched)
		}
		if byURL[cat] == nil {
			t.Fatalf("同级分类 %s 应进树", cat)
		}
		node := byURL[alb]
		if node == nil {
			t.Fatalf("分类 %s 的图集 %s 应进树", cat, alb)
		}
		if p := parentOf[alb]; p == nil || p.URL != cat {
			t.Fatalf("图集 %s 应挂 %s 下，实际父级 %+v", alb, cat, p)
		}
	}
}

// Lang 实测：2 级内只提第一个网址（美女大全只提内地，香港/台湾没提）。
// 真实站下拉 dd / 列表锚点可能省略 </a>，非贪婪正则会把后续锚点
// 开标签吞进第一个锚点内文，同级网址整批丢失。
func TestProbeURLTagsUnclosedAnchorsSiblings(t *testing.T) {
	nav := `<div class="nav"><ul>` +
		`<li><a href="/">本站首页</li>` +
		`<li><a href="/girl/">美女大全<div class="sub"><dl><dt>地域` +
		`<dd><a href='/girl/t79/'>内地女神` +
		`<dd><a href='/girl/t80/'>香港女神` +
		`<dd><a href='/girl/t81/'>台湾正妹` +
		`</dl></div></li>` +
		`<li><a href="/album/">女神图集<div class="sub"><dl><dt>地域` +
		`<dd><a href='/album/t155/'>香港` +
		`<dd><a href='/album/t165/'>台湾` +
		`</dl></div></li>` +
		`<li><a href="/news/">女神情报</li></ul></div>`
	album := func(id, name string) string {
		return `<li><a href="/album/` + id + `"><img src="/thumb_205x308/` + id + `.jpg" alt="` + name + ` 50张">`
	}
	pages := map[string]string{
		"https://www.example.com/":            nav,
		"https://www.example.com/girl/":       nav,
		"https://www.example.com/girl/t79/":   nav + `<ul>` + album("91001", "内地图集") + album("91011", "内地图集二") + `</ul>`,
		"https://www.example.com/girl/t80/":   nav + `<ul>` + album("91002", "香港图集") + album("91012", "香港图集二") + `</ul>`,
		"https://www.example.com/girl/t81/":   nav + `<ul>` + album("91003", "台湾图集") + album("91013", "台湾图集二") + `</ul>`,
		"https://www.example.com/album/":      nav,
		"https://www.example.com/album/t155/": nav + `<ul>` + album("91004", "香港套图") + `</ul>`,
		"https://www.example.com/album/t165/": nav + `<ul>` + album("91005", "台湾套图") + album("91015", "台湾套图二") + `</ul>`,
		"https://www.example.com/news/":       nav,
	}
	fetched := map[string]int{}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		fetched[rawURL]++
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", depthSublink)
	root := out["tree"].([]*urlTagNode)[0]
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
	walk(root, nil)
	for cat, albs := range map[string][]string{
		"https://www.example.com/girl/t79/":   {"https://www.example.com/album/91001", "https://www.example.com/album/91011"},
		"https://www.example.com/girl/t80/":   {"https://www.example.com/album/91002", "https://www.example.com/album/91012"},
		"https://www.example.com/girl/t81/":   {"https://www.example.com/album/91003", "https://www.example.com/album/91013"},
		"https://www.example.com/album/t155/": {"https://www.example.com/album/91004"},
		"https://www.example.com/album/t165/": {"https://www.example.com/album/91005", "https://www.example.com/album/91015"},
	} {
		if fetched[cat] == 0 {
			t.Fatalf("同级分类 %s 应被抓取，fetched=%v", cat, fetched)
		}
		if byURL[cat] == nil {
			t.Fatalf("同级分类 %s 应进树", cat)
		}
		for _, alb := range albs {
			if byURL[alb] == nil {
				t.Fatalf("分类 %s 的图集 %s 应进树", cat, alb)
			}
			if p := parentOf[alb]; p == nil || p.URL != cat {
				t.Fatalf("图集 %s 应挂 %s 下，实际父级 %+v", alb, cat, p)
			}
		}
	}
}

// 线上形态（2026-12-21）：首页子链提取 3 轮、已采 209 页、标签停在 209，
// 台湾下 0 图集——子页抓到了却没带来新网址。真实站对无 Referer 的
// 直达请求常回只有导航的空壳页；逐级提取必须带父页面 Referer，
// 像浏览器从 1 级网址逐个点进 2 级网址再记录。诊断计数随结果返回，
// 队列在哪一步停（入队/跳过/重定向/无新标签页）一眼可见。
func TestProbeURLTagsRefererAndDiag(t *testing.T) {
	nav := `<div class="nav"><ul><li><a href="/">本站首页</a></li>` +
		`<li><a href="/album/">女神图集</a><div class="sub"><dl>` +
		`<dd><a href='/album/t155/'>香港</a></dd><dd><a href='/album/t165/'>台湾</a></dd>` +
		`</dl></div></li></ul></div>`
	pages := map[string]string{
		"https://www.example.com/":       nav + `<h1>秀色女神</h1>`,
		"https://www.example.com/album/": nav,
		"https://www.example.com/album/t155/": nav +
			`<a href="/album/91004"><img src="/thumb/a.jpg" alt="香港图集 40张"></a>`,
		"https://www.example.com/album/t165/": nav +
			`<a href="/album/91005"><img src="/thumb/a.jpg" alt="台湾图集甲 50张"></a>` +
			`<a href="/album/91015"><img src="/thumb/b.jpg" alt="台湾图集乙 28张"></a>`,
		"https://www.example.com/album/91004": nav + `<h1>香港图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://www.example.com/album/91005": nav + `<h1>台湾图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://www.example.com/album/91015": nav + `<h1>台湾图集乙</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		// 无 Referer 直达分类页：只回导航空壳（线上 209 无新标签形态）
		if referer == "" && strings.Contains(rawURL, "/album/t") {
			return []byte(nav), "text/html", rawURL, nil
		}
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte(nav), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", -1)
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
	for _, alb := range []string{"https://www.example.com/album/91005", "https://www.example.com/album/91015"} {
		if byURL[alb] == nil {
			t.Fatalf("带 Referer 逐级提取应拿到台湾图集 %s，tag_total=%v diag=%v", alb, out["tag_total"], out["diag"])
		}
		if p := parentOf[alb]; p == nil || p.URL != "https://www.example.com/album/t165/" {
			t.Fatalf("台湾图集 %s 应挂台湾下，实际父级 %+v", alb, p)
		}
	}
	diag, ok := out["diag"].(map[string]int)
	if !ok || diag["enqueued"] < 7 {
		t.Fatalf("诊断计数应含入队数，实际 diag=%v", out["diag"])
	}
	if rounds, ok := out["diag_rounds"].([]map[string]int); !ok || len(rounds) < 3 {
		t.Fatalf("诊断应含逐轮计数，实际 diag_rounds=%v", out["diag_rounds"])
	}
}

// 分页链接先于分类链接被遇到时，绝不能把分类页标 visited：
// 分页 canonical 键与分类页相同，旧逻辑标 visited 后分类页
// 永不入队（2 级内只提第一个网址、其余同级整批丢失形态之一）。
func TestProbeURLTagsPaginationBeforeCategory(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/": `<h1>秀色女神</h1>` +
			`<a href="/album/t165/?p=2">2</a><a href="/album/t165/">更多</a>` +
			`<a href="/album/t155/?p=3">3</a><a href="/album/t155/">更多</a>`,
		"https://www.example.com/album/t165/": `<a href="/album/91005">台湾图集甲 50张</a>`,
		"https://www.example.com/album/t155/": `<a href="/album/91004">香港图集 40张</a>`,
		"https://www.example.com/album/91005": `<h1>台湾图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://www.example.com/album/91004": `<h1>香港图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
	}
	var mu sync.Mutex
	fetched := map[string]int{}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		mu.Lock()
		fetched[rawURL]++
		mu.Unlock()
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", -1)
	for _, cat := range []string{"https://www.example.com/album/t165/", "https://www.example.com/album/t155/"} {
		if fetched[cat] == 0 {
			t.Fatalf("分页先出现时分类页 %s 仍应入队抓取，fetched=%v diag=%v", cat, fetched, out["diag"])
		}
	}
	if diag := out["diag"].(map[string]int); diag["pagination_skip"] < 2 {
		t.Fatalf("分页跳过应计入诊断，实际 diag=%v", diag)
	}
	tags := out["tags"].([]urlTag)
	found := map[string]bool{}
	for _, tg := range tags {
		found[tg.URL] = true
	}
	for _, alb := range []string{"https://www.example.com/album/91005", "https://www.example.com/album/91004"} {
		if !found[alb] {
			t.Fatalf("分类图集 %s 应被记录，tags=%v", alb, tags)
		}
	}
}

// Lang 逻辑全站形态：先提取 1 级网址记录，1 级内每个网址再逐个
// 提取记录，逐级下去网址最少上千。60 个同级分类各 24 图集，
// 记录标签与入队数都应上千，不停在首页一页的 209。
func TestProbeURLTagsThousandsOfURLs(t *testing.T) {
	nav := `<div class="nav"><ul><li><a href="/">本站首页</a></li>` +
		`<li><a href="/album/">女神图集</a><div class="sub"><dl>`
	for c := 0; c < 60; c++ {
		nav += fmt.Sprintf(`<dd><a href='/album/t%d/'>分类%d</a></dd>`, 100+c, c)
	}
	nav += `</dl></div></li></ul></div>`
	pages := map[string]string{"https://www.example.com/": nav + `<h1>秀色女神</h1>`}
	for c := 0; c < 60; c++ {
		s := nav
		for i := 0; i < 24; i++ {
			id := 100000 + c*100 + i
			s += fmt.Sprintf(`<a href="/album/%d">分类图集%d 50张</a>`, id, id)
			pages[fmt.Sprintf("https://www.example.com/album/%d", id)] =
				`<h1>图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`
		}
		pages[fmt.Sprintf("https://www.example.com/album/t%d/", 100+c)] = s
	}
	pages["https://www.example.com/album/"] = nav
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte(nav), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", -1)
	if total := out["tag_total"].(int); total < 1000 {
		t.Fatalf("逐级提取记录网址应上千，实际 tag_total=%d diag=%v", total, out["diag"])
	}
	if diag := out["diag"].(map[string]int); diag["enqueued"] < 1000 {
		t.Fatalf("入队网址应上千，实际 diag=%v", diag)
	}
	var find func(n *urlTagNode, url string) *urlTagNode
	find = func(n *urlTagNode, url string) *urlTagNode {
		if n.URL == url {
			return n
		}
		for _, ch := range n.Children {
			if r := find(ch, url); r != nil {
				return r
			}
		}
		return nil
	}
	cat := find(out["tree"].([]*urlTagNode)[0], "https://www.example.com/album/t159/")
	if cat == nil || len(cat.Children) != 24 {
		t.Fatalf("同级分类 t159 下应有 24 图集，实际 %+v", cat)
	}
}

// 线上诊断形态（3轮209页209标签，入队306，跳过已访123362/
// 分页2457/首页图集97，无新标签页207）：分类页图集链接是
// 分类路径下的数字 ID（/album/t165/58672、相对链接 58673.html），
// 旧逻辑把它们当列表分页：canonical 剥末段归一到分类页、
// extract 直接过滤，图集整批不记录、不入队，每页只剩导航已知链接。
// 规格：图集 ID 与分页页码靠锚文本区分（图集名+张数 vs 纯页码），
// 不同图集 canonical 键互不相同，标签上千、台湾图集进树。
func TestProbeURLTagsCategoryAlbumIDsNotPagination(t *testing.T) {
	if canonicalTagURLKey("https://www.example.com/album/t165/58672") ==
		canonicalTagURLKey("https://www.example.com/album/t165/58673") {
		t.Fatalf("不同图集 canonical 键不应归一相同")
	}
	if canonicalTagURLKey("https://www.example.com/album/t165/58672") ==
		canonicalTagURLKey("https://www.example.com/album/t165/") {
		t.Fatalf("图集 canonical 键不应归一到分类页")
	}
	nav := `<div class="nav"><ul><li><a href="/">本站首页</a></li>` +
		`<li><a href="/album/">女神图集</a><div class="sub"><dl>`
	for c := 0; c < 60; c++ {
		nav += fmt.Sprintf(`<dd><a href='/album/t%d/'>分类%d</a></dd>`, 100+c, c)
	}
	nav += `</dl></div></li></ul></div>`
	pages := map[string]string{"https://www.example.com/": nav + `<h1>秀色女神</h1>`}
	for c := 0; c < 60; c++ {
		s := nav
		for i := 0; i < 24; i++ {
			id := 100000 + c*100 + i
			// 分类路径下数字 ID + 相对链接两种形态，带图集名与张数
			s += fmt.Sprintf(`<a href="/album/t%d/%d"><img src="/thumb/%d.jpg" alt="分类图集%d 50张"></a>`, 100+c, id, id, id)
			pages[fmt.Sprintf("https://www.example.com/album/t%d/%d", 100+c, id)] =
				`<h1>图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`
		}
		s += fmt.Sprintf(`<a href="/album/t%d/2/">2</a><a href="/album/t%d/3/">3</a>`, 100+c, 100+c)
		pages[fmt.Sprintf("https://www.example.com/album/t%d/", 100+c)] = s
	}
	// 台湾分类 t165 在 nav 之外，由女神图集页链到
	pages["https://www.example.com/album/"] = nav + `<a href="/album/t165/">台湾</a>`
	pages["https://www.example.com/album/t165/"] = nav +
		`<a href="58672.html"><img src="/thumb/58672.jpg" alt="台湾图集甲 50张"></a>` +
		`<a href="/album/t165/58673">台湾图集乙 28张</a>` +
		`<a href="/album/t165/2/">2</a>`
	pages["https://www.example.com/album/t165/58672.html"] = `<h1>台湾图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`
	pages["https://www.example.com/album/t165/58673"] = `<h1>台湾图集乙</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte(nav), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", -1)
	if total := out["tag_total"].(int); total < 1000 {
		t.Fatalf("分类图集应记录上千，实际 tag_total=%d diag=%v", total, out["diag"])
	}
	var find func(n *urlTagNode, url string) *urlTagNode
	find = func(n *urlTagNode, url string) *urlTagNode {
		if n.URL == url {
			return n
		}
		for _, ch := range n.Children {
			if r := find(ch, url); r != nil {
				return r
			}
		}
		return nil
	}
	tw := find(out["tree"].([]*urlTagNode)[0], "https://www.example.com/album/t165/")
	if tw == nil {
		t.Fatalf("台湾分类应进树，tree=%+v", out["tree"])
	}
	albums := 0
	for _, ch := range tw.Children {
		if ch.Kind == "album" {
			albums++
		}
	}
	if albums != 2 {
		t.Fatalf("台湾下应有 2 个图集标签，实际 children=%+v diag=%v", tw.Children, out["diag"])
	}
}

// 线上形态（220 标签、zero_new_tag_pages=218）：真实站首页下发
// 会话 Cookie，子页不带 Cookie 只回导航空壳。此前抓取无 Cookie Jar，
// 首页标签提到了，分类页全是空壳、无新标签。规格：同会话逐级抓取
// 带上首页 Cookie，分类页拿到真实内容，标签上千；诊断含子页
// HTML 长度与无新标签样本标题。
func TestProbeURLTagsCookieSessionShell(t *testing.T) {
	nav := `<title>性感美女图片_宅男女神写真_秀色女神</title><div class="nav"><ul>` +
		`<li><a href="/">本站首页</a></li><li><a href="/album/">女神图集</a><div class="sub"><dl>`
	for c := 0; c < 60; c++ {
		nav += fmt.Sprintf(`<dd><a href='/album/t%d/'>分类%d</a></dd>`, 100+c, c)
	}
	nav += `</dl></div></li></ul></div>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/" {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/"})
			fmt.Fprint(w, nav+`<h1>秀色女神</h1>`)
			return
		}
		if ck, err := r.Cookie("session"); err != nil || ck.Value != "ok" {
			fmt.Fprint(w, nav) // 无 Cookie：导航空壳，无新标签
			return
		}
		if strings.HasPrefix(r.URL.Path, "/album/t") {
			var c int
			fmt.Sscanf(strings.Trim(r.URL.Path, "/"), "album/t%d", &c)
			s := nav
			for i := 0; i < 24; i++ {
				id := 100000 + (c-100)*100 + i
				s += fmt.Sprintf(`<a href="/album/%d">分类图集%d 50张</a>`, id, id)
			}
			fmt.Fprint(w, s)
			return
		}
		fmt.Fprint(w, nav+`<h1>图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`)
	}))
	defer srv.Close()
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	// 本地 httptest 是 127.0.0.1，生产 SSRF 校验会拦；测试走内部入口，
	// 其余（Cookie Jar/请求头/重定向）与生产 fetchCtx 完全一致。
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		return fetchCtxInternal(ctx, proxyStr, rawURL, referer, timeout, maxBytes, true, fetchNormal)
	}
	out := probeURLTagsDepth("", srv.URL+"/", -1)
	if total := out["tag_total"].(int); total < 1000 {
		t.Fatalf("带 Cookie 会话逐级提取标签应上千，实际 tag_total=%d diag=%v samples=%v err=%v final=%v",
			total, out["diag"], out["diag_samples"], out["error"], out["final_url"])
	}
	diag := out["diag"].(map[string]int)
	if diag["html_bytes"] <= 0 {
		t.Fatalf("诊断应含子页 HTML 长度，实际 diag=%v", diag)
	}
	if samples, ok := out["diag_samples"].([]map[string]any); ok {
		for _, s := range samples {
			if s["html_bytes"] == nil || s["title"] == nil {
				t.Fatalf("无新标签样本应含 HTML 长度与标题，实际 %v", s)
			}
		}
	}
}

// 轮次按实际提取层级显示：2 级还没提不能先显示 2 轮，
// 全被过滤的空批次不计轮。进度回调轮次只能随实际抓取推进。
func TestProbeURLTagsRoundsActualLevel(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/":            `<a href="/album/">女神图集</a><a href="/album/9001">首页推荐 50张</a>`,
		"https://www.example.com/album/":      `<a href="/album/t165/">台湾</a>`,
		"https://www.example.com/album/t165/": `<a href="/album/91005">台湾图集甲 50张</a>`,
		"https://www.example.com/album/91005": `<h1>台湾图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	var progressRounds []int
	out := probeURLTagsDepthProgress("", "https://www.example.com/", -1,
		func(round, pagesFetched, tagTotal, enqueued int, current string) {
			progressRounds = append(progressRounds, round)
		})
	// 首页(1轮)→女神图集(2轮)→台湾(3轮)→图集(4轮)，首页推荐图集被过滤不计轮
	if out["rounds"].(int) != 4 {
		t.Fatalf("轮次应按实际层级=4，实际 rounds=%v diag_rounds=%v", out["rounds"], out["diag_rounds"])
	}
	for i, r := range progressRounds {
		if r < 1 || r > 4 || (i > 0 && r < progressRounds[i-1]) {
			t.Fatalf("进度轮次应随实际提取单调推进，实际 %v", progressRounds)
		}
	}
	if len(progressRounds) == 0 || progressRounds[0] != 1 {
		t.Fatalf("首个进度应为第1轮（起始页实际抓取后），实际 %v", progressRounds)
	}
	// 图集标签数量：名称自带 50张 必须显示（image_count 与 declared 都带）
	var find func(n *urlTagNode, url string) *urlTagNode
	find = func(n *urlTagNode, url string) *urlTagNode {
		if n.URL == url {
			return n
		}
		for _, ch := range n.Children {
			if r := find(ch, url); r != nil {
				return r
			}
		}
		return nil
	}
	alb := find(out["tree"].([]*urlTagNode)[0], "https://www.example.com/album/91005")
	if alb == nil || alb.ImageCount != 50 || alb.DeclaredImageCount != 50 {
		t.Fatalf("图集标签应带数量 50，实际 %+v", alb)
	}
}

// 线上实测：子页 HTML 是真实页面（样本 63817B、真实标题），
// 但无新标签——解析/过滤把图集链接全丢了。真实图集链接形态
// 多样：相对链接、封面图锚点（无文字/无 alt）、锚文本是导航词、
// 卡片用 data-href/onclick 跳转。规格：记录所有同域名链接为标签，
// 图片少于2张不列。
func TestExtractURLTagsAllSameDomainLinks(t *testing.T) {
	htmlText := `<html><body>
<a href="58672">相对图集 50张</a>
<a href="../29425.html">上级相对 28张</a>
<a href="/album/23533"><img src="/thumb/a.jpg"></a>
<a href="/album/23534">更多</a>
<a href="/album/23535">下一页</a>
<div class="card" data-href="/album/23536" title="卡片图集 33张"><img src="/thumb/b.jpg" alt="卡片图集"></div>
<div class="card" onclick="location.href='/album/23537'" title="点击图集 21张"></div>
<a href="/album/23538">单图 1张</a>
<a href="https://other.com/album/1">外站</a>
</body></html>`
	tags, _, _ := extractURLTagsRaw(htmlText, "https://www.example.com/album/t165/")
	byURL := map[string]urlTag{}
	for _, tg := range tags {
		byURL[tg.URL] = tg
	}
	for _, u := range []string{
		"https://www.example.com/album/t165/58672",
		"https://www.example.com/album/29425.html",
		"https://www.example.com/album/23533",
		"https://www.example.com/album/23534",
		"https://www.example.com/album/23535",
		"https://www.example.com/album/23536",
		"https://www.example.com/album/23537",
	} {
		if _, ok := byURL[u]; !ok {
			t.Fatalf("同域名链接应记录为标签 %s，实际 %+v", u, tags)
		}
	}
	if _, ok := byURL["https://other.com/album/1"]; ok {
		t.Fatalf("跨域链接不应记录: %+v", tags)
	}
	if _, ok := byURL["https://www.example.com/album/23538"]; ok {
		t.Fatalf("图片少于2张不应列标签: %+v", tags)
	}
	if tg := byURL["https://www.example.com/album/23536"]; tg.DeclaredImageCount != 33 {
		t.Fatalf("data-href 卡片应带张数 33: %+v", tg)
	}
}

// 线上实测：当前提取网址只显示首页——进度只在整批抓完合并时回报，
// 抓取期间轮询看到的一直是首页。规格：开始抓某页就回报该页网址；
// 无新标签子页样本带前 10 个链接原文+判定；pagination_skip 同页去重不双计。
func TestProbeURLTagsCurrentURLAndDiagLinks(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/": `<a href="/album/t165/">台湾</a><a href="/album/t166/">香港</a>` +
			`<a href="/album/t165/2/">2</a>`,
		"https://www.example.com/album/t165/": `<title>台湾</title>` +
			`<a href="/album/t166/">香港</a><a href="/album/t165/2/">下一页</a>`,
		"https://www.example.com/album/t166/": `<a href="/">本站首页</a>`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	var currents []string
	out := probeURLTagsDepthProgress("", "https://www.example.com/", -1,
		func(round, pagesFetched, tagTotal, enqueued int, current string) {
			currents = append(currents, current)
		})
	foundSub := false
	for _, c := range currents {
		if c == "https://www.example.com/album/t165/" {
			foundSub = true
		}
	}
	if len(currents) == 0 || currents[0] != "https://www.example.com/" || !foundSub {
		t.Fatalf("当前网址应随抓取更新到子页，实际 %v", currents)
	}
	diag := out["diag"].(map[string]int)
	if diag["pagination_skip"] != 2 {
		t.Fatalf("pagination_skip 应同页去重=2（首页+t165 各1），实际 diag=%v", diag)
	}
	samples, _ := out["diag_samples"].([]map[string]any)
	if len(samples) == 0 {
		t.Fatalf("无新标签子页应有诊断样本，实际 diag=%v", diag)
	}
	var sample map[string]any
	for _, sm := range samples {
		if sm["url"] == "https://www.example.com/album/t165/" {
			sample = sm
		}
	}
	if sample == nil {
		t.Fatalf("样本应含台湾子页，实际 %v", samples)
	}
	links, _ := sample["links"].([]map[string]any)
	if len(links) == 0 || len(links) > 10 {
		t.Fatalf("样本应带前10个链接原文，实际 %v", sample)
	}
	reasons := map[string]string{}
	for _, l := range links {
		reasons[l["href"].(string)] = l["reason"].(string)
	}
	if reasons["/album/t165/2/"] != "pagination" || reasons["/album/t166/"] != "recorded" {
		t.Fatalf("样本链接判定应区分分页/已记录，实际 %v", links)
	}
}

// 线上样本链接全是导航已访（/ /girl/ /album/ /album/t108/）：
// 子页标题为站名通用标题、HTML 63KB。两种形态都要能判/能提：
//  1. JS 壳：图集链接在 script 内嵌 JSON 里（转义 \/ 形态），
//     记录再调用提取，台湾下图集进树带张数；
//  2. 软回首页：子页标题/内容与首页相同，诊断计数与样本明示。
func TestProbeURLTagsScriptEmbeddedAlbumsAndHomeShellDiag(t *testing.T) {
	nav := `<a href="/">首页</a><a href="/girl/">女神</a><a href="/album/">图集</a><a href="/album/t165/">台湾</a>`
	home := `<title>性感美女图片_站名</title>` + nav + `<img src="/i/h1.jpg"><img src="/i/h2.jpg">`
	pages := map[string]string{
		"https://www.example.com/": home,
		// 台湾分类页是 JS 壳：导航 + script 内嵌 JSON 图集（转义形态）
		"https://www.example.com/album/t165/": `<title>性感美女图片_站名</title>` + nav +
			`<script id="__NEXT_DATA__" type="application/json">{"albums":[` +
			`{"title":"台湾图集甲 50张","url":"\/album\/9001"},` +
			`{"title":"台湾图集乙 28张","url":"/album/9002"},` +
			`{"title":"接口","url":"/api/albums?page=1"}]}</script>` +
			`<img src="/i/t1.jpg">`,
		"https://www.example.com/girl/":      home, // 软回首页：内容逐字相同
		"https://www.example.com/album/":     home,
		"https://www.example.com/album/9001": `<title>台湾图集甲</title><h1>台湾图集甲</h1><img src="/i/a1.jpg"><img src="/i/a2.jpg">`,
		"https://www.example.com/album/9002": `<title>台湾图集乙</title><h1>台湾图集乙</h1><img src="/i/b1.jpg"><img src="/i/b2.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", -1)
	tags, _ := out["tags"].([]urlTag)
	byURL := map[string]urlTag{}
	for _, tg := range tags {
		byURL[tg.URL] = tg
	}
	for url, want := range map[string]int{
		"https://www.example.com/album/9001": 50,
		"https://www.example.com/album/9002": 28,
	} {
		tg, ok := byURL[url]
		if !ok || tg.DeclaredImageCount != want {
			t.Fatalf("script 内嵌图集应记录带张数 %s=%d，实际 %+v tags=%v", url, want, tg, tags)
		}
	}
	if _, ok := byURL["https://www.example.com/api/albums?page=1"]; ok {
		t.Fatalf("接口链接不应记录为标签: %v", tags)
	}
	diag := out["diag"].(map[string]int)
	if diag["same_title_as_home_pages"] < 3 || diag["same_content_as_home_pages"] < 2 ||
		diag["zero_new_same_title_pages"] < 1 {
		t.Fatalf("同首页标题/内容诊断计数应明示，实际 diag=%v", diag)
	}
	samples, _ := out["diag_samples"].([]map[string]any)
	found := false
	for _, sm := range samples {
		if sm["title_same_as_home"] == true && sm["home_title"] == "性感美女图片_站名" {
			found = true
			if _, ok := sm["image_count"].(int); !ok {
				t.Fatalf("样本应带图片数，实际 %v", sm)
			}
			if sm["home_image_count"] != 2 {
				t.Fatalf("样本应带首页图片数=2，实际 %v", sm)
			}
		}
	}
	if !found {
		t.Fatalf("无新标签样本应标标题同首页，实际 %v", samples)
	}
}

// 线上形态：代理出口抓任何子路径都回首页逐字内容
// （same_content_as_home=208，标签停在 209）。修复：串行逐个提取，
// 子页回首页时换请求方式（直连/手机UA/无指纹头）逐个试，
// 成功方式后续沿用，台湾图集应进树；抓取并发恒为 1。
func TestProbeURLTagsHomeShellBypassSerial(t *testing.T) {
	home := `<html><head><title>性感美女图片_宅男女神写真_秀色女神</title></head><body>` +
		`<a href="/album/t165/">台湾</a><a href="/album/t1/">内地</a></body></html>`
	pages := map[string]string{
		"https://www.example.com/": home,
		"https://www.example.com/album/t165/": `<html><head><title>台湾女神</title></head><body>` +
			`<a href="/album/9001"><img src="/thumb_205x308/9001.jpg" alt="台湾图集甲 50张"></a>` +
			`<a href="/album/9002"><img src="/thumb_205x308/9002.jpg" alt="台湾图集乙 28张"></a></body></html>`,
		"https://www.example.com/album/t1/": `<html><head><title>内地女神</title></head><body>` +
			`<a href="/album/8001"><img src="/thumb_205x308/8001.jpg" alt="内地图集甲 65张"></a></body></html>`,
		"https://www.example.com/album/9001": `<h1>台湾图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://www.example.com/album/9002": `<h1>台湾图集乙</h1><img src="/i/3.jpg"><img src="/i/4.jpg">`,
		"https://www.example.com/album/8001": `<h1>内地图集甲</h1><img src="/i/5.jpg"><img src="/i/6.jpg">`,
	}
	old, oldSlow, oldBypass := urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay
	t.Cleanup(func() { urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay = old, oldSlow, oldBypass })
	urlTagsSlowDelay, urlTagsBypassDelay = 0, 0
	var mu sync.Mutex
	inflight, maxInflight := 0, 0
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		mu.Lock()
		inflight++
		if inflight > maxInflight {
			maxInflight = inflight
		}
		mu.Unlock()
		time.Sleep(2 * time.Millisecond) // 并发整批时能测出 inflight>1
		defer func() { mu.Lock(); inflight--; mu.Unlock() }()
		if proxyStr != "" && rawURL != "https://www.example.com/" {
			return []byte(home), "text/html", rawURL, nil // 代理出口：子页全回首页
		}
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}

	out := probeURLTagsDepth("socks5://127.0.0.1:1080", "https://www.example.com/", depthSublink)
	if maxInflight != 1 {
		t.Fatalf("提取应串行逐个，实际最大并发 %d", maxInflight)
	}
	diag := out["diag"].(map[string]int)
	if diag["bypass_success"] < 1 {
		t.Fatalf("子页回首页应换直连绕过成功，diag=%v", diag)
	}
	if out["fetch_strategy"] != "直连+桌面UA" {
		t.Fatalf("成功方式应沿用直连，实际 %v", out["fetch_strategy"])
	}
	byURL := map[string]*urlTagNode{}
	var walk func(n *urlTagNode)
	walk = func(n *urlTagNode) {
		byURL[n.URL] = n
		for _, c := range n.Children {
			walk(c)
		}
	}
	for _, r := range out["tree"].([]*urlTagNode) {
		walk(r)
	}
	tw := byURL["https://www.example.com/album/t165/"]
	if tw == nil {
		t.Fatalf("台湾节点应进树，byURL=%v diag=%v", byURL, diag)
	}
	albums := 0
	for _, c := range tw.Children {
		if c.Kind == "album" {
			albums++
		}
	}
	if albums != 2 {
		t.Fatalf("台湾下应有 2 个图集（绕过后逐级提取），实际 %d children=%+v diag=%v", albums, tw.Children, diag)
	}
}

// 无代理时桌面指纹被回首页，换手机UA 应绕过。
func TestProbeURLTagsHomeShellBypassMobileUA(t *testing.T) {
	home := `<html><head><title>站名标题</title></head><body><a href="/album/t165/">台湾</a></body></html>`
	old, oldSlow, oldBypass := urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay
	t.Cleanup(func() { urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay = old, oldSlow, oldBypass })
	urlTagsSlowDelay, urlTagsBypassDelay = 0, 0
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if rawURL == "https://www.example.com/" {
			return []byte(home), "text/html", rawURL, nil
		}
		if variant != fetchMobileUA {
			return []byte(home), "text/html", rawURL, nil // 桌面/无指纹头都回首页
		}
		if rawURL == "https://www.example.com/album/t165/" {
			return []byte(`<html><head><title>台湾女神</title></head><body>` +
					`<a href="/album/9001"><img src="/thumb_205x308/9001.jpg" alt="台湾图集甲 50张"></a></body></html>`),
				"text/html", rawURL, nil
		}
		return []byte(`<h1>台湾图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", depthSublink)
	diag := out["diag"].(map[string]int)
	if diag["bypass_success"] < 1 || out["fetch_strategy"] != "直连+手机UA" {
		t.Fatalf("应换手机UA绕过并沿用，strategy=%v diag=%v", out["fetch_strategy"], diag)
	}
	if total, _ := out["tag_total"].(int); total < 2 {
		t.Fatalf("绕过后应提取到图集标签，tag_total=%d diag=%v", total, diag)
	}
}

// 线上形态（直连+手机UA绕过后）：样本链接 /album/11983 等图集全
// visited、标签174、台湾下 0。图集先被首页推荐和 /album/ 浅层分类
// 发现入队（visited），台湾分类在 /girl/t165/ 下再链同一批图集时
// 不重复入队，但必须记录发现关系挂台湾下带数量；共同路径前缀
// 不能让浅层 /album/ 抢走最深分类的图集。台湾页带横幅非链接图
// 也不能误判 slug 图集被排除为父级。
func TestProbeURLTagsVisitedAlbumsRecordedUnderDeepestCategory(t *testing.T) {
	pages := map[string]string{
		"https://www.example.com/": `<title>站名</title><h1>站名</h1>` +
			`<a href="/album/">女神图集</a><a href="/girl/">美女大全</a>` +
			`<a href="/album/11983"><img src="/thumb/11983.jpg" alt="图集甲 65张"></a>` +
			`<a href="/album/11984"><img src="/thumb/11984.jpg" alt="图集乙 28张"></a>`,
		"https://www.example.com/album/": `<h1>女神图集</h1>` +
			`<a href="/album/11983"><img src="/thumb/11983.jpg" alt="图集甲 65张"></a>` +
			`<a href="/album/11984"><img src="/thumb/11984.jpg" alt="图集乙 28张"></a>`,
		"https://www.example.com/girl/": `<h1>美女大全</h1><a href="/girl/taiwan/">台湾</a>`,
		"https://www.example.com/girl/taiwan/": `<h1>台湾女神</h1><img src="/banner/tw.jpg">` +
			`<a href="/album/11983"><img src="/cover/11983.jpg" alt="图集甲 65张"></a>` +
			`<a href="/album/11984"><img src="/cover/11984.jpg" alt="图集乙 28张"></a>`,
		"https://www.example.com/album/11983": `<h1>图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://www.example.com/album/11984": `<h1>图集乙</h1><img src="/i/3.jpg"><img src="/i/4.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", depthSublink)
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
	taiwan := byURL["https://www.example.com/girl/taiwan/"]
	if taiwan == nil || taiwan.Kind == "album" {
		t.Fatalf("台湾应是分类节点: %+v", taiwan)
	}
	for u, want := range map[string]int{
		"https://www.example.com/album/11983": 65,
		"https://www.example.com/album/11984": 28,
	} {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != want {
			t.Fatalf("已访图集 %s 应记录为标签带张数 %d: %+v", u, want, node)
		}
		if p := parentOf[u]; p != taiwan {
			t.Fatalf("已访图集 %s 应挂最深分类台湾下，实际父级 %+v", u, p)
		}
	}
}

// 线上形态（2026-12-21 17:57）：xsnvshen 首页导航下拉直链台湾
// /girl/taiwan/，台湾页与 /album/、/album/hd/ 同层（level=1）
// 链同一批图集，图集 recorded 但台湾下 0：共同前缀排序让
// /album/hd/（与图集同属 album 段）抢走图集。
func TestProbeURLTagsTaiwanNavDirectLinkAlbums(t *testing.T) {
	albums := `<a href="/album/11983"><img src="/thumb/11983.jpg" alt="图集甲 65张"></a>` +
		`<a href="/album/11984"><img src="/thumb/11984.jpg" alt="图集乙 28张"></a>`
	pages := map[string]string{
		"https://www.example.com/": `<title>站名</title><h1>站名</h1>` +
			`<a href="/album/">女神图集</a><a href="/album/hd/">高清套图</a>` +
			`<a href="/girl/">美女大全</a><a href="/girl/taiwan/">台湾</a>` + albums,
		"https://www.example.com/album/":       `<h1>女神图集</h1>` + albums,
		"https://www.example.com/album/hd/":    `<h1>高清套图</h1>` + albums,
		"https://www.example.com/girl/":        `<h1>美女大全</h1><a href="/girl/taiwan/">台湾</a>`,
		"https://www.example.com/girl/taiwan/": `<h1>台湾女神</h1>` + albums,
		"https://www.example.com/album/11983":  `<h1>图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
		"https://www.example.com/album/11984":  `<h1>图集乙</h1><img src="/i/3.jpg"><img src="/i/4.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", depthSublink)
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
	taiwan := byURL["https://www.example.com/girl/taiwan/"]
	if taiwan == nil {
		t.Fatalf("应含台湾节点: %+v", byURL)
	}
	albumKids := 0
	for _, c := range taiwan.Children {
		if c.Kind == "album" {
			albumKids++
			if c.ImageCount <= 0 {
				t.Fatalf("台湾下图集应带数量: %+v", c)
			}
		}
	}
	if albumKids == 0 {
		for u, p := range parentOf {
			t.Logf("node %s parent %v", u, p)
		}
		t.Fatalf("台湾下应有图集，实际 0")
	}
}

// 线上形态（2026-12-21 18:09）：xsnvshen 每个地域分类右侧同 62 个
// 图集、47 个无名字无数量。分类页共用推荐区图集被逐页记成各分类
// 发现，再多父级克隆到每个分类；封面锚 title 是站名、图集名/张数
// 在锚外卡片文本里，没回填。
func TestProbeURLTagsAlbumsFilteredByDiscoveryCategory(t *testing.T) {
	regions := []string{"taiwan", "hongkong", "neidi", "japan", "korea"}
	home := `<title>秀色女神</title><h1>秀色女神</h1><a href="/album/">女神图集</a>`
	pages := map[string]string{}
	for i, r := range regions {
		home += fmt.Sprintf(`<a href="/album/t%d/">地域%d</a>`, 100+i, i)
		own := 20000 + i
		pages[fmt.Sprintf("https://www.example.com/album/t%d/", 100+i)] =
			// header 不闭合 + 主列表容器带 widget/rank 词：旧判定整页
			// 主列表全判 chrome，地域右侧全 0（线上形态）
			fmt.Sprintf(`<header><nav><a href="/">首页</a></nav><h1>地域%d</h1><div class="widget rank-list">`, i) +
				// 本分类图集：封面锚 title=站名，名字/张数在锚外卡片文本
				fmt.Sprintf(`<div class="card"><a href="/album/%d" title="秀色女神"><img src="/c/%d.jpg"></a><div class="t">地域图集%d</div><span>%d张</span></div>`, own, own, i, 30+i) +
				// 全站共用推荐区：每分类页同 2 个图集
				`<aside class="recommend"><a href="/album/30001" title="秀色女神"><img src="/c/30001.jpg"></a>` +
				`<a href="/album/30002" title="秀色女神"><img src="/c/30002.jpg"></a></aside>` +
				// 无推荐标记的共享图集：5 个分类主列表都链（共用列表形态）
				`<a href="/album/30003"><img src="/c/30003.jpg" alt="共享图集 44张"></a>`
		pages[fmt.Sprintf("https://www.example.com/album/%d", own)] =
			fmt.Sprintf(`<title>秀色女神</title><h1>秀色女神</h1>`)
		_ = r
	}
	pages["https://www.example.com/"] = home
	pages["https://www.example.com/album/"] = `<h1>女神图集</h1>`
	for _, id := range []int{30001, 30002, 30003} {
		pages[fmt.Sprintf("https://www.example.com/album/%d", id)] = `<title>秀色女神</title><h1>秀色女神</h1>`
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", depthSublink)
	byURL := map[string]*urlTagNode{}
	var walk func(n *urlTagNode)
	walk = func(n *urlTagNode) {
		if _, ok := byURL[n.URL]; !ok {
			byURL[n.URL] = n
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(out["tree"].([]*urlTagNode)[0])
	for i := range regions {
		cat := byURL[fmt.Sprintf("https://www.example.com/album/t%d/", 100+i)]
		if cat == nil {
			t.Fatalf("缺地域分类 t%d", 100+i)
		}
		var albums []*urlTagNode
		for _, c := range cat.Children {
			if c.Kind == "album" {
				albums = append(albums, c)
			}
		}
		// 主列表图集保留（本分类 + 5 分类主列表共有的 30003），
		// 只有推荐区 30001/30002 过滤
		if len(albums) != 2 {
			names := []string{}
			for _, a := range albums {
				names = append(names, a.URL+" "+a.Name)
			}
			t.Fatalf("地域%d 右侧应有主列表 2 个图集，实际 %d: %v", i, len(albums), names)
		}
		wantName := fmt.Sprintf("地域图集%d", i)
		found := false
		for _, a := range albums {
			if a.Name == wantName && a.ImageCount == 30+i {
				found = true
			}
			if strings.HasSuffix(a.URL, "/30001") || strings.HasSuffix(a.URL, "/30002") {
				t.Fatalf("地域%d 推荐区图集不应进右侧: %s", i, a.URL)
			}
		}
		if !found {
			t.Fatalf("地域%d 图集名字/数量应回填 %s/%d，实际 %+v", i, wantName, 30+i, albums)
		}
	}
}

// Lang：默认优先直连，限流自动切设置的代理（cfg.Proxy 香港代理），
// 不是其他代理。直连分类页回限流文案 → 切 cfg.Proxy 拿到真实页并沿用；
// 代理图集页再限流 → 切回直连。限流文案不进标签。
func TestProbeURLTagsRateLimitExitRotation(t *testing.T) {
	home := `<html><head><title>站名</title></head><body><a href="/album/t165/">台湾</a></body></html>`
	limited := `<html><body><script>alert("您的请求过于频繁，请稍后再试")</script></body></html>`
	pages := map[string]string{
		"https://www.example.com/": home,
		"https://www.example.com/album/t165/": `<html><head><title>台湾女神</title></head><body>` +
			`<a href="/album/9001"><img src="/thumb/9001.jpg" alt="台湾图集甲 50张"></a></body></html>`,
		"https://www.example.com/album/9001": `<h1>台湾图集甲</h1><img src="/i/1.jpg"><img src="/i/2.jpg">`,
	}
	old, oldSlow, oldBypass := urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay
	cfgMu.Lock()
	oldProxy := cfg.Proxy
	cfg.Proxy = "socks5://127.0.0.1:1080" // 设置里的代理（香港代理形态）
	cfgMu.Unlock()
	t.Cleanup(func() {
		urlTagsFetchFn, urlTagsSlowDelay, urlTagsBypassDelay = old, oldSlow, oldBypass
		cfgMu.Lock()
		cfg.Proxy = oldProxy
		cfgMu.Unlock()
	})
	urlTagsSlowDelay, urlTagsBypassDelay = 0, 0
	var exits []string
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		exits = append(exits, proxyStr)
		// 直连：分类页限流；设置代理：图集页限流。两出口各限一段，须来回切换
		if proxyStr == "" && rawURL == "https://www.example.com/album/t165/" {
			return []byte(limited), "text/html", rawURL, nil
		}
		if proxyStr != "" && rawURL == "https://www.example.com/album/9001" {
			return nil, "", rawURL, &httpStatusError{Code: 429}
		}
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://www.example.com/", depthSublink) // 默认直连
	diag := out["diag"].(map[string]int)
	if diag["rate_limited_pages"] < 2 || diag["exit_rotations"] < 2 || diag["bypass_success"] < 2 {
		t.Fatalf("限流应自动切换两次（直连→设置代理→直连），diag=%v", diag)
	}
	if out["fetch_strategy"] != "直连+桌面UA" {
		t.Fatalf("最后应切回直连并沿用，实际 %v diag=%v", out["fetch_strategy"], diag)
	}
	if len(exits) == 0 || exits[0] != "" {
		t.Fatalf("应默认优先直连，出口序列 %v", exits)
	}
	for _, e := range exits {
		if e != "" && e != "socks5://127.0.0.1:1080" {
			t.Fatalf("只能切设置的代理，不能用其他代理，出口序列 %v", exits)
		}
	}
	for _, tg := range out["tags"].([]urlTag) {
		if strings.Contains(tg.Name, "过于频繁") {
			t.Fatalf("限流文案不应进标签: %+v", tg)
		}
	}
	found := false
	var walk func(n *urlTagNode)
	walk = func(n *urlTagNode) {
		if n.URL == "https://www.example.com/album/9001" && n.Kind == "album" {
			found = true
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	for _, r := range out["tree"].([]*urlTagNode) {
		walk(r)
	}
	if !found {
		t.Fatalf("轮换后图集应进树，diag=%v tree=%+v", diag, out["tree"])
	}
}

// 开启代理（__config__）提取走设置代理 cfg.Proxy；未开启默认优先直连，
// 限流时 probe 内自动切设置代理。其他 proxy 值忽略（不接受其他代理）。
func TestHandleURLTagsDirectFirstAutoProxy(t *testing.T) {
	oldFn := probeURLTagsFn
	cfgMu.Lock()
	oldProxy := cfg.Proxy
	cfg.Proxy = "socks5://127.0.0.1:1080"
	cfgMu.Unlock()
	t.Cleanup(func() {
		probeURLTagsFn = oldFn
		cfgMu.Lock()
		cfg.Proxy = oldProxy
		cfgMu.Unlock()
	})
	var got []string
	probeURLTagsFn = func(proxyStr, rawURL string, depth int) map[string]any {
		got = append(got, proxyStr)
		return map[string]any{"url": rawURL, "tags": []urlTag{}, "tag_total": 0}
	}
	for _, body := range []map[string]any{
		{"urls": []any{"https://www.example.com/"}},
		{"urls": []any{"https://www.example.com/"}, "proxy": ""},
		{"urls": []any{"https://www.example.com/"}, "proxy": "__auto__"},
		{"urls": []any{"https://www.example.com/"}, "proxy": "__config__"},
		{"urls": []any{"https://www.example.com/"}, "proxy": "__direct__"},
		{"urls": []any{"https://www.example.com/"}, "proxy": "socks5://10.0.0.9:9999"},
	} {
		handleURLTags(httptest.NewRecorder(), body)
	}
	// 未开启直连优先；开启代理走设置代理；其他代理不接受
	want := []string{"", "", "", "socks5://127.0.0.1:1080", "", ""}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 次提取出口应为 %q，实际 %q（全部 %v）", i, want[i], got[i], got)
		}
	}
}
