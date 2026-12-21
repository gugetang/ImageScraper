package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// 整站采集：首页链接里图集详情页排在大量标签/新闻页之后，
// 页面上限很小时也应优先采详情页拿到整套图；截断必须明示剩余未采数。
func TestCrawlAllDetailPagesFirstAndTruncationLogged(t *testing.T) {
	var home strings.Builder
	home.WriteString("<html><body>")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&home, `<a href="/album/t%d">标签</a>`, 100+i)
	}
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&home, `<a href="/news/%d">新闻</a>`, 51000+i)
	}
	// 详情页链接在最后（xsnvshen 首页结构）
	home.WriteString(`<a href="/album/58672">图集</a><a href="/girl/17204">模特</a>`)
	home.WriteString("</body></html>")

	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		switch {
		case rawURL == "https://example.com/":
			return []byte(home.String()), "text/html", rawURL, nil
		case rawURL == "https://example.com/album/58672":
			return []byte(`<html><body><img src="//img.example.com/album/0/58672/000.jpg"><img src="//img.example.com/album/0/58672/001.jpg"></body></html>`), "text/html", rawURL, nil
		case rawURL == "https://example.com/girl/17204":
			return []byte(`<html><body><img src="/img/girl.jpg"></body></html>`), "text/html", rawURL, nil
		default:
			return []byte(`<html><body><img src="/img/cover.jpg"></body></html>`), "text/html", rawURL, nil
		}
	}
	var logs []string
	log := func(m string) { logs = append(logs, m) }
	// 上限 10 页：旧 BFS 只采到前 10 个标签页，详情页排不到
	items := collectFromURLFetchFound("https://example.com/", 999, 10, log, nil, nil, fetchFn, nil)
	urls := map[string]bool{}
	for _, it := range items {
		urls[it.URL] = true
	}
	if !urls["https://img.example.com/album/0/58672/000.jpg"] || !urls["https://img.example.com/album/0/58672/001.jpg"] {
		t.Fatalf("详情页整套图应被优先发现，实际 %v", urls)
	}
	if !urls["https://example.com/img/girl.jpg"] {
		t.Fatalf("模特详情页图片应被发现，实际 %v", urls)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "已达页面上限 10 页") || !strings.Contains(joined, "还剩") || !strings.Contains(joined, "未采") {
		t.Fatalf("截断必须明示剩余未采数，日志: %s", joined)
	}
}

// 未达上限时完成日志带已采页面数；所有后缀链接（标签/新闻/详情）都采。
func TestCrawlAllCompleteLogAndAllSuffixLinks(t *testing.T) {
	pages := map[string]string{
		"https://example.com/":            `<html><body><a href="/album/t169">标签</a><a href="/news/51422">新闻</a><a href="/album/58672">图集</a></body></html>`,
		"https://example.com/album/t169":  `<html><body><img src="/img/tag.jpg"></body></html>`,
		"https://example.com/news/51422":  `<html><body><img src="/img/news.jpg"></body></html>`,
		"https://example.com/album/58672": `<html><body><img src="/img/album.jpg"></body></html>`,
	}
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
	var logs []string
	items := collectFromURLFetchFound("https://example.com/", 999, 10000,
		func(m string) { logs = append(logs, m) }, nil, nil, fetchFn, nil)
	if len(items) != 3 {
		t.Fatalf("所有后缀链接都应采到，实际 %d 张: %+v", len(items), items)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "已采 4 页") {
		t.Fatalf("完成日志应带已采页面数: %s", joined)
	}
	if strings.Contains(joined, "已达页面上限") {
		t.Fatalf("未达上限不应报截断: %s", joined)
	}
}

func TestLinkPriority(t *testing.T) {
	cases := map[string]int{
		"https://www.xsnvshen.com/album/58672": 0,
		"https://www.xsnvshen.com/girl/17204":  0,
		"https://www.xsnvshen.com/album/t169":  1,
		"https://www.xsnvshen.com/album/?p=2":  1,
		"https://www.xsnvshen.com/album/":      1,
		"https://www.xsnvshen.com/news/51422":  2,
		"https://www.xsnvshen.com/about/1":     2,
	}
	for u, want := range cases {
		if got := linkPriority(u); got != want {
			t.Errorf("linkPriority(%s)=%d want %d", u, got, want)
		}
	}
}

// maxPages=0 页数不限（全部模式不兜底）：超过 50 页仍继续采完，不报截断。
func TestCrawlAllMaxPagesZeroUnlimited(t *testing.T) {
	const n = 120
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		var idx int
		if rawURL == "https://example.com/" {
			idx = 0
		} else if _, err := fmt.Sscanf(rawURL, "https://example.com/album/%d", &idx); err != nil {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		body := fmt.Sprintf(`<html><body><img src="/img/%d.jpg">`, idx)
		if idx+1 < n {
			body += fmt.Sprintf(`<a href="/album/%d">下一套</a>`, idx+1)
		}
		return []byte(body + "</body></html>"), "text/html", rawURL, nil
	}
	var logs []string
	items := collectFromURLFetchFound("https://example.com/", 999, 0,
		func(m string) { logs = append(logs, m) }, nil, nil, fetchFn, nil)
	if len(items) != n {
		t.Fatalf("页数不限应采完 %d 页图片，实际 %d 张", n, len(items))
	}
	joined := strings.Join(logs, "\n")
	if strings.Contains(joined, "已达页面上限") {
		t.Fatalf("不限页数不应报截断: %s", joined)
	}
	if !strings.Contains(joined, fmt.Sprintf("已采 %d 页", n)) {
		t.Fatalf("完成日志应带已采页面数: %s", joined)
	}
}
