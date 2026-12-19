package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBuildCrawlOptsSelectedTagSubs(t *testing.T) {
	cfg = loadDefaultsFull()
	opts, _, errStr := buildCrawlOpts(map[string]any{
		"urls": []any{
			"https://example.com/gallery/photo",
			"https://example.com/gallery",
			"https://other.com/gallery/photo",
			"https://example.com/gallery/photo", // 重复网址，标签保留首次
			"example.com/no-scheme",
		},
		"selected_tags": []any{"写真", "当前页面", "写真", "套图", ""},
	})
	if errStr != "" {
		t.Fatal(errStr)
	}
	want := map[string]string{
		"https://example.com/gallery/photo": "example.com/写真",
		"https://example.com/gallery":       "example.com",
		"https://other.com/gallery/photo":   "other.com/写真", // 同名标签不同 host 天然区分
		"https://example.com/no-scheme":     "example.com",  // 空名归 host
	}
	if len(opts.URLs) != 4 {
		t.Fatalf("urls 去重错误: %v", opts.URLs)
	}
	for u, sub := range want {
		if opts.URLTagSubs[u] != sub {
			t.Fatalf("%s 子目录应为 %q，实际 %q（全部 %v）", u, sub, opts.URLTagSubs[u], opts.URLTagSubs)
		}
	}
	// 多网址时前端名字带 host 前缀，应剥掉再建文件夹
	opts, _, errStr = buildCrawlOpts(map[string]any{
		"urls":          []any{"https://example.com/a", "https://example.com/b"},
		"selected_tags": []any{"example.com · 写真", "example.com · 当前页面"},
	})
	if errStr != "" {
		t.Fatal(errStr)
	}
	if opts.URLTagSubs["https://example.com/a"] != "example.com/写真" ||
		opts.URLTagSubs["https://example.com/b"] != "example.com" {
		t.Fatalf("host 前缀未剥离: %v", opts.URLTagSubs)
	}
	// 无 selected_tags：不建映射，保持旧行为
	opts, _, _ = buildCrawlOpts(map[string]any{"urls": []any{"https://example.com/a"}})
	if opts.URLTagSubs != nil || forcedURLSub(opts, "https://example.com/a") != nil {
		t.Fatalf("无 selected_tags 不应强制子目录: %v", opts.URLTagSubs)
	}
	// selected_tags 比 urls 短：多出的网址不强制
	opts, _, _ = buildCrawlOpts(map[string]any{
		"urls":          []any{"https://example.com/a", "https://example.com/b"},
		"selected_tags": []any{"写真"},
	})
	if _, ok := opts.URLTagSubs["https://example.com/b"]; ok {
		t.Fatalf("无对应标签的网址不应强制: %v", opts.URLTagSubs)
	}
}

// fakePages 模拟标签页 -> 子页面 -> JSON API 三层，页面自身标签各不相同
func fakeTagPages() func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
	pages := map[string]struct{ body, ctype string }{
		"https://example.com/gallery/photo": {
			`<html><head><meta name="keywords" content="根页标签"></head><body>
<img src="/img/root.jpg"><a href="/gallery/photo/child">子页</a></body></html>`, "text/html"},
		"https://example.com/gallery/photo/child": {
			`<html><head><meta name="keywords" content="子页标签"></head><body>
<img src="/img/child.jpg"><a href="/api.json">api</a></body></html>`, "text/html"},
		"https://example.com/api.json": {
			`{"tags":["JSON标签"],"images":["/img/api.jpg"]}`, "application/json"},
	}
	return func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		p, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(p.body), p.ctype, rawURL, nil
	}
}

func subsByImage(items []imgItem) map[string]string {
	out := map[string]string{}
	for _, it := range items {
		if !it.HasSub {
			out[it.URL] = "<无子目录>"
		} else {
			out[it.URL] = it.Sub
		}
	}
	return out
}

func TestCollectFromURLSelectedTagSub(t *testing.T) {
	log := func(string) {}
	// 选中标签：根页+子页+JSON 子页统一归 host/标签名，不被页面自身标签覆盖
	forced := "example.com/写真"
	items := collectFromURLFetch("https://example.com/gallery/photo", 2, 50, log, nil, &forced, fakeTagPages())
	subs := subsByImage(items)
	if len(items) != 3 {
		t.Fatalf("应采到 3 张，实际 %d: %+v", len(items), items)
	}
	for u, sub := range subs {
		if sub != "example.com/写真" {
			t.Fatalf("选中标签下 %s 应归 example.com/写真，实际 %q", u, sub)
		}
	}
	// 当前页面：统一归 host，不建子文件夹
	forced = "example.com"
	items = collectFromURLFetch("https://example.com/gallery/photo", 2, 50, log, nil, &forced, fakeTagPages())
	for u, sub := range subsByImage(items) {
		if sub != "example.com" {
			t.Fatalf("当前页面下 %s 应归 example.com，实际 %q", u, sub)
		}
	}
	// 无 selected_tags：旧行为，每页用自身第一个标签
	items = collectFromURLFetch("https://example.com/gallery/photo", 2, 50, log, nil, nil, fakeTagPages())
	subs = subsByImage(items)
	want := map[string]string{
		"https://example.com/img/root.jpg":  "example.com/根页标签",
		"https://example.com/img/child.jpg": "example.com/子页标签",
		"https://example.com/img/api.jpg":   "example.com/JSON标签",
	}
	for u, sub := range want {
		if subs[u] != sub {
			t.Fatalf("旧行为 %s 应归 %q，实际 %q（全部 %v）", u, sub, subs[u], subs)
		}
	}
}

func TestPendingItemsKeepTagSub(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldCfg := configPath, cfg
	defer func() { configPath, cfg = oldPath, oldCfg }()
	configPath = filepath.Join(dir, "config.json")
	cfg = loadDefaultsFull()
	cfg.SaveDir = dir
	task := newTask("tag-resume")
	task.Body = map[string]any{
		"urls":          []any{"https://example.com/gallery/photo"},
		"selected_tags": []any{"写真"},
	}
	task.status = "running"
	task.total, task.done = 3, 1
	task.setPending([]imgItem{
		{URL: "https://example.com/img/child.jpg", Referer: "https://example.com/gallery/photo/child",
			Sub: "example.com/写真", HasSub: true},
	})
	tasksMu.Lock()
	oldTasks := tasks
	tasks = []*Task{task}
	tasksMu.Unlock()
	defer func() { tasksMu.Lock(); tasks = oldTasks; tasksMu.Unlock() }()
	saveTasks()
	data, err := os.ReadFile(tasksPath())
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.Unmarshal(data, &list); err != nil || len(list) != 1 {
		t.Fatalf("tasks.json 解析失败 %v", err)
	}
	restored := newTask("tag-resume")
	applyRestoreEntry(restored, list[0])
	if len(restored.resumeItems) != 1 || restored.resumeItems[0].Sub != "example.com/写真" ||
		!restored.resumeItems[0].HasSub {
		t.Fatalf("断点续采清单丢失标签文件夹: %+v", restored.resumeItems)
	}
	// 恢复时 body 里的 selected_tags 仍可解析出同一映射（清单过大退回重采时用）
	body, _ := list[0]["body"].(map[string]any)
	opts, _, errStr := buildCrawlOpts(body)
	if errStr != "" || opts.URLTagSubs["https://example.com/gallery/photo"] != "example.com/写真" {
		t.Fatalf("恢复 body 标签映射错误: %v %v", errStr, opts)
	}
}
