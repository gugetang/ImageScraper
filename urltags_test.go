package main

import (
	"fmt"
	"strings"
	"testing"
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
	// 导航/外站/图片/当前页/页码应被过滤
	for _, bad := range []string{
		"https://example.com/", "https://example.com/login", "https://example.com/register",
		"https://example.com/page/2", "https://example.com/page/3",
		"https://other.com/photo", "https://example.com/img/1.jpg",
		"https://example.com/gallery", "https://example.com/about", "https://example.com/next",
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
	if len(tags) != 6 {
		t.Fatalf("标签数应为 6，实际 %d: %+v", len(tags), tags)
	}
}

func TestExtractURLTagsTruncate(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&sb, `<a href="/t/%d">标签%d</a>`, i, i)
	}
	tags, total, truncated := extractURLTags(sb.String(), "https://example.com/")
	if !truncated || len(tags) != urlTagsMaxTags || total != 1200 {
		t.Fatalf("应返回%d个且总数1200，实际 %d total=%d truncated=%v", urlTagsMaxTags, len(tags), total, truncated)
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
