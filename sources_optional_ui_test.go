package main

import (
	"strings"
	"testing"
)

// 数据源不是必选项：用户可以全部取消，只采手动填写的网址。
// 只有选了默认关键词且没有手动网址时，空数据源才需要拦截提示。
func TestSourcesCanAllBeUncheckedForManualURLs(t *testing.T) {
	if strings.Contains(uiHTML, "至少保留一个数据源") {
		t.Fatal("ui.html 不应强制至少保留一个数据源")
	}
	for _, want := range []string{
		"if(curSources.has(key))curSources.delete(key);else curSources.add(key);",
		"curSources.size===0&&!(Array.isArray(body.urls)&&body.urls.length)",
	} {
		if !strings.Contains(uiHTML, want) {
			t.Fatalf("ui.html 缺少数据源可全取消逻辑: %s", want)
		}
	}
}
