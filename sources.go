package main

import (
	"encoding/json"
	"fmt"
	htmlpkg "html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------- 关键词数据源选择

// searchSourceOrder 关键词/分类搜索的固定兜底顺序；key 与前端 chips、任务 body sources 一致
var searchSourceOrder = []struct{ Key, Name string }{
	{"bing", "Bing"},
	{"google", "Google"},
	{"wallhaven", "Wallhaven"},
	{"openverse", "Openverse"},
	{"wikimedia", "Wikimedia Commons"},
}

// 数据源选择三态语义（sources []string 全仓统一，禁止再用 len(sources)==0 判断全部）：
//   - nil：字段缺失/旧任务未保存选择 => 全部已知源（兼容旧任务）
//   - 非 nil 空切片：显式空选，或显式选择里没有已知源 => 无源启用
//   - 非 nil 非空：只启用其中的已知源子集（规范化后按 searchSourceOrder 排）
//
// 未知 key 永远不启用：显式选择全是未知源时结果是无源启用，绝不回退全部；
// sourceEnabled 对未知 key 恒为 false（即使 sources=nil 表示全部已知源）。
// 序列化时 nil 与非 nil 空切片分别对应 JSON null 与 []，往返后三态不丢失。

// canonicalSourceKey 规范化单个数据源 key（去空白、转小写），并报告是否为已知源。
func canonicalSourceKey(raw string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(raw))
	for _, s := range searchSourceOrder {
		if s.Key == key {
			return key, true
		}
	}
	return key, false
}

// allSourceKeys 返回全部已知源 key（固定顺序的新切片，调用方修改不影响定义层）。
func allSourceKeys() []string {
	out := make([]string, 0, len(searchSourceOrder))
	for _, s := range searchSourceOrder {
		out = append(out, s.Key)
	}
	return out
}

// normalizeSources 规范化一次显式数据源选择：只留已知 key、大小写/空白不敏感、
// 去重、按固定兜底顺序排（与输入顺序无关）。
// 恒返回非 nil 切片：空输入/全未知返回非 nil 空切片=无源启用，不代表全部。
// 字段缺失场景不要直接调用本函数，应走 normalizeSourcesField/parseSourcesField。
func normalizeSources(raw []string) []string {
	want := map[string]bool{}
	for _, s := range raw {
		if key, known := canonicalSourceKey(s); known {
			want[key] = true
		}
	}
	out := make([]string, 0, len(want))
	for _, s := range searchSourceOrder {
		if want[s.Key] {
			out = append(out, s.Key)
		}
	}
	return out
}

// unknownSourceKeys 列出显式选择里的未知 key（规范化后去重、按首次出现顺序，
// 空白项忽略）；无未知时返回 nil。供调用方报错/记日志，规范化本身不因未知项失败：
// 已知子集照常保留，全未知则由 normalizeSources 给出无源启用。
func unknownSourceKeys(raw []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range raw {
		key, known := canonicalSourceKey(s)
		if key == "" || known || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

// normalizeSourcesField 按字段是否出现区分缺失与显式选择：
// present=false（字段缺失）返回 nil=全部已知源；present=true 返回规范化显式选择，
// 其中显式空数组/全未知返回非 nil 空切片=无源启用。
func normalizeSourcesField(raw []string, present bool) []string {
	if !present {
		return nil
	}
	return normalizeSources(raw)
}

// parseSourcesField 从任务 body 解析 sources 字段，供 buildCrawlOpts 等入口接线：
//   - 字段缺失或值为 JSON null：返回 nil, nil（未设置=全部已知源，与 depth 缺失口径一致）
//   - []any/[]string：规范化显式选择；[]/全未知返回非 nil 空切片=无源启用
//   - string：按逗号拆分后规范化（如 "bing,google"；空字符串=显式空选）
//   - 其它类型或数组含非字符串元素：返回非 nil 空切片与 error（失败关闭：
//     即使调用方漏查 error 也只是无源启用，显式畸形值绝不回退全部启用）
func parseSourcesField(body map[string]any) ([]string, error) {
	raw, present := body["sources"]
	if !present || raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case []any:
		picked := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return []string{}, fmt.Errorf("sources[%d] 必须是字符串", i)
			}
			picked = append(picked, s)
		}
		return normalizeSources(picked), nil
	case []string:
		return normalizeSources(v), nil
	case string:
		return normalizeSources(strings.Split(v, ",")), nil
	default:
		return []string{}, fmt.Errorf("sources 必须是字符串数组")
	}
}

// enabledSourceKeys 把三态选择解析为实际启用的已知源清单（固定顺序）：
// nil=全部已知源，非 nil 空=无源，子集=规范化子集。恒返回非 nil 切片。
func enabledSourceKeys(sources []string) []string {
	if sources == nil {
		return allSourceKeys()
	}
	return normalizeSources(sources)
}

// sourceEnabled 判断某个源在三态选择下是否启用：未知 key 恒 false；
// sources=nil（字段缺失）时全部已知源启用；非 nil 时只启用所选子集，
// 显式空选无源启用。sources 与 key 都做规范化，未清洗的直传值同样可用。
func sourceEnabled(sources []string, key string) bool {
	canonical, known := canonicalSourceKey(key)
	if !known {
		return false
	}
	if sources == nil {
		return true
	}
	for _, s := range sources {
		if k, ok := canonicalSourceKey(s); ok && k == canonical {
			return true
		}
	}
	return false
}

// 采集模式 depth 哨兵：
// 0=当前页面，-1=当前页面+子链（从输入页递归同站子链），
// -2=选中页面（标签树勾选节点本身+同图集分页），
// -3=所有页面（从站点首页整站递归，采集时同时保留输入页）。
// 旧当前页面+子链1/2/3(1/2/3)并入当前页面+子链(-1)；
// 旧所有页面 depth=0+crawl_all=true 在 buildCrawlOpts/handleURLTags 映射为 -3。
const (
	depthCurrent  = 0
	depthSublink  = -1
	depthSelected = -2
	depthAll      = -3
)

// normalizeDepthValue 把内部 depth 归一到四档模式：
// 正数（旧子链1/2/3 及更大）与小于 -3 的旧值都并入子链不限深度。
func normalizeDepthValue(d int) int {
	switch {
	case d == depthCurrent, d == depthSelected, d == depthAll:
		return d
	default:
		return depthSublink
	}
}

// depthFollowsLinks 当前页面+子链/所有页面都递归跟进同站链接。
func depthFollowsLinks(depth int) bool {
	d := normalizeDepthValue(depth)
	return d == depthSublink || d == depthAll
}

// siteRootURL 返回网址所属站点首页；所有页面模式以它为整站入口。
func siteRootURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/"
}

// normalizeDepth 解析采集模式 depth。缺失/非法默认 -1（当前页面+子链）；
// -1/旧 1/2/3 映射 -1，0 当前页面，-2 选中页面，-3 所有页面；
// 字符串模式名同样映射。
func normalizeDepth(v any, present bool) int {
	if !present || v == nil {
		return depthSublink
	}
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case json.Number:
		parsed, err := n.Float64()
		if err != nil {
			return depthSublink
		}
		f = parsed
	case string:
		switch strings.TrimSpace(n) {
		case "current", "当前页面":
			return depthCurrent
		case "selected", "选中页面":
			return depthSelected
		case "sublink", "当前页面+子链":
			return depthSublink
		case "all", "所有页面":
			return depthAll
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil {
			return depthSublink
		}
		f = parsed
	default:
		return depthSublink
	}
	if f != float64(int(f)) {
		return depthSublink
	}
	return normalizeDepthValue(int(f))
}

// depthPageLimit 关键词数据源翻页上限：
// 当前页面+子链/所有页面返回 0=不限，翻到无新图为止；
// 当前页面/选中页面只采第 1 页。
func depthPageLimit(depth int) int {
	if depthFollowsLinks(depth) {
		return 0
	}
	return 1
}

// sourceCountReached 每词数量是否已凑够：count<=0 表示不限制（与任务 count=0
// 语义一致），永不算凑够、靠翻页无新图/页数上限停；count>0 时已选达到即停。
// 数据源循环禁止再写 len(results) < count，否则 count=0 会直接零结果。
func sourceCountReached(collected, count int) bool {
	return count > 0 && collected >= count
}

// sourceCountLabel 日志里的数量上限显示：不限制时显示「不限」，不显示 0/负数。
func sourceCountLabel(count int) string {
	if count <= 0 {
		return "不限"
	}
	return strconv.Itoa(count)
}

func depthModeName(depth int) string {
	switch normalizeDepthValue(depth) {
	case depthSelected:
		return "选中页面"
	case depthCurrent:
		return "当前页面"
	case depthAll:
		return "所有页面"
	default:
		return "当前页面+子链"
	}
}

// presetQuery 预设分类给通用搜索引擎用的搜索词：优先关键词，其次 Query，再其次 Q；
// 各级都去首尾空白，纯空白视为未填并继续回退，全空返回 ""。
func presetQuery(preset *Category, keyword string) string {
	if q := strings.TrimSpace(keyword); q != "" {
		return q
	}
	if preset != nil {
		if q := strings.TrimSpace(preset.Query); q != "" {
			return q
		}
		return strings.TrimSpace(preset.Q)
	}
	return ""
}

// ---------------------------------------------------------------- Bing 图片

var (
	bingMAttrRe  = regexp.MustCompile(`(?is)\bm\s*=\s*"([^"]*)"|\bm\s*=\s*'([^']*)'`)
	bingSizeRe   = regexp.MustCompile(`(\d{3,5})\s*[x×]\s*(\d{3,5})`)
	bingBlockSep = `class="iusc"`
)

type bingHit struct {
	URL    string
	Width  int
	Height int
	Known  bool
}

// parseBingImages 解析 Bing images/async 返回 HTML：
// 每张图是 <a class="iusc" m="{&quot;murl&quot;:&quot;原图&quot;,...}">，
// 宽高在同块的 img_info 文本里（形如 1920 x 1080），有就带上供清晰度过滤。
func parseBingImages(htmlText string) []bingHit {
	var hits []bingHit
	seen := map[string]bool{}
	blocks := strings.Split(htmlText, bingBlockSep)
	for i, block := range blocks {
		if i == 0 && len(blocks) > 1 {
			continue // 首块是第一张图之前的页面头
		}
		m := bingMAttrRe.FindStringSubmatch(block)
		if m == nil {
			continue
		}
		raw := m[1]
		if raw == "" {
			raw = m[2]
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(htmlpkg.UnescapeString(raw)), &meta); err != nil {
			continue
		}
		murl, _ := meta["murl"].(string)
		murl = strings.TrimSpace(htmlpkg.UnescapeString(murl))
		if murl == "" || seen[murl] {
			continue
		}
		if u, err := url.Parse(murl); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		seen[murl] = true
		hit := bingHit{URL: murl}
		if sm := bingSizeRe.FindStringSubmatch(block); sm != nil {
			hit.Width, _ = strconv.Atoi(sm[1])
			hit.Height, _ = strconv.Atoi(sm[2])
			hit.Known = hit.Width > 0 && hit.Height > 0
		}
		hits = append(hits, hit)
	}
	return hits
}

// bingBlocked 判断是否撞上风控/验证页（无结果时才看，避免误判正常页）
func bingBlocked(htmlText string) bool {
	lower := strings.ToLower(htmlText)
	for _, marker := range []string{"captcha", "verify you are human", "unusual traffic", "请完成验证", "异常流量"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func bingImages(task *Task, preset *Category, keyword string, count, minSizeKB, depth int, log func(string), tiers map[int]bool, onFound foundFunc) ([]imgItem, error) {
	q := presetQuery(preset, keyword)
	if q == "" {
		return nil, fmt.Errorf("无搜索词")
	}
	var results []imgItem
	seen := map[string]bool{}
	maxPage := depthPageLimit(depth) // 0=不限
	const pageSize = 35
	for page := 0; !sourceCountReached(len(results), count) && (maxPage <= 0 || page < maxPage); page++ {
		if task != nil && task.isCancelled() {
			return results, nil
		}
		params := url.Values{
			"q": {q}, "first": {strconv.Itoa(page*pageSize + 1)},
			"count": {strconv.Itoa(pageSize)}, "mmasync": {"1"},
		}
		data, _, _, err := taskFetchFn(task, "https://www.bing.com/images/async?"+params.Encode(), "https://www.bing.com/", 20*time.Second, 0)
		if err != nil {
			return results, err
		}
		hits := parseBingImages(string(data))
		if len(hits) == 0 {
			if page == 0 {
				if bingBlocked(string(data)) {
					return results, fmt.Errorf("Bing 返回验证页（疑似风控）")
				}
				return results, fmt.Errorf("Bing 无结果")
			}
			break
		}
		pageStart := len(results)
		newOnPage := 0
		for _, hit := range hits {
			if seen[hit.URL] {
				continue
			}
			seen[hit.URL] = true
			newOnPage++
			if !resolutionOK(hit.Width, hit.Height, hit.Known, tiers) {
				continue
			}
			results = append(results, imgItem{URL: hit.URL, Referer: "https://www.bing.com/"})
			if sourceCountReached(len(results), count) {
				break
			}
		}
		newN := notifyFound(onFound, results[pageStart:])
		log(fmt.Sprintf("Bing 第 %d 页，已选 %d/%s（本页新图 %d）", page+1, len(results), sourceCountLabel(count), newN))
		if newOnPage == 0 {
			break // 整页都是见过的图，翻到底了
		}
	}
	return results, nil
}

// ---------------------------------------------------------------- Google 图片

var (
	// AF_initDataCallback 内嵌数据里的原图三元组：["原图URL",宽,高]
	googleTupleRe = regexp.MustCompile(`\["(https?://[^"]+)",(\d{2,5}),(\d{2,5})\]`)
	// 兜底：任意图片直链字符串
	googleImgURLRe = regexp.MustCompile(`"(https?://[^"\s]+\.(?:jpg|jpeg|png|webp)(?:\?[^"\s]*)?)"`)
)

type googleHit struct {
	URL    string
	Width  int
	Height int
	Known  bool
}

// googleExcludedHost 排除 Google 自身与缩略图域名，只留站外原图
func googleExcludedHost(host string) bool {
	host = strings.ToLower(host)
	if host == "encrypted-tbn0.gstatic.com" || strings.HasSuffix(host, ".gstatic.com") || host == "gstatic.com" {
		return true
	}
	if host == "google.com" || strings.HasSuffix(host, ".google.com") {
		return true
	}
	return false
}

// unescapeGoogleURL 还原内嵌数据里的 JSON 转义（\u0026、\/、&amp; 等）
func unescapeGoogleURL(s string) string {
	s = htmlpkg.UnescapeString(s)
	if unq, err := strconv.Unquote(`"` + strings.ReplaceAll(s, `"`, `\"`) + `"`); err == nil {
		s = unq
	}
	return strings.TrimSpace(s)
}

// parseGoogleImages 从 Google 图片搜索页内嵌数据提取原图：
// 先认 ["URL",宽,高] 三元组（带尺寸可过滤），再用图片直链正则兜底补漏。
func parseGoogleImages(htmlText string) []googleHit {
	var hits []googleHit
	seen := map[string]bool{}
	add := func(raw string, w, h int, known bool) {
		u := unescapeGoogleURL(raw)
		if u == "" || seen[u] {
			return
		}
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return
		}
		if googleExcludedHost(parsed.Hostname()) {
			return
		}
		seen[u] = true
		hits = append(hits, googleHit{URL: u, Width: w, Height: h, Known: known && w > 0 && h > 0})
	}
	for _, m := range googleTupleRe.FindAllStringSubmatch(htmlText, -1) {
		w, _ := strconv.Atoi(m[2])
		h, _ := strconv.Atoi(m[3])
		// 三元组里混着页面/站点链接：只认图片扩展名或带图片参数的
		lower := strings.ToLower(m[1])
		if !strings.Contains(lower, ".jpg") && !strings.Contains(lower, ".jpeg") &&
			!strings.Contains(lower, ".png") && !strings.Contains(lower, ".webp") &&
			!strings.Contains(lower, "image") {
			continue
		}
		add(m[1], w, h, true)
	}
	for _, m := range googleImgURLRe.FindAllStringSubmatch(htmlText, -1) {
		add(m[1], 0, 0, false)
	}
	return hits
}

// googleBlocked 判断是否撞上 consent/验证页
func googleBlocked(htmlText string) bool {
	lower := strings.ToLower(htmlText)
	for _, marker := range []string{"consent.google", "before you continue", "unusual traffic", "/sorry/", "请完成验证", "异常流量"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func googleImages(task *Task, preset *Category, keyword string, count, minSizeKB, depth int, log func(string), tiers map[int]bool, onFound foundFunc) ([]imgItem, error) {
	q := presetQuery(preset, keyword)
	if q == "" {
		return nil, fmt.Errorf("无搜索词")
	}
	var results []imgItem
	seen := map[string]bool{}
	maxPage := depthPageLimit(depth) // 0=不限
	for page := 0; !sourceCountReached(len(results), count) && (maxPage <= 0 || page < maxPage); page++ {
		if task != nil && task.isCancelled() {
			return results, nil
		}
		params := url.Values{"q": {q}, "udm": {"2"}, "hl": {"zh-CN"}}
		if page > 0 {
			params.Set("start", strconv.Itoa(page*100))
		}
		data, _, _, err := taskFetchFn(task, "https://www.google.com/search?"+params.Encode(), "https://www.google.com/", 20*time.Second, 0)
		if err != nil {
			return results, err
		}
		hits := parseGoogleImages(string(data))
		if len(hits) == 0 {
			if page == 0 {
				if googleBlocked(string(data)) {
					return results, fmt.Errorf("Google 返回 consent/验证页（疑似风控）")
				}
				return results, fmt.Errorf("Google 无结果")
			}
			break
		}
		pageStart := len(results)
		newOnPage := 0
		for _, hit := range hits {
			if seen[hit.URL] {
				continue
			}
			seen[hit.URL] = true
			newOnPage++
			if !resolutionOK(hit.Width, hit.Height, hit.Known, tiers) {
				continue
			}
			results = append(results, imgItem{URL: hit.URL, Referer: "https://www.google.com/"})
			if sourceCountReached(len(results), count) {
				break
			}
		}
		newN := notifyFound(onFound, results[pageStart:])
		log(fmt.Sprintf("Google 第 %d 页，已选 %d/%s（本页新图 %d）", page+1, len(results), sourceCountLabel(count), newN))
		if newOnPage == 0 {
			break
		}
	}
	return results, nil
}
