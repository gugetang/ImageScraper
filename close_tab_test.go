package main

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// 关闭任务标签 = 结束所有动作：前端调 /api/task-control delete，
// 运行中（含暂停）任务先 cancel 再删记录，已完成任务直接删记录，
// 未关闭任务保留（刷新后恢复标签）。
func TestCloseTabDeleteEndsTask(t *testing.T) {
	dir := t.TempDir()
	cfgMu.Lock()
	oldPath := configPath
	configPath = filepath.Join(dir, "config.json")
	cfgMu.Unlock()

	running := newTask("运行中任务")
	running.pause() // status 仍 running + paused 标记
	done := newTask("已完成任务")
	done.mu.Lock()
	done.status = "done"
	done.mu.Unlock()
	kept := newTask("未关闭任务")

	tasksMu.Lock()
	oldTasks := tasks
	tasks = []*Task{running, done, kept}
	tasksMu.Unlock()
	defer func() {
		tasksMu.Lock()
		tasks = oldTasks
		tasksMu.Unlock()
		cfgMu.Lock()
		configPath = oldPath
		cfgMu.Unlock()
	}()

	closeTab := func(id string) map[string]any {
		rec := httptest.NewRecorder()
		handleTaskControl(rec, map[string]any{"id": id, "action": "delete"})
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("响应非 JSON: %v %s", err, rec.Body.String())
		}
		return resp
	}

	if resp := closeTab(running.ID); resp["ok"] != true {
		t.Fatalf("关闭运行中任务应成功: %v", resp)
	}
	if !running.isCancelled() {
		t.Fatal("关闭运行中任务应 cancel（停采集/下载/上传队列）")
	}
	select {
	case <-running.ctx.Done():
	default:
		t.Fatal("cancel 应中断任务 ctx（正在进行的下载/上传请求）")
	}
	running.mu.Lock()
	stillPaused := running.paused
	running.mu.Unlock()
	if stillPaused {
		t.Fatal("cancel 应解除暂停，不让任务后台挂着")
	}

	if resp := closeTab(done.ID); resp["ok"] != true {
		t.Fatalf("关闭已完成任务应成功: %v", resp)
	}

	tasksMu.Lock()
	remaining := append([]*Task{}, tasks...)
	tasksMu.Unlock()
	if len(remaining) != 1 || remaining[0] != kept {
		t.Fatalf("关闭的任务记录应删除、未关闭的保留，实际剩 %d 个", len(remaining))
	}
}
