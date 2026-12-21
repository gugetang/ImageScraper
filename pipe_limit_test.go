package main

import "testing"

func TestPipeRoomWholeSiteNoCap(t *testing.T) {
	// 所有页面：已入队超过 20000 仍不截断
	if _, limited := pipeRoom(true, -1, 50000, 50000, 0, true); limited {
		t.Fatal("crawl_all 不应限额")
	}
	if _, limited := pipeRoom(false, -1, 50000, 0, 0, false); limited {
		t.Fatal("depth<0 不应限额")
	}
	// 非整站：总量 20000 截断
	room, limited := pipeRoom(false, 0, 19990, 0, 0, false)
	if !limited || room != 10 {
		t.Fatalf("非整站 room=%d limited=%v, want 10/true", room, limited)
	}
	// 非整站网址图受 URLCount 限
	room, _ = pipeRoom(false, 1, 0, 90, 100, true)
	if room != 10 {
		t.Fatalf("URLCount room=%d, want 10", room)
	}
	// 超限后 room 不为负
	room, _ = pipeRoom(false, 0, 30000, 0, 0, false)
	if room != 0 {
		t.Fatalf("超限 room=%d, want 0", room)
	}
}

func TestBuildCrawlOptsWholeSiteCountNotCapped(t *testing.T) {
	opts, _, errStr := buildCrawlOpts(map[string]any{
		"urls": []any{"https://example.com/"}, "crawl_all": true, "count": float64(50000),
	})
	if errStr != "" {
		t.Fatal(errStr)
	}
	if opts.Count != 50000 {
		t.Fatalf("整站显式 count=%d, want 50000 原值", opts.Count)
	}
	opts, _, errStr = buildCrawlOpts(map[string]any{
		"urls": []any{"https://example.com/"}, "depth": float64(0), "count": float64(50000),
	})
	if errStr != "" {
		t.Fatal(errStr)
	}
	if opts.Count != 20000 {
		t.Fatalf("非整站 count=%d, want 封顶 20000", opts.Count)
	}
}
