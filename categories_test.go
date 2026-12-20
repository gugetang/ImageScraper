package main

import (
	"strings"
	"testing"
)

func TestPresetDefaultKeywords(t *testing.T) {
	if len(categories) != 30 {
		t.Fatalf("默认关键词数量 = %d, want 30", len(categories))
	}
	seen := make(map[string]bool, len(categories))
	for _, c := range categories {
		if strings.TrimSpace(c.Key) == "" {
			t.Fatalf("默认关键词 Key 为空: %+v", c)
		}
		if seen[c.Key] {
			t.Fatalf("默认关键词 Key 重复: %s", c.Key)
		}
		seen[c.Key] = true
		if strings.TrimSpace(c.Name) == "" {
			t.Fatalf("默认关键词 %s 的 Name 为空", c.Key)
		}
		if strings.TrimSpace(c.Q) == "" && strings.TrimSpace(c.Query) == "" {
			t.Fatalf("默认关键词 %s 的 Q 和 Query 不能同时为空", c.Key)
		}
		if len(c.Categories) != 3 || c.Categories == "000" {
			t.Fatalf("默认关键词 %s 的 Wallhaven Categories 无效: %q", c.Key, c.Categories)
		}
		for _, r := range c.Categories {
			if r != '0' && r != '1' {
				t.Fatalf("默认关键词 %s 的 Wallhaven Categories 无效: %q", c.Key, c.Categories)
			}
		}
	}
}
