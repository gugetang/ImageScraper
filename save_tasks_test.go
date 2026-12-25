package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// 落盘合并：海量异步请求 + 同步请求并发时，同步请求必须及时返回
// （旧实现每请求排一个 goroutine 串行全量写盘，大任务时删除被堵死），
// 且最终落盘内容包含同步请求之后的状态。
func TestSaveTasksCoalescesAndSyncReturns(t *testing.T) {
	dir := t.TempDir()
	cfgMu.Lock()
	oldPath := configPath
	configPath = filepath.Join(dir, "config.json")
	cfgMu.Unlock()

	task := newTask("大任务")
	tasksMu.Lock()
	oldTasks := tasks
	tasks = []*Task{task}
	tasksMu.Unlock()
	defer func() {
		tasksMu.Lock()
		tasks = oldTasks
		tasksMu.Unlock()
		cfgMu.Lock()
		configPath = oldPath
		cfgMu.Unlock()
	}()

	var wg sync.WaitGroup
	for i := 0; i < 2000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			requestSaveTasks()
		}()
	}
	wg.Wait()

	task.mu.Lock()
	task.done = 12345
	task.mu.Unlock()

	done := make(chan struct{})
	go func() {
		saveTasks()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("同步 saveTasks 被异步落盘队列堵住，未及时返回")
	}

	data, err := os.ReadFile(tasksPath())
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatalf("tasks.json 非法 JSON: %v", err)
	}
	if len(list) != 1 || list[0]["done"] != float64(12345) {
		t.Fatalf("落盘内容应包含同步请求时的状态，实际: %v", list)
	}
}

// 已结束任务不再落盘全量 collected_items（不再续采），
// 未结束任务仍保存以便重启断点续采。
func TestSaveTasksSkipsCollectedItemsForFinished(t *testing.T) {
	dir := t.TempDir()
	cfgMu.Lock()
	oldPath := configPath
	configPath = filepath.Join(dir, "config.json")
	cfgMu.Unlock()

	mk := func(title, status string) *Task {
		task := newTask(title)
		task.mu.Lock()
		task.status = status
		task.collected = []collectedItem{{imgItem: imgItem{URL: "https://example.com/a.jpg"}}}
		task.mu.Unlock()
		return task
	}
	running := mk("运行中", "running")
	cancelled := mk("已取消", "cancelled")

	tasksMu.Lock()
	oldTasks := tasks
	tasks = []*Task{running, cancelled}
	tasksMu.Unlock()
	defer func() {
		tasksMu.Lock()
		tasks = oldTasks
		tasksMu.Unlock()
		cfgMu.Lock()
		configPath = oldPath
		cfgMu.Unlock()
	}()

	saveTasks()
	data, err := os.ReadFile(tasksPath())
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	byTitle := map[string]map[string]any{}
	for _, e := range list {
		byTitle[e["title"].(string)] = e
	}
	if _, ok := byTitle["运行中"]["collected_items"]; !ok {
		t.Fatal("运行中任务应保存 collected_items 供断点续采")
	}
	if _, ok := byTitle["已取消"]["collected_items"]; ok {
		t.Fatal("已取消任务不应保存全量 collected_items")
	}
}
