package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 逐页发现实时计入 collectFound，采完合并不双计，日志口径=去重后新图数
func TestCollectFoundGrowsPerPage(t *testing.T) {
	task := newTask("t")
	task.lastCheckpoint = time.Now() // 节流内不落盘，避免测试写文件
	var snapshots []int
	pages := map[string]string{
		"https://example.com/root":  `<html><body><img src="/img/a.jpg"><img src="/img/b.jpg"><a href="/child">子页</a></body></html>`,
		"https://example.com/child": `<html><body><img src="/img/b.jpg"><img src="/img/c.jpg"></body></html>`,
	}
	fetchFn := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		task.mu.Lock()
		snapshots = append(snapshots, task.collectFound)
		task.mu.Unlock()
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
	var logs []string
	log := func(m string) { logs = append(logs, m) }
	items := collectFromURLFetchFound("https://example.com/root", 1, 50, log, task, nil, fetchFn,
		task.foundCallback(true, nil, "example.com"))
	if len(items) != 3 {
		t.Fatalf("应采到 3 张去重图，实际 %d: %+v", len(items), items)
	}
	// 抓子页时根页 2 张已计入进度（不是采完才加）
	if len(snapshots) != 2 || snapshots[0] != 0 || snapshots[1] != 2 {
		t.Fatalf("collectFound 应逐页增长，抓页时快照=%v", snapshots)
	}
	task.mu.Lock()
	found := task.collectFound
	task.mu.Unlock()
	if found != 3 {
		t.Fatalf("采完 collectFound 应为 3，实际 %d", found)
	}
	// 采完合并再登记同一批不双计
	if n := task.noteFound(items, true); n != 0 {
		t.Fatalf("合并重复登记应返回 0，实际 %d", n)
	}
	task.mu.Lock()
	found = task.collectFound
	task.mu.Unlock()
	if found != 3 {
		t.Fatalf("合并不应双计，collectFound=%d", found)
	}
	// 日志口径：根页 2 张新图，子页只有 c 是新图（b 重复不计）
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "root 找到 2 张新图片") || !strings.Contains(joined, "child 找到 1 张新图片") {
		t.Fatalf("日志新图数与进度口径不一致: %s", joined)
	}
}

// 流水线：第一页图片在采集结束前已开始/完成下载，total 动态增长
func TestPipelineDownloadWhileCollecting(t *testing.T) {
	dir := t.TempDir()
	oldCfg, oldPath, oldFetch := cfg, configPath, taskFetchFn
	cfgMu.Lock()
	cfg = loadDefaultsFull()
	cfg.SaveDir = dir
	cfg.Concurrency = 2
	cfg.Dedupe = false
	configPath = filepath.Join(dir, "config.json")
	cfgMu.Unlock()
	tasksMu.Lock()
	oldTasks := tasks
	tasks = nil
	tasksMu.Unlock()
	defer func() {
		time.Sleep(150 * time.Millisecond) // 等 TG 通知 goroutine 读完 cfg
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

	releaseChild := make(chan struct{})
	jpeg := func(b byte) []byte { return []byte{0xFF, 0xD8, 0xFF, b, b, b, 0xFF, 0xD9} }
	taskFetchFn = func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		switch rawURL {
		case "https://example.com/root":
			return []byte(`<html><body><img src="/img/a.jpg"><a href="/child">子页</a></body></html>`), "text/html", rawURL, nil
		case "https://example.com/child":
			<-releaseChild // 卡住第二页，证明第一页已边采边下
			return []byte(`<html><body><img src="/img/b.jpg"></body></html>`), "text/html", rawURL, nil
		case "https://example.com/img/a.jpg":
			return jpeg(1), "image/jpeg", rawURL, nil
		case "https://example.com/img/b.jpg":
			return jpeg(2), "image/jpeg", rawURL, nil
		}
		return nil, "", "", fmt.Errorf("404 %s", rawURL)
	}

	task := newTask("pipeline")
	opts := &crawlOpts{URLs: []string{"https://example.com/root"}, Depth: 1, RetryCount: 0}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runCrawlTask(task, opts)
	}()

	// 采集还卡在子页时，第一页图片应已下载完成、total/collectFound 已增长
	deadline := time.Now().Add(10 * time.Second)
	for {
		task.mu.Lock()
		ok, total, found, collecting := task.ok, task.total, task.collectFound, task.collecting
		task.mu.Unlock()
		if ok >= 1 {
			if !collecting {
				t.Fatal("下载完成时采集应仍在进行（边采边下）")
			}
			if total < 1 || found < 1 {
				t.Fatalf("total/collectFound 应动态增长: total=%d found=%d", total, found)
			}
			break
		}
		if time.Now().After(deadline) {
			close(releaseChild)
			<-done
			t.Fatalf("采集结束前下载未完成，ok=%d total=%d found=%d", ok, total, found)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(releaseChild)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("任务未在采集+下载清空后完成")
	}
	task.mu.Lock()
	defer task.mu.Unlock()
	if task.status != "done" || task.total != 2 || task.done != 2 || task.ok != 2 || task.collectFound != 2 {
		t.Fatalf("最终状态错误: status=%s total=%d done=%d ok=%d found=%d",
			task.status, task.total, task.done, task.ok, task.collectFound)
	}
	if len(task.pendingItems) != 0 {
		t.Fatalf("完成后 pending 应清空，剩 %d", len(task.pendingItems))
	}
}

// /api/url-tags 超过 10 个网址全部处理，单个失败不拖垮全部；网址数不限不截断
func TestURLTagsOverTenURLs(t *testing.T) {
	old := probeURLTagsFn
	defer func() { probeURLTagsFn = old }()
	probeURLTagsFn = func(proxyStr, rawURL string, depth int) map[string]any {
		out := map[string]any{"url": rawURL, "final_url": rawURL, "image_count": 1,
			"tags": []urlTag{}, "tag_total": 0, "truncated": false, "error": ""}
		if strings.Contains(rawURL, "bad") {
			out["error"] = "超时"
		}
		return out
	}
	call := func(n int) map[string]any {
		urls := make([]any, n)
		for i := range urls {
			urls[i] = fmt.Sprintf("https://example.com/p%d", i)
		}
		urls[3] = "https://example.com/bad"
		rec := httptest.NewRecorder()
		handleURLTags(rec, map[string]any{"urls": urls})
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("响应非 JSON: %v %s", err, rec.Body.String())
		}
		return resp
	}
	resp := call(25)
	results, _ := resp["results"].([]any)
	if len(results) != 25 {
		t.Fatalf(">10 网址应全部处理，实际 %d 条", len(results))
	}
	if resp["truncated_urls"] != false {
		t.Fatalf("25 个不应截断: %v", resp["truncated_urls"])
	}
	bad, _ := results[3].(map[string]any)
	good, _ := results[4].(map[string]any)
	if bad["error"] != "超时" || good["error"] != "" {
		t.Fatalf("单个失败不应拖垮全部: bad=%v good=%v", bad["error"], good["error"])
	}
	resp = call(1101)
	results, _ = resp["results"].([]any)
	if len(results) != 1101 || resp["truncated_urls"] != false {
		t.Fatalf("网址数不限应全部处理不截断: %d %v", len(results), resp["truncated_urls"])
	}
}

// 添加真实任务后测试任务被清（取消+移除），真实任务保留
func TestClearTestTasks(t *testing.T) {
	dir := t.TempDir()
	cfgMu.Lock()
	oldPath := configPath
	configPath = filepath.Join(dir, "config.json")
	cfgMu.Unlock()
	tasksMu.Lock()
	oldTasks := tasks
	test1 := newTask("测试1")
	test1.Opts = &crawlOpts{TestOnly: true}
	test1.Body = map[string]any{"test_only": true}
	test2 := newTask("测试2")
	test2.Body = map[string]any{"test_only": true}
	real := newTask("真实任务")
	real.Opts = &crawlOpts{}
	real.Body = map[string]any{}
	tasks = []*Task{real, test1, test2}
	tasksMu.Unlock()
	defer func() {
		tasksMu.Lock()
		tasks = oldTasks
		tasksMu.Unlock()
		cfgMu.Lock()
		configPath = oldPath
		cfgMu.Unlock()
	}()
	if n := clearTestTasks(); n != 2 {
		t.Fatalf("应清除 2 个测试任务，实际 %d", n)
	}
	tasksMu.Lock()
	kept := append([]*Task{}, tasks...)
	tasksMu.Unlock()
	if len(kept) != 1 || kept[0] != real {
		t.Fatalf("只应保留真实任务，实际 %d 个", len(kept))
	}
	if !test1.isCancelled() || !test2.isCancelled() {
		t.Fatal("被清的测试任务应先取消")
	}
	if real.isCancelled() {
		t.Fatal("真实任务不应被取消")
	}
}
