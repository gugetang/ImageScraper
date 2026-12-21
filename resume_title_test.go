package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTitleTruncationAndURLsUnlimited(t *testing.T) {
	cfg = loadDefaultsFull()
	urls := make([]any, 0, 1200)
	tags := make([]any, 0, 1200)
	for i := 0; i < 1200; i++ {
		urls = append(urls, fmt.Sprintf("https://www.grajapa.shueisha.co.jp/tag/%d", i))
		tags = append(tags, fmt.Sprintf("标签%d", i))
	}
	opts, title, errStr := buildCrawlOpts(map[string]any{"urls": urls, "selected_tags": tags})
	if errStr != "" {
		t.Fatal(errStr)
	}
	if len(opts.URLs) != 1200 || len(opts.URLTagSubs) != 1200 {
		t.Fatalf("网址数不限且标签映射对齐: urls=%d subs=%d", len(opts.URLs), len(opts.URLTagSubs))
	}
	if got := opts.URLTagSubs[opts.URLs[1199]]; got != "www.grajapa.shueisha.co.jp/标签1199" {
		t.Fatalf("第1200个标签映射错位: %q", got)
	}
	if !strings.Contains(title, "等 1200 个网址") || len([]rune(title)) > 60 {
		t.Fatalf("标题应为首站+网址数且封顶60字: %q (%d字)", title, len([]rune(title)))
	}
	if strings.Count(title, "grajapa") != 1 {
		t.Fatalf("标题不应重复拼接host: %q", title)
	}
	// 关键词/分类标题同样封顶; 旧长标题展示截断
	_, title, _ = buildCrawlOpts(map[string]any{"keyword": strings.Repeat("长", 100)})
	if len([]rune(title)) > 60 {
		t.Fatalf("关键词标题未封顶: %q", title)
	}
	old := newTask("采集 · " + strings.Repeat("www.grajapa.shueisha.co.jp + ", 201))
	if len([]rune(old.Title)) > 60 || len([]rune(old.toDict()["title"].(string))) > 60 {
		t.Fatalf("旧任务长标题未截断: %q", old.Title)
	}
}

func TestRestorePausedDecision(t *testing.T) {
	if restorePaused(map[string]any{"status": "running"}) {
		t.Fatal("running任务重启应立即并行继续")
	}
	if restorePaused(map[string]any{"status": "queued"}) {
		t.Fatal("queued未暂停任务重启应立即并行继续, 不再串行排队")
	}
	if !restorePaused(map[string]any{"status": "running", "paused": true}) {
		t.Fatal("用户暂停的任务应保持暂停等继续")
	}
	if !restorePaused(map[string]any{"status": "paused"}) {
		t.Fatal("旧版status=paused应保持暂停")
	}
}

func TestCollectPhaseResumePersistence(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldCfg := configPath, cfg
	defer func() { configPath, cfg = oldPath, oldCfg }()
	configPath = filepath.Join(dir, "config.json")
	cfg = loadDefaultsFull()
	cfg.SaveDir = dir
	task := newTask("采集 · example.com 等 201 个网址")
	task.Body = map[string]any{"urls": []any{"https://example.com/a", "https://example.com/b", "https://example.com/c"}}
	task.status = "running"
	task.collectFound = 3
	task.markURLDone("https://example.com/a")
	task.markURLDone("https://example.com/b")
	task.markSourceDone("cat:scenery")
	task.addCollected([]imgItem{
		{URL: "https://example.com/1.jpg", Sub: "example.com/写真", HasSub: true},
		{URL: "https://example.com/2.jpg", Sub: "example.com/写真", HasSub: true},
	}, true)
	task.addCollected([]imgItem{{URL: "https://example.com/3.jpg"}}, false)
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
		t.Fatalf("tasks.json解析失败 %v", err)
	}
	entry := list[0]
	if entry["status"] != "running" || boolOf(entry["paused"]) {
		t.Fatalf("running任务不应落盘成paused: status=%v paused=%v", entry["status"], entry["paused"])
	}
	restored := newTask(task.Title)
	applyRestoreEntry(restored, entry)
	if restored.paused {
		t.Fatal("running任务恢复后不应暂停")
	}
	if restored.collectFound != 3 || len(restored.resumeCollected) != 3 {
		t.Fatalf("collect_found/已发现清单未带回: found=%d collected=%d", restored.collectFound, len(restored.resumeCollected))
	}
	if !restored.resumeURLsDone["https://example.com/a"] || !restored.resumeURLsDone["https://example.com/b"] ||
		restored.resumeURLsDone["https://example.com/c"] {
		t.Fatalf("urls_done恢复错误: %v", restored.resumeURLsDone)
	}
	if !restored.resumeSourcesDone["cat:scenery"] {
		t.Fatalf("sources_done恢复错误: %v", restored.resumeSourcesDone)
	}
	urlKind := 0
	for _, ci := range restored.resumeCollected {
		if ci.isURL {
			urlKind++
		}
	}
	if urlKind != 2 {
		t.Fatalf("网址图/分类图标记错误: %d", urlKind)
	}
	// 用户真暂停: status保留running + paused=true, 恢复保持暂停
	task.paused = true
	saveTasks()
	data, _ = os.ReadFile(tasksPath())
	_ = json.Unmarshal(data, &list)
	if list[0]["status"] != "running" || !boolOf(list[0]["paused"]) {
		t.Fatalf("暂停状态落盘错误: %v %v", list[0]["status"], list[0]["paused"])
	}
	restored2 := newTask(task.Title)
	applyRestoreEntry(restored2, list[0])
	if !restored2.paused {
		t.Fatal("用户暂停的任务恢复后应保持暂停")
	}
}
