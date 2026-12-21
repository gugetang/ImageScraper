package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 慢站点异步提取：发起立即返回 job_id（不撞代理超时），轮询可见进度，完成后拿到标签树。
func TestURLTagsAsyncSlowSiteProgress(t *testing.T) {
	oldFetch := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = oldFetch })
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		select {
		case <-time.After(60 * time.Millisecond): // 每页慢 60ms
		case <-ctx.Done():
			return nil, "", rawURL, ctx.Err()
		}
		if rawURL == "https://slow.example/" {
			var b strings.Builder
			for i := 0; i < 10; i++ {
				fmt.Fprintf(&b, `<a href="/cat/%d">分类%d</a>`, i, i)
			}
			return []byte(b.String()), "text/html", rawURL, nil
		}
		return []byte(`<h1>图集</h1><img src="/i/1.jpg">`), "text/html", rawURL, nil
	}
	rec := httptest.NewRecorder()
	start := time.Now()
	handleURLTags(rec, map[string]any{
		"urls": []any{"https://slow.example/"}, "depth": float64(-1), "crawl_all": true, "async": true,
	})
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("异步发起应立即返回，实际耗时 %v（同步长请求会被代理 504）", elapsed)
	}
	var started map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	jobID, _ := started["job_id"].(string)
	if jobID == "" || started["status"] != "running" {
		t.Fatalf("应返回 job_id+running: %v", started)
	}
	sawProgress := false
	deadline := time.Now().Add(10 * time.Second)
	for {
		srec := httptest.NewRecorder()
		handleURLTagsStatus(srec, map[string]any{"job_id": jobID})
		var st map[string]any
		if err := json.Unmarshal(srec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st["status"] == "running" {
			if pages, _ := st["pages_fetched"].(float64); pages > 0 {
				sawProgress = true
			}
			if time.Now().After(deadline) {
				t.Fatalf("提取任务超时未完成: %v", st)
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if st["status"] != "done" {
			t.Fatalf("状态应为 done: %v", st)
		}
		results, _ := st["results"].([]any)
		if len(results) != 1 {
			t.Fatalf("应返回 1 条结果: %v", st)
		}
		res, _ := results[0].(map[string]any)
		tree, _ := res["tree"].([]any)
		if len(tree) != 1 {
			t.Fatalf("应返回标签树: %v", res)
		}
		if total, _ := res["tag_total"].(float64); total != 10 {
			t.Fatalf("标签总数应为 10，实际 %v", total)
		}
		break
	}
	if !sawProgress {
		t.Fatal("轮询期间应能看到已采页数进度")
	}
}

// 异步提取总超时：任务照常 done，返回已提取部分并明示 timeout/truncated，不 504 不丢结果。
func TestURLTagsAsyncTimeoutReturnsPartial(t *testing.T) {
	oldFetch, oldTimeout := urlTagsFetchFn, urlTagsTimeout
	t.Cleanup(func() { urlTagsFetchFn, urlTagsTimeout = oldFetch, oldTimeout })
	urlTagsTimeout = 150 * time.Millisecond
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		if rawURL == "https://example.com/" {
			return []byte(`<a href="/cat/a">美女</a><a href="/cat/b">壁纸</a>`), "text/html", rawURL, nil
		}
		<-ctx.Done() // 子页卡住直到总超时
		return nil, "", rawURL, ctx.Err()
	}
	rec := httptest.NewRecorder()
	handleURLTags(rec, map[string]any{
		"urls": []any{"https://example.com/"}, "depth": float64(-1), "crawl_all": true, "async": true,
	})
	var started map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	jobID, _ := started["job_id"].(string)
	deadline := time.Now().Add(10 * time.Second)
	for {
		srec := httptest.NewRecorder()
		handleURLTagsStatus(srec, map[string]any{"job_id": jobID})
		var st map[string]any
		if err := json.Unmarshal(srec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st["status"] != "done" {
			if time.Now().After(deadline) {
				t.Fatalf("超时任务应 done 返回部分，实际 %v", st)
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		results, _ := st["results"].([]any)
		res, _ := results[0].(map[string]any)
		if res["timeout"] != true || res["truncated"] != true {
			t.Fatalf("超时应明示 timeout+truncated: %v", res)
		}
		tags, _ := res["tags"].([]any)
		if len(tags) != 2 {
			t.Fatalf("应返回已提取的 2 个标签，实际 %v", tags)
		}
		break
	}
	// 不存在的 job 明确报错，不假装 running
	srec := httptest.NewRecorder()
	handleURLTagsStatus(srec, map[string]any{"job_id": "nope-nope"})
	if srec.Code != 404 {
		t.Fatalf("不存在的 job 应 404，实际 %d", srec.Code)
	}
}

// 提取暂停/继续：暂停后不再抓新页，继续后跑完。
func TestURLTagsAsyncPauseResume(t *testing.T) {
	oldFetch := urlTagsFetchFn
	t.Cleanup(func() { urlTagsFetchFn = oldFetch })
	var fetches int64
	urlTagsFetchFn = func(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
		atomic.AddInt64(&fetches, 1)
		select {
		case <-time.After(30 * time.Millisecond):
		case <-ctx.Done():
			return nil, "", rawURL, ctx.Err()
		}
		if rawURL == "https://pause.example/" {
			var b strings.Builder
			for i := 0; i < 20; i++ {
				fmt.Fprintf(&b, `<a href="/cat/%d">分类%d</a>`, i, i)
			}
			return []byte(b.String()), "text/html", rawURL, nil
		}
		return []byte(`<h1>图集</h1><img src="/i/1.jpg">`), "text/html", rawURL, nil
	}
	rec := httptest.NewRecorder()
	handleURLTags(rec, map[string]any{
		"urls": []any{"https://pause.example/"}, "depth": float64(-1), "crawl_all": true, "async": true,
	})
	var started map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	jobID, _ := started["job_id"].(string)
	if jobID == "" {
		t.Fatalf("应返回 job_id: %v", started)
	}
	// 等抓到子页再暂停
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt64(&fetches) < 3 {
		if time.Now().After(deadline) {
			t.Fatal("提取未开始抓子页")
		}
		time.Sleep(10 * time.Millisecond)
	}
	prec := httptest.NewRecorder()
	handleURLTagsPause(prec, map[string]any{"job_id": jobID, "paused": true})
	var pr map[string]any
	if err := json.Unmarshal(prec.Body.Bytes(), &pr); err != nil {
		t.Fatal(err)
	}
	if pr["paused"] != true {
		t.Fatalf("暂停应返回 paused=true: %v", pr)
	}
	time.Sleep(100 * time.Millisecond) // 在途一页抓完
	stopped := atomic.LoadInt64(&fetches)
	time.Sleep(200 * time.Millisecond)
	if got := atomic.LoadInt64(&fetches); got != stopped {
		t.Fatalf("暂停后不应再抓新页: %d -> %d", stopped, got)
	}
	srec := httptest.NewRecorder()
	handleURLTagsStatus(srec, map[string]any{"job_id": jobID})
	var st map[string]any
	if err := json.Unmarshal(srec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st["status"] != "running" || st["paused"] != true {
		t.Fatalf("暂停中状态应 running+paused: %v", st)
	}
	prec = httptest.NewRecorder()
	handleURLTagsPause(prec, map[string]any{"job_id": jobID, "paused": false})
	deadline = time.Now().Add(10 * time.Second)
	for {
		srec = httptest.NewRecorder()
		handleURLTagsStatus(srec, map[string]any{"job_id": jobID})
		st = nil
		if err := json.Unmarshal(srec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st["status"] == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("继续后应完成: %v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if atomic.LoadInt64(&fetches) <= stopped {
		t.Fatal("继续后应接着抓")
	}
	// 不存在的 job 暂停明确 404
	prec = httptest.NewRecorder()
	handleURLTagsPause(prec, map[string]any{"job_id": "nope-nope", "paused": true})
	if prec.Code != 404 {
		t.Fatalf("不存在的 job 暂停应 404，实际 %d", prec.Code)
	}
}
