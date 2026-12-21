package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 同站多网址共享已采页面集：3 个标签网址指向同一详情页，
// 详情页只抓一次、图片只发现一次、归先采到的网址标签目录。
func TestSharedVisitedSameHostMultiURLs(t *testing.T) {
	pages := map[string]string{
		"https://example.com/album/t1":    `<html><body><img src="/img/cover1.jpg"><a href="/album/58672">图集</a><a href="/album/t2">标签二</a></body></html>`,
		"https://example.com/album/t2":    `<html><body><img src="/img/cover2.jpg"><a href="/album/58672">图集</a></body></html>`,
		"https://example.com/album/t3":    `<html><body><a href="/album/58672">图集</a><a href="/album/t1">标签一</a></body></html>`,
		"https://example.com/album/58672": `<html><body><img src="/img/a.jpg"><img src="/img/b.jpg"></body></html>`,
	}
	var mu sync.Mutex
	fetches := map[string]int{}
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		mu.Lock()
		fetches[rawURL]++
		mu.Unlock()
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
	shared := newSharedVisitedPages()
	var logs []string
	log := func(m string) { logs = append(logs, m) }
	var all []imgItem
	for i, tag := range []string{"标签一", "标签二", "标签三"} {
		sub := "example.com/" + tag
		start := fmt.Sprintf("https://example.com/album/t%d", i+1)
		all = append(all, collectFromURLFetchFoundShared(start, 999, 0, log, nil, &sub, fetchFn, nil, shared)...)
	}
	for u, n := range fetches {
		if n != 1 {
			t.Fatalf("页面 %s 应只抓一次，实际 %d 次（全部 %v）", u, n, fetches)
		}
	}
	if len(fetches) != 4 {
		t.Fatalf("应只抓 4 个页面，实际 %v", fetches)
	}
	counts := map[string]int{}
	subs := map[string]string{}
	for _, it := range all {
		counts[it.URL]++
		subs[it.URL] = it.Sub
	}
	for _, u := range []string{
		"https://example.com/img/cover1.jpg", "https://example.com/img/cover2.jpg",
		"https://example.com/img/a.jpg", "https://example.com/img/b.jpg",
	} {
		if counts[u] != 1 {
			t.Fatalf("图片 %s 应只发现一次，实际 %d 次（全部 %v）", u, counts[u], counts)
		}
	}
	if subs["https://example.com/img/a.jpg"] != "example.com/标签一" {
		t.Fatalf("详情页图片应归先采到的网址目录，实际 %q", subs["https://example.com/img/a.jpg"])
	}
	if !strings.Contains(strings.Join(logs, "\n"), "同站共享去重跳过") {
		t.Fatalf("日志应报同站共享去重跳过数: %s", strings.Join(logs, "\n"))
	}
}

// 并发多网址（线上 8 并发）共享认领线程安全：同一页面仍只抓一次。
func TestSharedVisitedConcurrent(t *testing.T) {
	pages := map[string]string{
		"https://example.com/album/t1":    `<html><body><a href="/album/58672">图集</a><a href="/album/t2">二</a><a href="/album/t3">三</a></body></html>`,
		"https://example.com/album/t2":    `<html><body><a href="/album/58672">图集</a><a href="/album/t1">一</a></body></html>`,
		"https://example.com/album/t3":    `<html><body><a href="/album/58672">图集</a><a href="/album/t1">一</a></body></html>`,
		"https://example.com/album/58672": `<html><body><img src="/img/a.jpg"></body></html>`,
	}
	var mu sync.Mutex
	fetches := map[string]int{}
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		time.Sleep(5 * time.Millisecond) // 拉长抓取窗口，逼出并发认领竞争
		mu.Lock()
		fetches[rawURL]++
		mu.Unlock()
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
	shared := newSharedVisitedPages()
	log := func(m string) {}
	var wg sync.WaitGroup
	var itemMu sync.Mutex
	detailImgs := 0
	for i := 1; i <= 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sub := fmt.Sprintf("example.com/标签%d", i)
			items := collectFromURLFetchFoundShared(fmt.Sprintf("https://example.com/album/t%d", i),
				999, 0, log, nil, &sub, fetchFn, nil, shared)
			itemMu.Lock()
			for _, it := range items {
				if it.URL == "https://example.com/img/a.jpg" {
					detailImgs++
				}
			}
			itemMu.Unlock()
		}(i)
	}
	wg.Wait()
	for u, n := range fetches {
		if n != 1 {
			t.Fatalf("并发下页面 %s 应只抓一次，实际 %d 次（全部 %v）", u, n, fetches)
		}
	}
	if detailImgs != 1 {
		t.Fatalf("详情页图片应只发现一次，实际 %d 次", detailImgs)
	}
}

// 不同域名互不影响：同路径页面各抓各的。
func TestSharedVisitedDifferentHosts(t *testing.T) {
	pages := map[string]string{
		"https://example.com/album/t1":    `<html><body><a href="/album/58672">图集</a></body></html>`,
		"https://example.com/album/58672": `<html><body><img src="/img/a.jpg"></body></html>`,
		"https://other.com/album/t1":      `<html><body><a href="/album/58672">图集</a></body></html>`,
		"https://other.com/album/58672":   `<html><body><img src="/img/a.jpg"></body></html>`,
	}
	fetches := map[string]int{}
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		fetches[rawURL]++
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
	shared := newSharedVisitedPages()
	log := func(m string) {}
	var all []imgItem
	for _, start := range []string{"https://example.com/album/t1", "https://other.com/album/t1"} {
		all = append(all, collectFromURLFetchFoundShared(start, 999, 0, log, nil, nil, fetchFn, nil, shared)...)
	}
	if len(fetches) != 4 {
		t.Fatalf("两域名 4 个页面都应抓，实际 %v", fetches)
	}
	if len(all) != 2 {
		t.Fatalf("两域名详情图都应发现，实际 %+v", all)
	}
}

// 深度受限：页面先被深层路径认领（子链未展开），后作为浅层起点遇到时
// 用保留的子链接展开，不重抓也不丢子链。
func TestSharedVisitedShallowExpand(t *testing.T) {
	pages := map[string]string{
		"https://example.com/a":           `<html><body><a href="/b">B</a></body></html>`,
		"https://example.com/b":           `<html><body><img src="/img/b.jpg"><a href="/album/58672">图集</a></body></html>`,
		"https://example.com/album/58672": `<html><body><img src="/img/a.jpg"></body></html>`,
	}
	fetches := map[string]int{}
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		fetches[rawURL]++
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
	shared := newSharedVisitedPages()
	log := func(m string) {}
	// 子链1：a(0) -> b(1，边界，详情页不展开)
	first := collectFromURLFetchFoundShared("https://example.com/a", 1, 0, log, nil, nil, fetchFn, nil, shared)
	for _, it := range first {
		if it.URL == "https://example.com/img/a.jpg" {
			t.Fatalf("深度1首采不应展开到详情页: %+v", first)
		}
	}
	// b 作为起点（层级0）再采：b 不重抓，但其子链应展开到详情页
	second := collectFromURLFetchFoundShared("https://example.com/b", 1, 0, log, nil, nil, fetchFn, nil, shared)
	found := false
	for _, it := range second {
		if it.URL == "https://example.com/img/a.jpg" {
			found = true
		}
	}
	if !found {
		t.Fatalf("浅层展开应发现详情页图片，实际 %+v", second)
	}
	if fetches["https://example.com/b"] != 1 || fetches["https://example.com/album/58672"] != 1 {
		t.Fatalf("b 与详情页各只抓一次，实际 %v", fetches)
	}
}

// 所有页面 depth=-1：子链的子链无限递归到叶子页（超过旧 999 层封顶），
// 环链接靠同站去重不死循环。
func TestCrawlAllInfiniteRecursionToLeaf(t *testing.T) {
	const n = 1100
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		var idx int
		if _, err := fmt.Sscanf(rawURL, "https://example.com/chain/%d", &idx); err != nil {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		body := fmt.Sprintf(`<html><body><img src="/img/%d.jpg"><a href="/chain/0">回环</a>`, idx)
		if idx+1 < n {
			body += fmt.Sprintf(`<a href="/chain/%d">下一层</a>`, idx+1)
		}
		return []byte(body + "</body></html>"), "text/html", rawURL, nil
	}
	items := collectFromURLFetchFound("https://example.com/chain/0", -1, 0,
		func(m string) {}, nil, nil, fetchFn, nil)
	if len(items) != n {
		t.Fatalf("无限递归应采到叶子页共 %d 张，实际 %d 张", n, len(items))
	}
}

// 端到端：所有页面（depth=-1/crawl_all）选中标签网址，子链接详情页
// 整套图必须采到；自适应 API 有结果也不能短路子链接；同站详情页只抓一次。
func TestCrawlAllTagURLsCollectSublinks(t *testing.T) {
	dir := t.TempDir()
	oldCfg, oldPath, oldFetch := cfg, configPath, taskFetchFn
	cfgMu.Lock()
	cfg = loadDefaultsFull()
	cfg.SaveDir = dir
	cfg.Concurrency = 4
	cfg.Dedupe = false
	configPath = filepath.Join(dir, "config.json")
	cfgMu.Unlock()
	tasksMu.Lock()
	oldTasks := tasks
	tasks = nil
	tasksMu.Unlock()
	defer func() {
		time.Sleep(150 * time.Millisecond)
		if oldCfg == nil {
			oldCfg = loadDefaultsFull()
		}
		cfgMu.Lock()
		cfg, configPath = oldCfg, oldPath
		cfgMu.Unlock()
		taskFetchFn = oldFetch
		tasksMu.Lock()
		tasks = oldTasks
		tasksMu.Unlock()
	}()

	pages := map[string]string{
		"https://example.com/girl/t16":    `<html><body><img src="/img/cover.jpg"><a href="/album/58672">图集</a></body></html>`,
		"https://example.com/girl/t13":    `<html><body><a href="/album/58672">图集</a><a href="/girl/t16">标签</a></body></html>`,
		"https://example.com/album/t169":  `<html><body><a href="/album/58672">图集</a></body></html>`,
		"https://example.com/album/58672": `<html><body><img src="/img/a.jpg"><img src="/img/b.jpg"></body></html>`,
	}
	var mu sync.Mutex
	fetches := map[string]int{}
	jpeg := func(b byte) []byte { return []byte{0xFF, 0xD8, 0xFF, b, b, b, 0xFF, 0xD9} }
	taskFetchFn = func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		mu.Lock()
		fetches[rawURL]++
		mu.Unlock()
		if strings.HasPrefix(rawURL, "https://example.com/post.json") {
			// 自适应 API 有结果：旧逻辑会短路子链接采集
			return []byte(`[{"file_url":"https://example.com/img/api.jpg"}]`), "application/json", rawURL, nil
		}
		if strings.HasSuffix(rawURL, ".jpg") {
			sum := 0
			for _, c := range rawURL {
				sum += int(c)
			}
			return jpeg(byte(sum)), "image/jpeg", rawURL, nil
		}
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}

	opts, _, errStr := buildCrawlOpts(map[string]any{
		"urls":          []any{"https://example.com/girl/t16", "https://example.com/girl/t13", "https://example.com/album/t169"},
		"selected_tags": []any{"标签甲", "标签乙", "标签丙"},
		"depth":         float64(-1),
		"crawl_all":     true,
		"url_parallel":  true,
	})
	if errStr != "" {
		t.Fatal(errStr)
	}
	if opts.Depth != -1 || !opts.CrawlAll {
		t.Fatalf("所有页面 depth 应为 -1 且 crawl_all=true，实际 depth=%d crawlAll=%v", opts.Depth, opts.CrawlAll)
	}
	task := newTask("xsnvshen-tags")
	runCrawlTask(task, opts)
	task.mu.Lock()
	defer task.mu.Unlock()
	// cover + api + 详情 a/b = 4 张，全部下载成功
	if task.total != 4 || task.ok != 4 {
		t.Fatalf("标签网址子链接详情图应采到：total=%d ok=%d logs=%v", task.total, task.ok, task.logs)
	}
	mu.Lock()
	defer mu.Unlock()
	if fetches["https://example.com/album/58672"] != 1 {
		t.Fatalf("同站详情页应只抓一次，实际 %d 次（全部 %v）", fetches["https://example.com/album/58672"], fetches)
	}
}
