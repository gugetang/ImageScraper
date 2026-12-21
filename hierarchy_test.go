package main

import (
	"path/filepath"
	"testing"
)

// A级/B级/xx图集 三级文件夹：前端传祖先路径，本地与上传同层级
func TestHierarchyFolderLevels(t *testing.T) {
	// 勾 B 级：路径 A级/B级
	sub := selectedTagSub("https://www.xsnvshen.com/album/hd/", "高清套图/日系")
	if sub != "www.xsnvshen.com/高清套图/日系" {
		t.Fatalf("B级子目录应为 host/A/B，实际 %s", sub)
	}
	// 勾图集：祖先路径 A/B + Album 图集名 → host/A/B/xx图集
	dir := itemSaveDir("/data/images", sub, true, "王雨纯图集", true)
	want := filepath.Join("/data/images", "www.xsnvshen.com", "高清套图", "日系", "王雨纯图集")
	if dir != want {
		t.Fatalf("本地目录应为 %s，实际 %s", want, dir)
	}
	// 上传按标签：remote/A级/B级/xx图集
	cat, tag := tagModeCategoryTag(imgItem{URL: "https://img.xsnvshen.com/a/000.jpg", Album: "王雨纯图集"}, sub, true)
	if cat != "高清套图/日系" || tag != "王雨纯图集" {
		t.Fatalf("上传应为 高清套图/日系/王雨纯图集，实际 %s/%s", cat, tag)
	}
	// 无图集时上传 remote/A/B/站名
	cat, tag = tagModeCategoryTag(imgItem{URL: "https://img.xsnvshen.com/a/000.jpg"}, sub, true)
	if cat != "高清套图/日系" || tag != "xsnvshen" {
		t.Fatalf("无图集上传应为 高清套图/日系/xsnvshen，实际 %s/%s", cat, tag)
	}
	// 单级标签旧口径不变
	if got := selectedTagSub("https://www.xsnvshen.com/album/", "高清套图"); got != "www.xsnvshen.com/高清套图" {
		t.Fatalf("单级子目录实际 %s", got)
	}
	if got := selectedTagSub("https://www.xsnvshen.com/", "当前页面"); got != "www.xsnvshen.com" {
		t.Fatalf("当前页面子目录实际 %s", got)
	}
	// 路径段清洗：空段/当前页面段/非法字符不建层
	if got := selectedTagSub("https://www.xsnvshen.com/", "A级//当前页面/B:级"); got != "www.xsnvshen.com/A级/B_级" {
		t.Fatalf("清洗后子目录实际 %s", got)
	}
}
