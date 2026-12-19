package main

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 全局信号量：多任务共享上限，同时占用不超过 limit，且能达到 limit（真并行）
func TestDynamicSemaphoreGlobalCap(t *testing.T) {
	sem := newDynamicSemaphore(func() int { return 2 })
	var cur, maxSeen atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := sem.acquire(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			n := cur.Add(1)
			for {
				m := maxSeen.Load()
				if n <= m || maxSeen.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			cur.Add(-1)
			release()
			release() // 幂等
		}()
	}
	wg.Wait()
	if maxSeen.Load() != 2 {
		t.Fatalf("全局并发应达到且不超过上限2, 实际峰值 %d", maxSeen.Load())
	}
	if sem.inUseCount() != 0 {
		t.Fatalf("额度未全部归还: %d", sem.inUseCount())
	}
}

// 等待者取消不占额度；上限调大 notify 后立即放行
func TestDynamicSemaphoreCancelAndGrow(t *testing.T) {
	limit := atomic.Int64{}
	limit.Store(1)
	sem := newDynamicSemaphore(func() int { return int(limit.Load()) })
	release1, err := sem.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := sem.acquire(ctx)
		errCh <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-errCh; err == nil {
		t.Fatal("取消的等待者应返回错误")
	}
	if sem.inUseCount() != 1 {
		t.Fatalf("取消不应占额度: %d", sem.inUseCount())
	}
	// 上限 1->2 后 notify 放行第二个
	got := make(chan func(), 1)
	go func() {
		r, err := sem.acquire(context.Background())
		if err != nil {
			t.Error(err)
			return
		}
		got <- r
	}()
	time.Sleep(20 * time.Millisecond)
	select {
	case <-got:
		t.Fatal("上限未调大前不应放行第二个")
	default:
	}
	limit.Store(2)
	sem.notify()
	select {
	case r := <-got:
		r()
	case <-time.After(2 * time.Second):
		t.Fatal("上限调大后等待者未被放行")
	}
	release1()
}

// 两任务同时 running（不再串行排队）；用户暂停的恢复任务等继续后才跑
func TestTasksStartInParallel(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldCfg := configPath, cfg
	oldRun := runTaskFn
	tasksMu.Lock()
	oldTasks := tasks
	tasks = nil
	tasksMu.Unlock()
	defer func() {
		configPath, cfg = oldPath, oldCfg
		runTaskFn = oldRun
		tasksMu.Lock()
		tasks = oldTasks
		tasksMu.Unlock()
	}()
	configPath = filepath.Join(dir, "config.json")
	cfg = loadDefaultsFull()
	cfg.SaveDir = dir
	cfg.Concurrency = 2

	entered := make(chan string, 8)
	release := make(chan struct{})
	var finished atomic.Int64
	runTaskFn = func(task *Task, opts *crawlOpts) {
		entered <- task.Title
		// 并行期间持续改计数/urls 并发落盘+读状态, race 检测覆盖
		for i := 0; i < 20; i++ {
			task.mu.Lock()
			task.done++
			if len(task.urls) == 0 {
				task.urls = []map[string]string{{"url": "https://example.com", "state": "active"}}
			} else {
				task.urls[0]["state"] = "done"
			}
			task.mu.Unlock()
			task.log("tick")
			_ = task.toDict()
			saveTasks()
		}
		<-release
		finished.Add(1)
	}

	opts := &crawlOpts{}
	t1 := startTask("任务一", opts, map[string]any{"urls": []any{"https://example.com/a"}})
	t2 := startTask("任务二", opts, map[string]any{"urls": []any{"https://example.com/b"}})
	seen := map[string]bool{}
	timeout := time.After(3 * time.Second)
	for len(seen) < 2 {
		select {
		case title := <-entered:
			seen[title] = true
		case <-timeout:
			t.Fatalf("两任务未同时开始(串行排队?): 已进入 %v", seen)
		}
	}
	for _, task := range []*Task{t1, t2} {
		task.mu.Lock()
		st := task.status
		task.mu.Unlock()
		if st != "running" {
			t.Fatalf("任务 %s 应为 running, 实际 %s", task.Title, st)
		}
	}

	// 恢复的用户暂停任务: 不立即跑, 继续后才跑; 不堵已并行的任务
	pausedTask := startTaskMode("暂停任务", opts, map[string]any{"urls": []any{"https://example.com/c"}},
		true, map[string]any{"status": "queued", "paused": true})
	select {
	case title := <-entered:
		t.Fatalf("暂停任务不应立即开始: %s", title)
	case <-time.After(150 * time.Millisecond):
	}
	if st := pausedTask.toDict()["status"]; st != "paused" {
		t.Fatalf("暂停任务 UI 状态应为 paused, 实际 %v", st)
	}
	pausedTask.resume()
	select {
	case title := <-entered:
		if title != "暂停任务" {
			t.Fatalf("继续后进入的应是暂停任务, 实际 %s", title)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("暂停任务继续后未开始")
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for finished.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if finished.Load() != 3 {
		t.Fatalf("三任务未全部完成: %d", finished.Load())
	}
}

// 全局抓取信号量上限取系统设置 concurrency
func TestGlobalFetchSemLimitFromConfig(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()
	cfgMu.Lock()
	cfg = loadDefaultsFull()
	cfg.Concurrency = 3
	cfgMu.Unlock()
	if got := globalFetchSem.limit(); got != 3 {
		t.Fatalf("全局上限应为配置 concurrency=3, 实际 %d", got)
	}
	cfgMu.Lock()
	cfg.Concurrency = 0
	cfgMu.Unlock()
	if got := globalFetchSem.limit(); got != 8 {
		t.Fatalf("非法 concurrency 应回退 8, 实际 %d", got)
	}
}
