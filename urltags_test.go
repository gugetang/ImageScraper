package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExtractURLTags(t *testing.T) {
	htmlText := `<html><body>
<a href="/">首页</a>
<a href="/login">登录</a>
<a href="/register">注册</a>
<a href="/page/2">2</a>
<a href="/page/3">下一页</a>
<a href="https://other.com/photo">外站写真</a>
<a href="/gallery/photo">写真</a>
<a href="/gallery/photo#top">写真</a>
<a href="/gallery/set"><span>套</span>图 &amp; 写真</a>
<a href="/gallery/japan" title="日本">  </a>
<a href="/gallery/korea-beauty"></a>
<a href="/img/1.jpg">大图</a>
<a href="javascript:void(0)">点我</a>
<a href="#frag">锚点</a>
<a href="/gallery">当前页</a>
<a href="/tag/a">同名</a>
<a href="/tag/b">同名</a>
<a href="/about">About Us</a>
<a href="/next">Next</a>
</body></html>`
	tags, _, truncated := extractURLTags(htmlText, "https://example.com/gallery")
	if truncated {
		t.Fatal("不应截断")
	}
	byURL := map[string]urlTag{}
	for _, tg := range tags {
		byURL[tg.URL] = tg
	}
	// 记录所有同域名链接为标签（导航/分页/账号页也记录，只在入队
	// 抓取环节跳过）；外站/图片文件/当前页仍过滤
	for _, bad := range []string{
		"https://other.com/photo", "https://example.com/img/1.jpg",
		"https://example.com/gallery",
	} {
		if _, ok := byURL[bad]; ok {
			t.Fatalf("应过滤 %s，实际标签: %+v", bad, tags)
		}
	}
	// 同 URL 合并计数
	if tg := byURL["https://example.com/gallery/photo"]; tg.Name != "写真" || tg.Count != 2 {
		t.Fatalf("写真合并错误: %+v", tg)
	}
	// 嵌套标签剥离 + 实体解码
	if tg := byURL["https://example.com/gallery/set"]; tg.Name != "套图 & 写真" {
		t.Fatalf("嵌套/实体处理错误: %+v", tg)
	}
	// 无文字用 title
	if tg := byURL["https://example.com/gallery/japan"]; tg.Name != "日本" {
		t.Fatalf("title 回退错误: %+v", tg)
	}
	// 无文字无 title 用路径末段
	if tg := byURL["https://example.com/gallery/korea-beauty"]; tg.Name != "korea beauty" {
		t.Fatalf("路径名回退错误: %+v", tg)
	}
	// 同名不同 URL 保留并加路径区分
	a, b := byURL["https://example.com/tag/a"], byURL["https://example.com/tag/b"]
	if a.Name == b.Name || !strings.Contains(a.Name, "/tag/a") || !strings.Contains(b.Name, "/tag/b") {
		t.Fatalf("同名区分错误: %+v %+v", a, b)
	}
	if len(tags) != 13 {
		t.Fatalf("同域名链接应全部记录为 13 个标签，实际 %d: %+v", len(tags), tags)
	}
}

func TestExtractURLTagsTruncate(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&sb, `<a href="/t/%d">标签%d</a>`, i, i)
	}
	tags, total, truncated := extractURLTags(sb.String(), "https://example.com/")
	if truncated || len(tags) != 1200 || total != 1200 {
		t.Fatalf("标签数不限应全部返回1200，实际 %d total=%d truncated=%v", len(tags), total, truncated)
	}
	// 201个标签不再截断丢失
	sb.Reset()
	for i := 0; i < 201; i++ {
		fmt.Fprintf(&sb, `<a href="/t/%d">标签%d</a>`, i, i)
	}
	tags, total, truncated = extractURLTags(sb.String(), "https://example.com/")
	if truncated || len(tags) != 201 || total != 201 {
		t.Fatalf("201个标签应全部返回，实际 %d total=%d truncated=%v", len(tags), total, truncated)
	}
}

func TestProbeURLTagsRejectsBadScheme(t *testing.T) {
	out := probeURLTags("", "file:///etc/passwd")
	if out["error"] == "" {
		t.Fatalf("file:// 应被拒绝: %+v", out)
	}
	// 内网地址走现有 SSRF 防护拦截（不绕过）
	out = probeURLTags("", "http://127.0.0.1:8765/")
	if out["error"] == "" {
		t.Fatalf("回环地址应被 SSRF 防护拦截: %+v", out)
	}
}

// fakeTagSite 注入假站点：三层结构 + 环 + 跨域链接，记录每页抓取次数
func fakeTagSite(t *testing.T) map[string]int {
	t.Helper()
	pages := map[string]string{
		"https://example.com/": `<a href="/cat/a">美女</a><a href="/cat/a">美女</a>` +
			`<a href="/cat/b">帅哥</a><a href="https://other.com/x">外站</a><img src="/i/1.jpg">`,
		"https://example.com/cat/a": `<a href="/album/1">图集一</a><a href="/tag/x">写真</a>` +
			`<a href="/">首页</a><a href="https://other.com/y">外站二</a>`,
		"https://example.com/cat/b":   `<a href="/tag/x">写真</a><a href="/album/2">图集二</a>`,
		"https://example.com/album/1": `<a href="/tag/deep">深层标签</a><a href="/cat/a">返回分类</a>`,
		"https://example.com/album/2": `<a href="/tag/deep2">深层二</a>`,
		"https://example.com/tag/x":   `<a href="/">首页</a>`,
	}
	counts := map[string]int{}
	var mu sync.Mutex
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		mu.Lock()
		counts[rawURL]++
		mu.Unlock()
		htmlText, ok := pages[rawURL]
		if !ok {
			return []byte("<html></html>"), "text/html", rawURL, nil
		}
		return []byte(htmlText), "text/html", rawURL, nil
	}
	return counts
}

func tagURLsOf(out map[string]any) map[string]urlTag {
	byURL := map[string]urlTag{}
	for _, tg := range out["tags"].([]urlTag) {
		byURL[tg.URL] = tg
	}
	return byURL
}

func TestProbeURLTagsDepthLevels(t *testing.T) {
	fakeTagSite(t)
	// 当前页面：只本页标签
	out := probeURLTagsDepth("", "https://example.com/", 0)
	byURL := tagURLsOf(out)
	if out["error"] != "" || out["pages_fetched"] != 1 || len(byURL) != 2 {
		t.Fatalf("depth=0 应只抓当前页 2 个标签: %+v", out)
	}
	if byURL["https://example.com/cat/a"].Count != 2 {
		t.Fatalf("同页重复链接应合并计数: %+v", byURL)
	}
	if out["image_count"] != 1 {
		t.Fatalf("起始页图片数应为 1: %+v", out)
	}
	// 旧子链1 并入当前页面+子链不限深度：深层标签也到
	out = probeURLTagsDepth("", "https://example.com/", 1)
	byURL = tagURLsOf(out)
	for _, want := range []string{"/cat/a", "/cat/b", "/album/1", "/album/2", "/tag/x"} {
		if _, ok := byURL["https://example.com"+want]; !ok {
			t.Fatalf("depth=1 缺标签 %s: %+v", want, byURL)
		}
	}
	if _, ok := byURL["https://example.com/tag/deep"]; !ok {
		t.Fatalf("旧 depth=1 应映射子链不限深度到深层标签: %+v", byURL)
	}
	// 写真被两个分类页引用：合并计数 2
	if byURL["https://example.com/tag/x"].Count != 2 {
		t.Fatalf("跨页同 URL 应合并计数: %+v", byURL["https://example.com/tag/x"])
	}
	// 旧子链2 同样映射子链不限深度：到深层
	out = probeURLTagsDepth("", "https://example.com/", 2)
	byURL = tagURLsOf(out)
	if _, ok := byURL["https://example.com/tag/deep"]; !ok {
		t.Fatalf("depth=2 应含深层标签: %+v", byURL)
	}
	if _, ok := byURL["https://example.com/tag/deep2"]; !ok {
		t.Fatalf("depth=2 应含深层二: %+v", byURL)
	}
}

func TestProbeURLTagsSublinkRingAndCrossDomain(t *testing.T) {
	counts := fakeTagSite(t)
	out := probeURLTagsDepth("", "https://example.com/", -1)
	byURL := tagURLsOf(out)
	if out["error"] != "" || out["timeout"] != false {
		t.Fatalf("子链提取不应报错/超时: %+v", out)
	}
	for _, want := range []string{"/cat/a", "/album/1", "/tag/deep", "/tag/deep2"} {
		if _, ok := byURL["https://example.com"+want]; !ok {
			t.Fatalf("子链缺标签 %s: %+v", want, byURL)
		}
	}
	// 环去重：每页只抓一次
	for u, n := range counts {
		if n != 1 {
			t.Fatalf("页面 %s 被抓 %d 次，应去重只抓一次", u, n)
		}
	}
	// 跨域不跟：other.com 从未被抓、也不进标签
	for u := range counts {
		if strings.Contains(u, "other.com") {
			t.Fatalf("跨域链接不应跟进: %s", u)
		}
	}
	for u := range byURL {
		if strings.Contains(u, "other.com") {
			t.Fatalf("跨域链接不应进标签: %s", u)
		}
	}
}

func TestProbeURLTagsTimeoutReturnsPartial(t *testing.T) {
	oldFetch, oldTimeout := urlTagsFetchFn, urlTagsTimeout
	t.Cleanup(func() { urlTagsFetchFn, urlTagsTimeout = oldFetch, oldTimeout })
	urlTagsTimeout = 100 * time.Millisecond
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if rawURL == "https://example.com/" {
			return []byte(`<a href="/cat/a">美女</a>`), "text/html", rawURL, nil
		}
		<-ctx.Done() // 子页卡住直到总超时
		return nil, "", rawURL, ctx.Err()
	}
	out := probeURLTagsDepth("", "https://example.com/", -1)
	if out["timeout"] != true || out["truncated"] != true {
		t.Fatalf("超时应置 timeout+truncated: %+v", out)
	}
	if _, ok := tagURLsOf(out)["https://example.com/cat/a"]; !ok {
		t.Fatalf("超时应返回已提取部分: %+v", out)
	}
	if out["error"] != "" {
		t.Fatalf("子页超时不应记起始页 error: %+v", out)
	}
}

func TestHandleURLTagsDepthParse(t *testing.T) {
	old := probeURLTagsFn
	t.Cleanup(func() { probeURLTagsFn = old })
	var gotDepth int
	probeURLTagsFn = func(proxyStr, rawURL string, depth int) map[string]any {
		gotDepth = depth
		return map[string]any{"url": rawURL, "final_url": rawURL, "image_count": 0,
			"tags": []urlTag{}, "tag_total": 0, "truncated": false, "error": ""}
	}
	call := func(body map[string]any) {
		body["urls"] = []any{"https://example.com/"}
		handleURLTags(httptest.NewRecorder(), body)
	}
	call(map[string]any{"depth": float64(2)})
	if gotDepth != -1 {
		t.Fatalf("旧 depth=2 应映射子链不限深度 -1，实际 %d", gotDepth)
	}
	call(map[string]any{"depth": float64(-1), "crawl_all": true})
	if gotDepth != -1 {
		t.Fatalf("现行子链 depth=-1+crawl_all 应保持子链 -1，实际 %d", gotDepth)
	}
	call(map[string]any{"depth": float64(0)})
	if gotDepth != 0 {
		t.Fatalf("当前页面应传 0，实际 %d", gotDepth)
	}
	call(map[string]any{})
	if gotDepth != 0 {
		t.Fatalf("未传 depth 的旧前端应只抓当前页，实际 %d", gotDepth)
	}
}

func TestProbeURLTagsTree(t *testing.T) {
	pages := map[string]string{
		"https://example.com/":        `<h1>首页</h1><img src="/i/root.jpg"><a href="/cat/1">分类1</a><a href="/cat/2">分类2</a>`,
		"https://example.com/cat/1":   `<a href="/tag/abc">abc</a><a href="/tag/a">a</a><a href="/l2">深链</a>`,
		"https://example.com/cat/2":   `<a href="/tag/bc">bc</a>`,
		"https://example.com/tag/abc": `<a href="/album/101">点我看</a>`,
		"https://example.com/tag/a":   `<a href="/album/102">点我看2</a>`,
		"https://example.com/tag/bc":  `<p>bc</p>`,
		"https://example.com/album/101": `<h1>ABC图集</h1><img src="/i/1.jpg"><img src="/i/2.jpg"><img src="/i/3.jpg">` +
			`<a href="/album/101?p=2">下一页</a>`,
		"https://example.com/album/101?p=2": `<h1>ABC图集</h1><img src="/i/4.jpg"><img src="/i/5.jpg">`,
		"https://example.com/album/102":     `<h1>AB图集</h1><img src="/i/6.jpg">`,
		// 任意深度：分类1→l2→l3→l4→l5→图集（共 6 级）
		"https://example.com/l2":        `<a href="/l3">l3</a>`,
		"https://example.com/l3":        `<a href="/l4">l4</a>`,
		"https://example.com/l4":        `<a href="/l5">l5</a>`,
		"https://example.com/l5":        `<a href="/album/999">深图集链接</a>`,
		"https://example.com/album/999": `<h1>深层图集</h1><img src="/i/9.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		htmlText, ok := pages[rawURL]
		if !ok {
			return []byte("<html></html>"), "text/html", rawURL, nil
		}
		return []byte(htmlText), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://example.com/", -1)
	tree, ok := out["tree"].([]*urlTagNode)
	if !ok || len(tree) != 1 {
		t.Fatalf("应返回单根标签树: %+v", out["tree"])
	}
	root := tree[0]
	if root.Kind != "category" || len(root.Children) != 2 {
		t.Fatalf("根应为分类且 2 个子分类: %+v", root)
	}
	cat1 := root.Children[0]
	if cat1.Name != "分类1" || cat1.Kind != "category" || len(cat1.Children) != 3 {
		t.Fatalf("分类1 节点错误: %+v", cat1)
	}
	abc := cat1.Children[0]
	if abc.Name != "abc" || abc.Kind != "tag" || len(abc.Children) != 1 {
		t.Fatalf("abc 子标签节点错误: %+v", abc)
	}
	album := abc.Children[0]
	// 图集名节点：标题作名、分页图片并入本节点图片数
	if album.Kind != "album" || album.Name != "ABC图集" {
		t.Fatalf("图集名节点识别错误: %+v", album)
	}
	if album.ImageCount != 5 || album.TotalImageCount != 5 {
		t.Fatalf("图集图片数应含分页共 5: %+v", album)
	}
	// 父节点合计含子节点：根=本页1+ABC5+AB1+深层1
	if root.ImageCount != 1 || root.TotalImageCount != 8 {
		t.Fatalf("根图片数/合计错误: own=%d total=%d", root.ImageCount, root.TotalImageCount)
	}
	if cat1.TotalImageCount != 7 {
		t.Fatalf("分类1 合计应为 7: %d", cat1.TotalImageCount)
	}
	// 6 级深链到达图集叶子
	deep := cat1.Children[2]
	for i := 0; i < 3; i++ {
		if len(deep.Children) != 1 {
			t.Fatalf("深链第 %d 级应有 1 个子节点: %+v", i, deep)
		}
		deep = deep.Children[0]
	}
	if len(deep.Children) != 1 || deep.Children[0].Kind != "album" || deep.Children[0].Name != "深层图集" {
		t.Fatalf("6 级深链图集叶子错误: %+v", deep)
	}
	// 平铺 tags 兼容保留
	if len(tagURLsOf(out)) == 0 {
		t.Fatal("平铺 tags 应保留兼容")
	}
}

// 封面链接无锚文本（xsnvshen 形态）：图集节点必须生成，名称取 img alt 或详情页 h1 回填
func TestProbeURLTagsTreeAlbumCoverLink(t *testing.T) {
	pages := map[string]string{
		"https://example.com/album/hd/": `<a href="/album/23861"><img src="/thumb/23861.jpg"></a>` +
			`<a href="/album/23862"><img src="/thumb/23862.jpg" alt="王雨纯写真图集"></a>` +
			`<a href="/album/wang-yuchun/"><img src="/thumb/w.jpg"></a>`,
		"https://example.com/album/23861":        `<html><head><title>王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出_秀色女神</title></head><body><h1>王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出</h1><img src="/i/1.jpg"></body></html>`,
		"https://example.com/album/23862":        `<h1>另一套图集</h1><img src="/i/2.jpg">`,
		"https://example.com/album/wang-yuchun/": `<h1>Slug图集名</h1><img src="/i/3.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		htmlText, ok := pages[rawURL]
		if !ok {
			return []byte("<html></html>"), "text/html", rawURL, nil
		}
		return []byte(htmlText), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://example.com/album/hd/", -1)
	tree, ok := out["tree"].([]*urlTagNode)
	if !ok || len(tree) != 1 || len(tree[0].Children) != 3 {
		t.Fatalf("应有 3 个图集子节点: %+v", out["tree"])
	}
	byURL := map[string]*urlTagNode{}
	for _, c := range tree[0].Children {
		byURL[c.URL] = c
	}
	a := byURL["https://example.com/album/23861"]
	if a == nil || a.Kind != "album" || !strings.Contains(a.Name, "王雨纯") {
		t.Fatalf("封面无锚文本图集应按 h1 显示图集名: %+v", a)
	}
	b := byURL["https://example.com/album/23862"]
	if b == nil || b.Kind != "album" || b.Name != "另一套图集" {
		t.Fatalf("img alt 图集抓到后应以 h1 为准: %+v", b)
	}
	s := byURL["https://example.com/album/wang-yuchun/"]
	if s == nil {
		s = byURL["https://example.com/album/wang-yuchun"]
	}
	if s == nil || s.Kind != "album" || s.Name != "Slug图集名" {
		t.Fatalf("slug 图集应识别为图集名节点: %+v", s)
	}
}

// xsnvshen 形态：首页直链 A 级、B 级、图集、文章页（真实站点导航/页脚全是深层直链）。
// 树必须按路径层级重挂：根下只有 A 级，B 在 A 下，图集在 B 下带名带数量，
// 不能因首次发现父级是首页就全部平铺在根下。
func TestProbeURLTagsTreeXsnvshenShape(t *testing.T) {
	pages := map[string]string{
		"https://example.com/": `<h1>秀色女神</h1>` +
			`<a href="/album/">高清套图</a><a href="/girl/">美女大全</a>` +
			`<a href="/album/t108/">岛国美女</a><a href="/album/hd/">高清图集</a>` +
			`<a href="/girl/t79/">内地女神</a><a href="/news/">资讯</a>` +
			`<a href="/news/51441">某篇文章</a>` +
			`<a href="/album/23861"><img src="/thumb/23861.jpg" alt="王雨纯写真"></a>` +
			`<a href="/girl/18310"><img src="/thumb/g.jpg" alt="模特甲"></a>`,
		"https://example.com/album/":      `<a href="/album/t108/">岛国美女</a><a href="/album/hd/">高清图集</a>`,
		"https://example.com/girl/":       `<a href="/girl/t79/">内地女神</a>`,
		"https://example.com/album/t108/": `<a href="/album/23861"><img src="/thumb/23861.jpg"></a><a href="/album/23862"><img src="/thumb/23862.jpg" alt="图集乙"></a>`,
		"https://example.com/album/hd/":   `<a href="/album/23863"><img src="/thumb/23863.jpg" alt="图集丙"></a>`,
		"https://example.com/girl/t79/":   `<a href="/girl/18310"><img src="/thumb/g.jpg"></a>`,
		"https://example.com/news/":       `<a href="/news/51441">某篇文章</a>`,
		"https://example.com/news/51441":  `<h1>某篇文章</h1><img src="/i/n.jpg">`,
		"https://example.com/album/23861": `<h1>王雨纯- 高清写真图</h1><img src="/i/1.jpg"><img src="/i/2.jpg">` +
			`<a href="/album/23861?p=2">下一页</a><a href="/album/t108/">岛国美女</a>`,
		"https://example.com/album/23861?p=2": `<h1>王雨纯- 高清写真图</h1><img src="/i/3.jpg">`,
		"https://example.com/album/23862":     `<h1>图集乙全集</h1><img src="/i/4.jpg">`,
		"https://example.com/album/23863":     `<h1>图集丙全集</h1><img src="/i/5.jpg"><img src="/i/6.jpg">`,
		"https://example.com/girl/18310":      `<h1>模特甲</h1><img src="/i/g1.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		htmlText, ok := pages[rawURL]
		if !ok {
			return []byte("<html></html>"), "text/html", rawURL, nil
		}
		return []byte(htmlText), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://example.com/", -1)
	tree, ok := out["tree"].([]*urlTagNode)
	if !ok || len(tree) != 1 {
		t.Fatalf("应返回单根标签树: %+v", out["tree"])
	}
	root := tree[0]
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
	// Lang 层级：1 级=顶导航（女神图集/美女大全/岛国美女/高清套图/资讯），
	// 首页链到的分类都是 1 级，首页推荐图集不挂 1 级
	for _, c := range root.Children {
		if c.Kind == "album" {
			t.Fatalf("1 级不应有首页推荐图集 %s (%s)", c.URL, c.Name)
		}
		switch c.URL {
		case "https://example.com/album/", "https://example.com/girl/", "https://example.com/news/",
			"https://example.com/album/t108/", "https://example.com/album/hd/", "https://example.com/girl/t79/":
		default:
			t.Fatalf("根下应只有顶导航 1 级，混入 %s (%s)", c.URL, c.Name)
		}
	}
	if len(root.Children) != 6 {
		t.Fatalf("根下应有 6 个顶导航 1 级，实际 %d: %+v", len(root.Children), root.Children)
	}
	if root.Name != "本站首页" {
		t.Fatalf("根应为顶导航项本站首页，实际 %s", root.Name)
	}
	// 岛国美女是顶导航 1 级，不挂女神图集下
	if p := parentOf["https://example.com/album/t108/"]; p != root {
		t.Fatalf("/album/t108/ 应为 1 级挂根下，实际父级 %+v", p)
	}
	if p := parentOf["https://example.com/girl/t79/"]; p != root {
		t.Fatalf("/girl/t79/ 首页链到应为 1 级，实际父级 %+v", p)
	}
	// 图集挂 B 级下（首页直链不抢父级），带图集名和图片数量（含分页）
	alb := byURL["https://example.com/album/23861"]
	if alb == nil || alb.Kind != "album" {
		t.Fatalf("图集节点缺失: %+v", alb)
	}
	if p := parentOf[alb.URL]; p == nil || p.URL != "https://example.com/album/t108/" {
		t.Fatalf("图集应挂 B 级 /album/t108/ 下，实际父级 %+v", p)
	}
	if !strings.Contains(alb.Name, "王雨纯") || alb.ImageCount != 3 {
		t.Fatalf("图集应带名带数量（3 张含分页）: %+v", alb)
	}
	if p := parentOf["https://example.com/album/23863"]; p == nil || p.URL != "https://example.com/album/hd/" {
		t.Fatalf("图集丙应挂 /album/hd/ 下，实际父级 %+v", p)
	}
	if p := parentOf["https://example.com/girl/18310"]; p == nil || p.URL != "https://example.com/girl/t79/" {
		t.Fatalf("模特页应挂 /girl/t79/ 下，实际父级 %+v", p)
	}
	// 文章页是分类子链接，进标签树挂资讯分类下（Lang 截图：美女图片子链接没拉到）
	art := byURL["https://example.com/news/51441"]
	if art == nil || art.Kind != "album" {
		t.Fatalf("文章页 /news/51441 应进标签树作图集节点: %+v", art)
	}
	if p := parentOf[art.URL]; p == nil || p.URL != "https://example.com/news/" {
		t.Fatalf("文章应挂 /news/ 下，实际父级 %+v", p)
	}
	// kind 按 Lang 层级：顶导航 1 级均为 category
	if byURL["https://example.com/album/"].Kind != "category" ||
		byURL["https://example.com/album/t108/"].Kind != "category" {
		t.Fatalf("kind 应按层级: A=%s B=%s",
			byURL["https://example.com/album/"].Kind, byURL["https://example.com/album/t108/"].Kind)
	}
}

// 线上实测形态：详情页 h1 是站名 logo、title 是「图集名_站名」，
// 页面含推荐封面缩略图；个别图集重定向回首页。
// 图集名必须取各自 title 去后缀，数量只数本图集图片（含分页、跨页去重），
// 不能全变站名+根节点图片数。
func TestProbeURLTagsAlbumNameCountNotSite(t *testing.T) {
	home := `<html><head><title>性感美女图片_宅男女神写真</title></head><body>` +
		`<h1>性感美女图片_宅男女神写真</h1><a href="/album/t1/">爱蜜社</a>` +
		`<img src="/h/1.jpg"><img src="/h/2.jpg"><img src="/h/3.jpg"><img src="/h/4.jpg"></body></html>`
	pages := map[string]string{
		"https://example.com/": home,
		"https://example.com/album/t1/": `<a href="/album/101"><img src="/thumb_205x308/101.jpg" alt="图集甲"></a>` +
			`<a href="/album/102"><img src="/thumb_205x308/102.jpg" alt="图集乙"></a>` +
			`<a href="/album/103"><img src="/thumb_205x308/103.jpg" alt="图集丙"></a>`,
		"https://example.com/album/101": `<html><head><title>图集甲全集_宅男女神写真</title></head><body>` +
			`<h1>性感美女图片_宅男女神写真</h1><img src="/album/1/101/000.jpg"><img src="/album/1/101/001.jpg">` +
			`<img src="/thumb_205x308/201.jpg"><img src="/thumb_205x308/202.jpg">` +
			`<a href="/album/101?p=2">下一页</a></body></html>`,
		"https://example.com/album/101?p=2": `<html><head><title>图集甲全集_宅男女神写真</title></head><body>` +
			`<h1>性感美女图片_宅男女神写真</h1><img src="/album/1/101/002.jpg"><img src="/album/1/101/000.jpg"></body></html>`,
		"https://example.com/album/102": `<html><head><title>图集乙全集_宅男女神写真</title></head><body>` +
			`<h1>图集乙全集</h1><img src="/album/1/102/000.jpg"><img src="/album/1/102/001.jpg"><img src="/album/1/102/002.jpg"></body></html>`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if rawURL == "https://example.com/album/103" {
			return []byte(home), "text/html", "https://example.com/", nil // 重定向回首页
		}
		htmlText, ok := pages[rawURL]
		if !ok {
			return []byte("<html></html>"), "text/html", rawURL, nil
		}
		return []byte(htmlText), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://example.com/", -1)
	tree := out["tree"].([]*urlTagNode)
	byURL := map[string]*urlTagNode{}
	var walk func(n *urlTagNode)
	walk = func(n *urlTagNode) {
		byURL[n.URL] = n
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(tree[0])
	a := byURL["https://example.com/album/101"]
	if a == nil || a.Name != "图集甲全集" || a.ImageCount != 3 {
		t.Fatalf("图集甲应取 title 图集名、数量 3（含分页去重、不含缩略图）: %+v", a)
	}
	b := byURL["https://example.com/album/102"]
	if b == nil || b.Name != "图集乙全集" || b.ImageCount != 3 {
		t.Fatalf("图集乙应取 h1 图集名、数量 3: %+v", b)
	}
	c := byURL["https://example.com/album/103"]
	if c == nil || c.Name != "图集丙" || c.ImageCount != -1 {
		t.Fatalf("重定向回首页的图集应保留 alt 名、数量未知，不能回填站名/根数量: %+v", c)
	}
}

// 线上实测形态：每页同一套模板图（导航图+推荐封面），图集数量不能全同。
// 图集数量=详情页+分页自有图；推荐封面（缩略图/包链接的非缩略图）、
// 导航模板图、非分页挂载页（about）的图都不计入；分类页封面不计入本级。
func TestProbeURLTagsAlbumCountsDiffer(t *testing.T) {
	chrome := `<img class="navhot" src="/images/navhot.png"><img src="/images/logo.png">`
	recommend := `<a href="/album/201"><img src="/thumb_205x308/201/cover.jpg"></a>` +
		`<a href="/album/202"><img src="/album/9/202/cover.jpg"></a>`
	pages := map[string]string{
		"https://example.com/": chrome + `<a href="/album/t1/">爱蜜社</a>`,
		"https://example.com/album/t1/": chrome +
			`<a href="/album/101"><img src="/thumb_205x308/101/cover.jpg" alt="图集甲"></a>` +
			`<a href="/album/102"><img src="/thumb_205x308/102/cover.jpg" alt="图集乙"></a>` +
			`<a href="/album/103"><img src="/thumb_205x308/103/cover.jpg" alt="图集丙"></a>`,
		"https://example.com/album/101": chrome + `<h1>图集甲</h1>` +
			`<img src="/album/1/101/000.jpg"><img src="/album/1/101/001.jpg">` + recommend +
			`<a href="/album/101?p=2">下一页</a><a href="/about/1">关于</a>`,
		"https://example.com/album/101?p=2": chrome + `<h1>图集甲</h1><img src="/album/1/101/002.jpg">` + recommend,
		"https://example.com/album/102": chrome + `<h1>图集乙</h1>` +
			`<img src="/album/1/102/000.jpg"><img src="/album/1/102/001.jpg">` +
			`<img src="/album/1/102/002.jpg"><img src="/album/1/102/003.jpg">` +
			`<img src="/album/1/102/004.jpg">` + recommend,
		"https://example.com/album/103": chrome + `<h1>图集丙</h1><img src="/album/1/103/000.jpg">` + recommend,
		"https://example.com/about/1":   chrome + `<img src="/i/about1.jpg"><img src="/i/about2.jpg">`,
	}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		htmlText, ok := pages[rawURL]
		if !ok {
			return []byte("<html></html>"), "text/html", rawURL, nil
		}
		return []byte(htmlText), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://example.com/", -1)
	tree := out["tree"].([]*urlTagNode)
	byURL := map[string]*urlTagNode{}
	var walk func(n *urlTagNode)
	walk = func(n *urlTagNode) {
		byURL[n.URL] = n
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(tree[0])
	want := map[string]int{
		"https://example.com/album/101": 3, // 2+分页1，模板/推荐/about 不计
		"https://example.com/album/102": 5,
		"https://example.com/album/103": 1,
	}
	for u, n := range want {
		if node := byURL[u]; node == nil || node.ImageCount != n {
			t.Fatalf("%s 数量应为 %d: %+v", u, n, node)
		}
	}
	if cat := byURL["https://example.com/album/t1/"]; cat == nil || cat.ImageCount != 0 {
		t.Fatalf("分类页封面/模板图不应计入本级数量: %+v", cat)
	}
	if root := tree[0]; root.ImageCount != 0 {
		t.Fatalf("首页模板图不应计入根数量: %+v", root)
	}
}

// 提取不限：总超时默认 0（不限），标签数超过旧上限 1000 不截断。
func TestProbeURLTagsUnlimited(t *testing.T) {
	if urlTagsTimeout != 0 {
		t.Fatalf("提取总超时应默认不限(0)，实际 %v", urlTagsTimeout)
	}
	var sb strings.Builder
	for i := 0; i < 1200; i++ {
		sb.WriteString(`<a href="/album/` + strings.Repeat("x", 0) + itoa(i) + `">图集` + itoa(i) + `</a>`)
	}
	pages := map[string]string{"https://example.com/": sb.String()}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if htmlText, ok := pages[rawURL]; ok {
			return []byte(htmlText), "text/html", rawURL, nil
		}
		return []byte("<html><h1>图集</h1></html>"), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://example.com/", 0)
	tags := out["tags"].([]urlTag)
	if len(tags) != 1200 || out["truncated"] != false {
		t.Fatalf("1200 个标签不应截断: len=%d truncated=%v", len(tags), out["truncated"])
	}
}

// 线上实测形态：图集在标签页被发现，名称/锚文本自带张数；
// 数量应优先取名称张数（65张/57张/[70P]），
// 不能显示图0/图1；名称无张数且详情自有图为 0 时数量未知（-1，前端不显示）。
func TestProbeURLTagsAlbumDeclaredCountSublink(t *testing.T) {
	pages := map[string]string{
		"https://example.com/":       `<h1>秀色女神</h1><a href="/album/">高清套图</a>`,
		"https://example.com/album/": `<a href="/album/t1/">爱蜜社</a>`,
		"https://example.com/album/t1/": `<a href="/album/101"><img src="/thumb_205x308/101.jpg" alt="[秀人XIUREN] NO.10986 小童 65张"></a>` +
			`<a href="/album/102">[秀人XIUREN] NO.11027 袁圆 共57张</a>` +
			`<a href="/album/103" title="[秀人XIUREN] NO.11045 陆萱雅 [70P]"><img src="/thumb_205x308/103.jpg" alt="[秀人XIUREN] NO.11045 陆萱雅"></a>` +
			`<a href="/album/104">[秀人XIUREN] NO.11110 小童</a>`,
		// 详情页只有封面/模板图，自有图为 0/1，名称张数仍优先
		"https://example.com/album/101": `<h1>[秀人XIUREN] NO.10986 小童</h1><img src="/thumb_205x308/x.jpg">`,
		"https://example.com/album/102": `<h1>[秀人XIUREN] NO.11027 袁圆</h1><img src="/i/only.jpg">`,
		"https://example.com/album/103": `<h1>[秀人XIUREN] NO.11045 陆萱雅</h1>`,
		"https://example.com/album/104": `<h1>[秀人XIUREN] NO.11110 小童</h1>`,
	}
	fetched := map[string]bool{}
	old := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = old })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		fetched[rawURL] = true
		htmlText, ok := pages[rawURL]
		if !ok {
			return []byte("<html></html>"), "text/html", rawURL, nil
		}
		return []byte(htmlText), "text/html", rawURL, nil
	}
	out := probeURLTagsDepth("", "https://example.com/", 2)
	tree := out["tree"].([]*urlTagNode)
	byURL := map[string]*urlTagNode{}
	var walk func(n *urlTagNode)
	walk = func(n *urlTagNode) {
		byURL[n.URL] = n
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(tree[0])
	want := map[string]int{
		"https://example.com/album/101": 65,
		"https://example.com/album/102": 57,
		"https://example.com/album/103": 70,
		"https://example.com/album/104": -1, // 无张数、详情自有图 0：未知不显示 0
	}
	for u, n := range want {
		node := byURL[u]
		if node == nil || node.Kind != "album" || node.ImageCount != n {
			t.Fatalf("%s 图集数量应为 %d（名称张数优先）: %+v", u, n, node)
		}
		if !fetched[u] {
			t.Fatalf("旧 depth=2 映射子链不限深度应抓到图集详情页 %s", u)
		}
	}
	// 详情页抓到但自有图计数为 0/1（图片被排除）时，名称张数仍优先；
	// 无名称张数且自有图为 0 时未知，不显示图0。
	out = probeURLTagsDepth("", "https://example.com/", -1)
	byURL = map[string]*urlTagNode{}
	walk(out["tree"].([]*urlTagNode)[0])
	for u, n := range want {
		if node := byURL[u]; node == nil || node.ImageCount != n {
			t.Fatalf("详情已抓 %s 数量应为 %d（名称张数优先于实际计数 0/1）: %+v", u, n, node)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
