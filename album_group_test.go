package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAlbumPages 模拟 xsnvshen 结构：标签列表页 -> 图集详情页(+分页) + 推荐图集
func fakeAlbumPages() func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
	pages := map[string]string{
		"https://www.xsnvshen.com/album/t108/": `<html><head><title>高清套图_秀色女神</title></head><body>
<img src="//img.xsnvshen.com/cover/1.jpg">
<a href="/album/23861">套图A</a><a href="/album/23862">推荐套图B</a></body></html>`,
		"https://www.xsnvshen.com/album/23861": `<html><head><title>王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出_秀色女神</title></head><body>
<h1>王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出</h1>
<img src="//img.xsnvshen.com/album/19702/23861/000.jpg">
<a href="/album/23861?p=2">2</a><a href="/album/23862">推荐</a></body></html>`,
		"https://www.xsnvshen.com/album/23861?p=2": `<html><head><title>王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出_秀色女神</title></head><body>
<h1>王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出</h1>
<img src="//img.xsnvshen.com/album/19702/23861/010.jpg"></body></html>`,
		"https://www.xsnvshen.com/album/23862": `<html><head><title>另一套图集_秀色女神</title></head><body>
<img src="//img.xsnvshen.com/album/19702/23862/000.jpg"></body></html>`,
	}
	return func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
}

func TestAlbumGrouping(t *testing.T) {
	forced := "www.xsnvshen.com/高清套图"
	items := collectFromURLFetch("https://www.xsnvshen.com/album/t108/", -1, 0, func(string) {}, nil, &forced, fakeAlbumPages())
	byURL := map[string]imgItem{}
	for _, it := range items {
		byURL[it.URL] = it
	}
	if len(items) != 4 {
		t.Fatalf("应采到 4 张，实际 %d: %+v", len(items), items)
	}
	albumA := "王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出"
	// 列表页封面归标签目录，不建图集子目录
	if it := byURL["https://img.xsnvshen.com/cover/1.jpg"]; it.Sub != forced || it.Album != "" {
		t.Fatalf("封面应归标签目录无图集层: %+v", it)
	}
	// 详情页与分页同图集名同目录
	for _, u := range []string{
		"https://img.xsnvshen.com/album/19702/23861/000.jpg",
		"https://img.xsnvshen.com/album/19702/23861/010.jpg",
	} {
		if it := byURL[u]; it.Sub != forced || it.Album != albumA {
			t.Fatalf("%s 应归 %s/%s，实际 %+v", u, forced, albumA, it)
		}
	}
	// 推荐图集按自身标题另建目录（无 h1 用 title 去站名后缀）
	if it := byURL["https://img.xsnvshen.com/album/19702/23862/000.jpg"]; it.Album != "另一套图集" {
		t.Fatalf("推荐图集应另建目录，实际 %+v", it)
	}
	// 本地目录：分类/图集名
	dir := itemSaveDir("/data/images", forced, true, albumA, true)
	want := filepath.Join("/data/images", "www.xsnvshen.com", "高清套图", albumA)
	if dir != want {
		t.Fatalf("本地目录应为 %s，实际 %s", want, dir)
	}
	// 上传按标签模式：remote/{标签}/{网站}/{图集名}
	cat, tag := tagModeCategoryTag(byURL["https://img.xsnvshen.com/album/19702/23861/000.jpg"], forced, true)
	if cat != "高清套图" || tag != "img/"+albumA {
		t.Fatalf("上传分类应为 高清套图/img/%s，实际 %s/%s", albumA, cat, tag)
	}
}

func TestCleanAlbumName(t *testing.T) {
	cases := map[string]string{
		`a/b\c:d*e?f"g<h>i|j`:    "a b c d e f g h i j",
		"  多  空格  标题  ":          "多 空格 标题",
		"...点开头结尾...":            "点开头结尾",
		"图集名 第2页":                "图集名",
		"":                       "",
		"...":                    "",
		strings.Repeat("长", 100): strings.Repeat("长", 80),
	}
	for in, want := range cases {
		if got := cleanAlbumName(in); got != want {
			t.Fatalf("cleanAlbumName(%q)=%q，期望 %q", in, got, want)
		}
	}
	// h1 优先于 title；无标题回退空
	if got := extractAlbumName(`<title>标题_站名</title><h1><span>图集</span> 名</h1>`); got != "图集 名" {
		t.Fatalf("h1 优先失败: %q", got)
	}
	if got := extractAlbumName(`<title>王雨纯- 写真图_秀色女神</title>`); got != "王雨纯- 写真图" {
		t.Fatalf("title 去站名后缀失败: %q", got)
	}
	if got := extractAlbumName(`<html><body>无标题</body></html>`); got != "" {
		t.Fatalf("无标题应回退空: %q", got)
	}
}

// 当前页面模式（depth=0）：优先识别标题名称分组
func TestCurrentPageAlbumGrouping(t *testing.T) {
	forced := "www.xsnvshen.com/高清套图"
	// 数字 ID 详情页：只采当前页，归 标签/标题名，不跟分页/推荐
	items := collectFromURLFetch("https://www.xsnvshen.com/album/23861", 0, 0, func(string) {}, nil, &forced, fakeAlbumPages())
	if len(items) != 1 {
		t.Fatalf("当前页面应只采 1 张，实际 %d: %+v", len(items), items)
	}
	albumA := "王雨纯- [BoLoli波萝社新刊]高清写真图 BOL.102 野外露出"
	if items[0].Sub != forced || items[0].Album != albumA {
		t.Fatalf("当前页面详情页应归 %s/%s，实际 %+v", forced, albumA, items[0])
	}
	// 列表页：不建图集层，封面归标签目录
	items = collectFromURLFetch("https://www.xsnvshen.com/album/t108/", 0, 0, func(string) {}, nil, &forced, fakeAlbumPages())
	if len(items) != 1 || items[0].Album != "" {
		t.Fatalf("当前页面列表页不应建图集层，实际 %+v", items)
	}
	// slug 型详情页（末段非数字）：有 h1 按标题分组；无 h1 不建
	pages := map[string]string{
		"https://example.com/album/wang-yuchun/": `<html><head><title>王雨纯写真_示例站</title></head><body><h1>王雨纯写真</h1><img src="/a/000.jpg"></body></html>`,
		"https://example.com/album/no-title/":    `<html><head><title>无标题页_示例站</title></head><body><img src="/a/001.jpg"></body></html>`,
		"https://example.com/album/":             `<html><head><title>图集列表_示例站</title></head><body><h1>图集列表</h1><img src="/a/cover.jpg"></body></html>`,
	}
	fetch := func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		body, ok := pages[rawURL]
		if !ok {
			return nil, "", "", fmt.Errorf("404 %s", rawURL)
		}
		return []byte(body), "text/html", rawURL, nil
	}
	items = collectFromURLFetch("https://example.com/album/wang-yuchun/", 0, 0, func(string) {}, nil, &forced, fetch)
	if len(items) != 1 || items[0].Album != "王雨纯写真" {
		t.Fatalf("slug 详情页应按 h1 分组，实际 %+v", items)
	}
	items = collectFromURLFetch("https://example.com/album/no-title/", 0, 0, func(string) {}, nil, &forced, fetch)
	if len(items) != 1 || items[0].Album != "" {
		t.Fatalf("无 h1 不应建图集层，实际 %+v", items)
	}
	items = collectFromURLFetch("https://example.com/album/", 0, 0, func(string) {}, nil, &forced, fetch)
	if len(items) != 1 || items[0].Album != "" {
		t.Fatalf("列表页有 h1 也不应建图集层，实际 %+v", items)
	}
}
