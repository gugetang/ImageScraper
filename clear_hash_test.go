package main

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// 同网址清空哈希：添加同网址开始采集时可清空该域名哈希重新采集，
// 只清该网址相关记录，其它网址哈希不受影响，已下载图片保留，
// 重启扫描不把保留图片的哈希加回来（墓碑）。
func TestClearHashesForSameSite(t *testing.T) {
	dir := t.TempDir()
	seed := func(rel string, data []byte, source, imgURL string) string {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := md5.Sum(data)
		digest := hex.EncodeToString(sum[:])
		index := getHashIndex(dir, nil)
		indexMu.Lock()
		index.Hashes[digest] = &hashInfo{Rel: rel, Size: int64(len(data)), Source: source}
		index.URLs[imgURL] = digest
		saveHashIndexLocked(dir, index)
		indexMu.Unlock()
		return digest
	}
	// xsnvshen 两张（图床子域 + 页面 host 目录），other 站一张
	d1 := seed("www.xsnvshen.com/高清套图/图集A/000.jpg", []byte("img-a"), "www.xsnvshen.com", "https://img.xsnvshen.com/album/1/000.jpg")
	d2 := seed("www.xsnvshen.com/高清套图/图集A/001.jpg", []byte("img-b"), "", "https://img.xsnvshen.com/album/1/001.jpg")
	d3 := seed("www.other.com/标签/000.jpg", []byte("img-c"), "www.other.com", "https://cdn.other.com/000.jpg")

	// 无重叠不提示
	if got := hashOverlapForURLs(dir, []string{"https://www.newsite.com/album/1"}); len(got) != 0 {
		t.Fatalf("新网址不应有哈希重叠: %v", got)
	}
	// 同网址（裸域/子路径）查到重叠
	overlap := hashOverlapForURLs(dir, []string{"https://www.xsnvshen.com/album/hd/"})
	if len(overlap) != 1 || overlap[0].Host != "xsnvshen.com" || overlap[0].Count != 2 {
		t.Fatalf("同网址应报 xsnvshen.com 2 张: %v", overlap)
	}

	// 清空该网址哈希
	if n := clearHashesForURLs(dir, []string{"https://www.xsnvshen.com/album/hd/"}); n != 2 {
		t.Fatalf("应清 2 条哈希，实际 %d", n)
	}
	index := getHashIndex(dir, nil)
	indexMu.Lock()
	_, has1 := index.Hashes[d1]
	_, has2 := index.Hashes[d2]
	_, has3 := index.Hashes[d3]
	_, url1 := index.URLs["https://img.xsnvshen.com/album/1/000.jpg"]
	_, url3 := index.URLs["https://cdn.other.com/000.jpg"]
	indexMu.Unlock()
	if has1 || has2 || url1 {
		t.Fatal("清哈希后同图应可重新下载（哈希与 URL 记录都应清掉）")
	}
	if !has3 || !url3 {
		t.Fatal("其它网址哈希不应受影响")
	}
	// 已下载图片保留
	if _, err := os.Stat(filepath.Join(dir, "www.xsnvshen.com/高清套图/图集A/000.jpg")); err != nil {
		t.Fatalf("已下载图片应保留: %v", err)
	}
	// 清完再查无重叠
	if got := hashOverlapForURLs(dir, []string{"https://www.xsnvshen.com/"}); len(got) != 0 {
		t.Fatalf("清完不应再有重叠: %v", got)
	}

	// 重启扫描（清注册表重载）：墓碑阻止保留图片哈希回填，其它站仍在
	indexMu.Lock()
	delete(indexRegistry, dir)
	indexMu.Unlock()
	reloaded := getHashIndex(dir, nil)
	indexMu.Lock()
	_, back1 := reloaded.Hashes[d1]
	_, back3 := reloaded.Hashes[d3]
	indexMu.Unlock()
	if back1 {
		t.Fatal("重启扫描不应把已清空的哈希加回来")
	}
	if !back3 {
		t.Fatal("重启后其它网址哈希应仍在")
	}
}

func TestRegistrableDomain(t *testing.T) {
	cases := map[string]string{
		"www.xsnvshen.com":    "xsnvshen.com",
		"img.xsnvshen.com":    "xsnvshen.com",
		"xsnvshen.com":        "xsnvshen.com",
		"www.grajapa.co.jp":   "grajapa.co.jp",
		"example.com:8443":    "example.com",
		"localhost":           "localhost",
	}
	for in, want := range cases {
		if got := registrableDomain(in); got != want {
			t.Fatalf("registrableDomain(%q)=%q，应 %q", in, got, want)
		}
	}
}
