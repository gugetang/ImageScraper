package main

import "testing"

func TestPipeRoomNoCapAllModes(t *testing.T) {
	// 全部模式都不兜底：已入队超过 20000 仍不截断
	for _, tc := range []struct {
		crawlAll bool
		depth    int
	}{
		{true, -1}, {false, -1}, {false, 0}, {false, 1}, {false, 2}, {false, 3},
	} {
		if _, limited := pipeRoom(tc.crawlAll, tc.depth, 50000, 50000, 0, true); limited {
			t.Fatalf("crawlAll=%v depth=%d 不应限额", tc.crawlAll, tc.depth)
		}
		if _, limited := pipeRoom(tc.crawlAll, tc.depth, 50000, 0, 0, false); limited {
			t.Fatalf("crawlAll=%v depth=%d 非网址图不应限额", tc.crawlAll, tc.depth)
		}
	}
	// 用户显式 url_count 仍限网址图
	room, limited := pipeRoom(false, 1, 0, 90, 100, true)
	if !limited || room != 10 {
		t.Fatalf("URLCount room=%d limited=%v, want 10/true", room, limited)
	}
	room, _ = pipeRoom(false, 0, 0, 300, 100, true)
	if room != 0 {
		t.Fatalf("超显式上限 room=%d, want 0", room)
	}
}

func TestBuildCrawlOptsCountNotCappedAllModes(t *testing.T) {
	for _, body := range []map[string]any{
		{"urls": []any{"https://example.com/"}, "crawl_all": true, "count": float64(50000), "url_count": float64(60000)},
		{"urls": []any{"https://example.com/"}, "depth": float64(0), "count": float64(50000), "url_count": float64(60000)},
		{"urls": []any{"https://example.com/"}, "depth": float64(3), "count": float64(50000), "url_count": float64(60000)},
	} {
		opts, _, errStr := buildCrawlOpts(body)
		if errStr != "" {
			t.Fatal(errStr)
		}
		if opts.Count != 50000 || opts.URLCount != 60000 {
			t.Fatalf("显式 count/url_count 应原值保留: count=%d url_count=%d", opts.Count, opts.URLCount)
		}
	}
}
