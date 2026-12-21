package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 数据源定义层：固定顺序、key 规范、allSourceKeys 副本隔离
func TestSourceOrderDefinition(t *testing.T) {
	wantKeys := []string{"bing", "google", "wallhaven", "openverse", "wikimedia"}
	wantNames := []string{"Bing", "Google", "Wallhaven", "Openverse", "Wikimedia Commons"}
	if len(searchSourceOrder) != len(wantKeys) {
		t.Fatalf("数据源数量=%d want %d", len(searchSourceOrder), len(wantKeys))
	}
	seen := map[string]bool{}
	for i, s := range searchSourceOrder {
		if s.Key != wantKeys[i] || s.Name != wantNames[i] {
			t.Errorf("searchSourceOrder[%d]=%+v want {%s %s}", i, s, wantKeys[i], wantNames[i])
		}
		if s.Key != strings.ToLower(strings.TrimSpace(s.Key)) || s.Key == "" || seen[s.Key] {
			t.Errorf("数据源 key 不规范或重复: %q", s.Key)
		}
		seen[s.Key] = true
	}
	keys := allSourceKeys()
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Errorf("allSourceKeys=%v want %v", keys, wantKeys)
	}
	keys[0] = "mutated"
	if allSourceKeys()[0] != "bing" || searchSourceOrder[0].Key != "bing" {
		t.Error("allSourceKeys 应返回副本，修改不应污染定义层")
	}
}

// 顺序/子集规范化：输入顺序无关、去重、大小写/空白不敏感、幂等
func TestNormalizeSourcesCanonicalSubset(t *testing.T) {
	cases := []struct {
		raw  []string
		want []string
	}{
		{[]string{"wikimedia", "openverse", "wallhaven", "google", "bing"},
			[]string{"bing", "google", "wallhaven", "openverse", "wikimedia"}},
		{[]string{"wikimedia", "bing"}, []string{"bing", "wikimedia"}},
		{[]string{"bing", "wikimedia"}, []string{"bing", "wikimedia"}},
		{[]string{" GOOGLE ", "google", "Google", "bing", "BING"}, []string{"bing", "google"}},
		{[]string{"", "  ", "openverse", "bogus", "openverse"}, []string{"openverse"}},
		{[]string{"wallhaven"}, []string{"wallhaven"}},
	}
	for _, c := range cases {
		got := normalizeSources(c.raw)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("normalizeSources(%v)=%v want %v", c.raw, got, c.want)
		}
		if again := normalizeSources(got); !reflect.DeepEqual(again, got) {
			t.Errorf("normalizeSources 不幂等: %v -> %v", got, again)
		}
	}
}

// 三态语义：nil=缺失全部已知源，非 nil 空=显式空选无源，子集只启用子集
func TestSourcesThreeStateSemantics(t *testing.T) {
	if got := normalizeSourcesField(nil, false); got != nil {
		t.Errorf("字段缺失应返回 nil=全部已知源, got %v", got)
	}
	if got := normalizeSourcesField([]string{"bing"}, false); got != nil {
		t.Errorf("present=false 应忽略 raw 返回 nil, got %v", got)
	}
	for _, raw := range [][]string{nil, {}, {"bogus"}} {
		if got := normalizeSourcesField(raw, true); got == nil || len(got) != 0 {
			t.Errorf("显式选择 %v 应为非 nil 空=无源启用, got %v", raw, got)
		}
	}
	if got := normalizeSourcesField([]string{"google", "bing"}, true); !reflect.DeepEqual(got, []string{"bing", "google"}) {
		t.Errorf("显式子集规范化错误: %v", got)
	}

	all := []string{"bing", "google", "wallhaven", "openverse", "wikimedia"}
	if got := enabledSourceKeys(nil); !reflect.DeepEqual(got, all) {
		t.Errorf("enabledSourceKeys(nil)=%v want 全部 %v", got, all)
	}
	if got := enabledSourceKeys([]string{}); got == nil || len(got) != 0 {
		t.Errorf("enabledSourceKeys(显式空)=%v want 非 nil 空", got)
	}
	if got := enabledSourceKeys([]string{"wikimedia", "Bing", "bogus"}); !reflect.DeepEqual(got, []string{"bing", "wikimedia"}) {
		t.Errorf("enabledSourceKeys(子集)=%v", got)
	}

	enabledCases := []struct {
		sources []string
		key     string
		want    bool
	}{
		{nil, "bing", true},
		{nil, "wikimedia", true},
		{nil, "bogus", false}, // 全部=全部已知源，未知 key 不启用
		{nil, "", false},
		{[]string{}, "bing", false}, // 显式空选无源启用
		{[]string{"bogus"}, "bing", false},
		{[]string{"bogus"}, "bogus", false},
		{[]string{"bing"}, "google", false},
		{[]string{" Bing "}, "BING", true}, // 未清洗直传同样规范化
		{[]string{"google", "bing"}, "google", true},
	}
	for _, c := range enabledCases {
		if got := sourceEnabled(c.sources, c.key); got != c.want {
			t.Errorf("sourceEnabled(%v,%q)=%v want %v", c.sources, c.key, got, c.want)
		}
	}
}

// parseSourcesField：缺失/null 与显式空区分，畸形值失败关闭不回退全部
func TestParseSourcesField(t *testing.T) {
	okCases := []struct {
		body map[string]any
		want []string // nil 表示字段缺失=全部已知源
	}{
		{map[string]any{}, nil},
		{nil, nil},
		{map[string]any{"sources": nil}, nil}, // JSON null=未设置，与 depth 缺失口径一致
		{map[string]any{"sources": []any{}}, []string{}},
		{map[string]any{"sources": []any{"bogus", "nope"}}, []string{}},
		{map[string]any{"sources": []any{"google", "Bing", "bogus", "bing"}}, []string{"bing", "google"}},
		{map[string]any{"sources": []string{"wikimedia", "bing"}}, []string{"bing", "wikimedia"}},
		{map[string]any{"sources": []string{}}, []string{}},
		{map[string]any{"sources": "bing, google"}, []string{"bing", "google"}},
		{map[string]any{"sources": "wallhaven"}, []string{"wallhaven"}},
		{map[string]any{"sources": ""}, []string{}},
		{map[string]any{"sources": "bogus"}, []string{}},
	}
	for _, c := range okCases {
		got, err := parseSourcesField(c.body)
		if err != nil {
			t.Errorf("parseSourcesField(%v) err=%v", c.body, err)
			continue
		}
		if c.want == nil {
			if got != nil {
				t.Errorf("parseSourcesField(%v)=%v want nil=全部已知源", c.body, got)
			}
		} else if got == nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseSourcesField(%v)=%v want %v（非 nil）", c.body, got, c.want)
		}
	}
	for _, body := range []map[string]any{
		{"sources": float64(1)},
		{"sources": true},
		{"sources": map[string]any{"bing": true}},
		{"sources": []any{"bing", float64(2)}},
		{"sources": []any{nil}},
	} {
		got, err := parseSourcesField(body)
		if err == nil {
			t.Errorf("parseSourcesField(%v) 应报错", body)
		}
		if got == nil || len(got) != 0 {
			t.Errorf("畸形 sources 应失败关闭为非 nil 空, got %v", got)
		}
	}
}

func TestUnknownSourceKeys(t *testing.T) {
	got := unknownSourceKeys([]string{"bing", " Bogus ", "bogus", "", "nope", "GOOGLE"})
	if !reflect.DeepEqual(got, []string{"bogus", "nope"}) {
		t.Errorf("unknownSourceKeys=%v want [bogus nope]", got)
	}
	if got := unknownSourceKeys([]string{"bing", "google"}); got != nil {
		t.Errorf("无未知应返回 nil, got %v", got)
	}
	if got := unknownSourceKeys(nil); got != nil {
		t.Errorf("空输入应返回 nil, got %v", got)
	}
}

// 三态经 JSON 往返不丢失：nil<->null，非 nil 空<->[]
func TestSourcesJSONRoundTripThreeState(t *testing.T) {
	roundTrip := func(in []string) []string {
		data, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := roundTrip(nil); got != nil {
		t.Errorf("nil 往返后应仍为 nil=全部已知源, got %v", got)
	}
	if got := roundTrip([]string{}); got == nil || len(got) != 0 {
		t.Errorf("显式空往返后应仍为非 nil 空=无源启用, got %v", got)
	}
	if got := roundTrip(normalizeSources([]string{"google", "bing"})); !reflect.DeepEqual(got, []string{"bing", "google"}) {
		t.Errorf("子集往返错误: %v", got)
	}
}

// 显式空选/全未知时采集链不发任何请求；子集仍按固定兜底顺序
func TestCollectFromCategoryExplicitEmptySources(t *testing.T) {
	old := taskFetchFn
	defer func() { taskFetchFn = old }()
	var requested []string
	taskFetchFn = func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		requested = append(requested, rawURL)
		if strings.Contains(rawURL, "bing.com") {
			return []byte(bingFixture), "text/html", rawURL, nil
		}
		return []byte(`{}`), "application/json", rawURL, nil
	}
	log := func(string) {}
	for _, sources := range [][]string{{}, normalizeSources([]string{"bogus"})} {
		requested = nil
		results := collectFromCategory(nil, nil, "cat", "", 5, 0, -1, log, nil, nil, sources)
		if len(results) != 0 || len(requested) != 0 {
			t.Errorf("显式空选 sources=%v 不应请求任何源, results=%d requested=%v", sources, len(results), requested)
		}
	}
	// 输入顺序 google,bing 也不改变固定兜底顺序：Bing 先行且够数即停
	requested = nil
	results := collectFromCategory(nil, nil, "cat", "", 2, 0, -1, log, nil, nil, normalizeSources([]string{"google", "bing"}))
	if len(results) != 2 || len(requested) != 1 || !strings.Contains(requested[0], "bing.com") {
		t.Errorf("子集应按固定顺序 Bing 先行, results=%d requested=%v", len(results), requested)
	}
}

// 数量辅助：count<=0 不限制，count>0 达到即停
func TestSourceCountReachedAndLabel(t *testing.T) {
	cases := []struct {
		collected, count int
		want             bool
	}{
		{0, 0, false}, {100, 0, false}, {100, -1, false},
		{0, 5, false}, {4, 5, false}, {5, 5, true}, {6, 5, true},
	}
	for _, c := range cases {
		if got := sourceCountReached(c.collected, c.count); got != c.want {
			t.Errorf("sourceCountReached(%d,%d)=%v want %v", c.collected, c.count, got, c.want)
		}
	}
	if sourceCountLabel(0) != "不限" || sourceCountLabel(-3) != "不限" || sourceCountLabel(5) != "5" {
		t.Error("sourceCountLabel 错误")
	}
}

// count=0/负数=不限制：Bing/Google 不应直接零结果，翻页靠无新图/页数上限停
func TestBingGoogleCountZeroUnlimited(t *testing.T) {
	old := taskFetchFn
	defer func() { taskFetchFn = old }()
	var requested []string
	taskFetchFn = func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
		requested = append(requested, rawURL)
		if strings.Contains(rawURL, "bing.com") {
			return []byte(bingFixture), "text/html", rawURL, nil
		}
		return []byte(googleFixture), "text/html", rawURL, nil
	}
	log := func(string) {}
	// 当前页面只采 1 页，count=0 仍应拿到整页 3 张
	results, err := bingImages(nil, nil, "cat", 0, 0, depthCurrent, log, nil, nil)
	if err != nil || len(results) != 3 || len(requested) != 1 {
		t.Errorf("Bing count=0 当前页面: results=%d requested=%d err=%v", len(results), len(requested), err)
	}
	// 子链不限翻页：count=0 翻到整页重复才停（2 页），不无限循环
	requested = nil
	results, err = bingImages(nil, nil, "cat", 0, 0, depthSublink, log, nil, nil)
	if err != nil || len(results) != 3 || len(requested) != 2 {
		t.Errorf("Bing count=0 子链: results=%d requested=%d err=%v", len(results), len(requested), err)
	}
	// 所有页面 depth=-3 同样不限翻页
	requested = nil
	results, err = bingImages(nil, nil, "cat", -1, 0, depthAll, log, nil, nil)
	if err != nil || len(results) != 3 || len(requested) != 2 {
		t.Errorf("Bing count=-1 所有页面: results=%d requested=%d err=%v", len(results), len(requested), err)
	}
	requested = nil
	results, err = googleImages(nil, nil, "cat", 0, 0, depthCurrent, log, nil, nil)
	if err != nil || len(results) != 3 || len(requested) != 1 {
		t.Errorf("Google count=0 当前页面: results=%d requested=%d err=%v", len(results), len(requested), err)
	}
	// 显式 count 仍封顶
	requested = nil
	results, err = bingImages(nil, nil, "cat", 2, 0, depthSublink, log, nil, nil)
	if err != nil || len(results) != 2 || len(requested) != 1 {
		t.Errorf("Bing count=2 应封顶: results=%d requested=%d err=%v", len(results), len(requested), err)
	}
}

// 翻页上限：当前/选中只采第 1 页，子链/所有页面不限，旧值映射不变
func TestDepthPageLimitTable(t *testing.T) {
	cases := map[int]int{
		depthCurrent: 1, depthSelected: 1,
		depthSublink: 0, depthAll: 0,
		1: 0, 2: 0, 3: 0, 99: 0, // 旧子链深度并入子链不限翻页
		-4: 0, -100: 0, // 未知负值回退默认子链
	}
	for depth, want := range cases {
		if got := depthPageLimit(depth); got != want {
			t.Errorf("depthPageLimit(%d)=%d want %d", depth, got, want)
		}
	}
	if !depthFollowsLinks(depthAll) || !depthFollowsLinks(depthSublink) ||
		depthFollowsLinks(depthCurrent) || depthFollowsLinks(depthSelected) {
		t.Error("depthFollowsLinks 错误")
	}
	if normalizeDepthValue(depthAll) != depthAll || normalizeDepth("all", true) != depthAll ||
		normalizeDepth("所有页面", true) != depthAll || normalizeDepth(float64(-3), true) != depthAll {
		t.Error("所有页面 depth=-3 映射被破坏")
	}
}

func TestPresetQueryTrimFallback(t *testing.T) {
	preset := &Category{Query: "  query term ", Q: " q term "}
	if got := presetQuery(preset, "  cat "); got != "cat" {
		t.Errorf("关键词应优先且去空白: %q", got)
	}
	if got := presetQuery(preset, "   "); got != "query term" {
		t.Errorf("纯空白关键词应回退 Query: %q", got)
	}
	if got := presetQuery(&Category{Query: " ", Q: " q term "}, ""); got != "q term" {
		t.Errorf("纯空白 Query 应回退 Q: %q", got)
	}
	if got := presetQuery(&Category{}, ""); got != "" {
		t.Errorf("全空应返回空: %q", got)
	}
	if got := presetQuery(nil, ""); got != "" {
		t.Errorf("无预设无关键词应返回空: %q", got)
	}
}

// 默认关键词以代码 categories 为准（46 个）：钉住准确名单供 README 同步
func TestDefaultCategoryNamesForREADME(t *testing.T) {
	want := []string{
		"美女", "帅哥", "cosplay", "汉服", "旗袍", "泳装", "日系写真", "韩系写真",
		"明星", "模特", "JK制服", "婚纱", "街拍", "健身", "手机壁纸", "电脑壁纸",
		"精选壁纸", "风景", "日落", "星空", "夜景", "樱花", "海滩", "山川",
		"湖泊", "森林", "海洋", "雪景", "秋叶", "极光", "沙漠", "雨景",
		"城市", "建筑", "街景", "乡村", "太空", "动漫", "水墨", "油画",
		"插画", "像素艺术", "科幻", "复古", "极简", "3D渲染",
	}
	if len(categories) != len(want) {
		t.Fatalf("默认关键词数量=%d want %d", len(categories), len(want))
	}
	for i, c := range categories {
		if c.Name != want[i] {
			t.Errorf("categories[%d]=%s(%s) want %s", i, c.Name, c.Key, want[i])
		}
	}
}
