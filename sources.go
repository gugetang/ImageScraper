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

// normalizeSources 清洗前端传来的 sources：只留已知 key、去重、按固定顺序排；
// 空/全未知返回 nil，代表全部源（兼容旧任务与未选场景）。
func normalizeSources(raw []string) []string {
	want := map[string]bool{}
	for _, s := range raw {
		want[strings.ToLower(strings.TrimSpace(s))] = true
	}
	var out []string
	for _, s := range searchSourceOrder {
		if want[s.Key] {
			out = append(out, s.Key)
		}
	}
	return out
}

// sourceEnabled sources 为空=全部启用；否则只启用所选
func sourceEnabled(sources []string, key string) bool {
	if len(sources) == 0 {
		return true
	}
	for _, s := range sources {
		if s == key {
			return true
		}
	}
	return false
}

// 采集模式 depth 哨兵（Lang 2026-12-21 合并）：
// 0=当前页面，-1=当前页面+子链（不限深度，递归到底），
// -2=选中页面（标签树勾选节点本身+同图集分页）。
// 旧模式兼容映射：所有页面(-1/crawl_all)与当前页面+子链1/2/3(1/2/3)
// 一律并入当前页面+子链(-1)。
const (
	depthCurrent  = 0
	depthSublink  = -1
	depthSelected = -2
)

// normalizeDepthValue 把内部 depth 归一到三档模式：
// 正数（旧子链1/2/3 及更大）与小于 -2 的旧值都并入子链不限深度。
func normalizeDepthValue(d int) int {
	switch {
	case d == depthCurrent, d == depthSelected:
		return d
	default:
		return depthSublink
	}
}

// normalizeDepth 解析采集模式 depth。缺失/非法默认 -1（当前页面+子链）；
// 旧值 -1/1/2/3 映射 -1，0 当前页面，-2 选中页面；
// 字符串模式名（新旧）同样映射。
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
		case "sublink", "all", "当前页面+子链", "所有页面":
			return depthSublink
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
// 当前页面+子链（-1，含旧所有页面/子链1~3）返回 0=不限，翻到无新图为止；
// 当前页面/选中页面只采第 1 页。
func depthPageLimit(depth int) int {
	if normalizeDepthValue(depth) == depthSublink {
		return 0
	}
	return 1
}

func depthModeName(depth int) string {
	switch normalizeDepthValue(depth) {
	case depthSelected:
		return "选中页面"
	case depthCurrent:
		return "当前页面"
	default:
		return "当前页面+子链"
	}
}

// presetQuery 预设分类给通用搜索引擎用的搜索词：优先 Query，其次 Q
func presetQuery(preset *Category, keyword string) string {
	if keyword != "" {
		return keyword
	}
	if preset != nil {
		if preset.Query != "" {
			return preset.Query
		}
		return preset.Q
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
	for page := 0; len(results) < count && (maxPage <= 0 || page < maxPage); page++ {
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
			if len(results) >= count {
				break
			}
		}
		newN := notifyFound(onFound, results[pageStart:])
		log(fmt.Sprintf("Bing 第 %d 页，已选 %d/%d（本页新图 %d）", page+1, len(results), count, newN))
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
	for page := 0; len(results) < count && (maxPage <= 0 || page < maxPage); page++ {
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
			if len(results) >= count {
				break
			}
		}
		newN := notifyFound(onFound, results[pageStart:])
		log(fmt.Sprintf("Google 第 %d 页，已选 %d/%d（本页新图 %d）", page+1, len(results), count, newN))
		if newOnPage == 0 {
			break
		}
	}
	return results, nil
}
