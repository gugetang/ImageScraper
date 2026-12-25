package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed web/ui.html
var uiHTML string

//go:embed web/login.html
var loginHTML string

//go:embed web/register.html
var registerHTML string

// ---------------------------------------------------------------- 参数解析

type crawlOpts struct {
	Count, URLCount, Depth, MinSizeKB, MaxSizeKB, RetryCount int
	Upload, TestOnly, CrawlAll, URLParallel                  bool
	Sorting, Keyword, Subdir, SaveDir, ClassifyMode          string
	Categories, URLs, Sources                                []string
	URLTagSubs                                               map[string]string // 选中一级标签: 网址 -> 强制保存子目录(host/标签名, 当前页面为 host)
	Tiers                                                    map[int]bool
	AllowedExts                                              map[string]bool
	Orientations                                             map[string]bool
	Interval, FreqWindow, BanWait                            float64
	Proxy                                                    string
	FreqLimit                                                int
}

func parseInterval(v any) float64 {
	f := num(v)
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0
	}
	if f > 7*86400 {
		return 7 * 86400
	}
	return f
}

var freqRe = regexp.MustCompile(`^\s*(\d+(?:\.\d+)?)\s*s?\s*/\s*(\d+)\s*(?:次)?\s*$`)

func parseFreq(v any) (float64, int) {
	s, _ := v.(string)
	m := freqRe.FindStringSubmatch(s)
	if m == nil {
		return 0, 0
	}
	window, _ := strconv.ParseFloat(m[1], 64)
	count, _ := strconv.Atoi(m[2])
	if window <= 0 || count <= 0 {
		return 0, 0
	}
	if window > 86400 {
		window = 86400
	}
	if count > 10000 {
		count = 10000
	}
	return window, count
}

const maxTitleRunes = 60

// truncateTitle 任务标题封顶(按字数), 旧任务长标题展示时同样截断
func truncateTitle(title string) string {
	r := []rune(strings.TrimSpace(title))
	if len(r) <= maxTitleRunes {
		return string(r)
	}
	return string(r[:maxTitleRunes-1]) + "…"
}

// displayHostMain 域名显示主名：去 http/https、www、端口和后缀，只留站点主名
func displayHostMain(host string) string {
	host = strings.TrimSpace(strings.ToLower(host))
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	host = strings.Split(host, "/")[0]
	host = strings.Split(host, ":")[0]
	host = strings.TrimPrefix(host, "www.")
	parts := strings.Split(host, ".")
	if len(parts) == 0 {
		return host
	}
	return parts[0]
}

// selectedTagSub 选中标签对应的保存子目录：前端传完整祖先路径 A级/B级，
// 保存为 host/A级/B级（图集名再由 Album 分一层，即 host/A级/B级/xx图集），
// 像电脑文件夹层级。「当前页面」/空名只归 host。多网址时名字带 "host · " 前缀，先剥掉。
func selectedTagSub(pageURL, name string) string {
	host := ""
	if u, err := url.Parse(pageURL); err == nil {
		host = u.Host
	}
	name = strings.TrimSpace(name)
	if host != "" {
		name = strings.TrimPrefix(name, host+" · ")
		name = strings.TrimPrefix(name, displayHostMain(host)+" · ")
	}
	var segs []string
	for _, seg := range strings.Split(name, "/") {
		seg = strings.TrimSpace(seg)
		if host != "" {
			seg = strings.TrimPrefix(seg, host+" · ")
			seg = strings.TrimPrefix(seg, displayHostMain(host)+" · ")
		}
		cleaned := cleanTag(seg)
		if cleaned == "" || cleaned == "当前页面" || cleaned == host {
			continue
		}
		segs = append(segs, cleaned)
	}
	if len(segs) == 0 {
		return host
	}
	if host == "" {
		return strings.Join(segs, "/")
	}
	return host + "/" + strings.Join(segs, "/")
}

func buildCrawlOpts(body map[string]any) (*crawlOpts, string, string) {
	parseLimit := func(key string, def int) int {
		v, ok := body[key]
		if !ok {
			return def
		}
		max := 10000000
		if key == "min_size_kb" || key == "max_size_kb" {
			max = 1024 * 1024 * 1024 // 1TB in KB
		}
		return boundedInt(v, max)
	}
	cfgMu.RLock()
	olEnabled := true
	var olAutoUpload bool
	if cfg != nil {
		if v, ok := cfg.OpenList["enabled"].(bool); ok {
			olEnabled = v
		}
		olAutoUpload, _ = cfg.OpenList["auto_upload"].(bool)
	}
	cfgMu.RUnlock()
	testOnly, _ := body["test_only"].(bool)
	opts := &crawlOpts{
		Count: parseLimit("count", 0), URLCount: parseLimit("url_count", 0),
		MinSizeKB: parseLimit("min_size_kb", 0), MaxSizeKB: parseLimit("max_size_kb", 0),
		Upload: olEnabled && olAutoUpload && !testOnly, TestOnly: testOnly,
		Sorting: str(body["sorting"]), CrawlAll: boolOf(body["crawl_all"]),
		URLParallel: boolOf(body["url_parallel"]),
		Tiers:       map[int]bool{}, Orientations: map[string]bool{},
	}
	if opts.Sorting == "relevance" {
		opts.Sorting = "" // 旧「相关」并入综合
	}
	opts.ClassifyMode = normalizeClassifyMode(str(body["classify_mode"]))
	depthRaw, depthPresent := body["depth"]
	depthPresent = depthPresent && depthRaw != nil
	opts.Depth = normalizeDepth(depthRaw, depthPresent)
	if boolOf(body["selected_only"]) || opts.Depth == depthSelected {
		opts.Depth = depthSelected // 选中页面优先于 crawl_all
	} else if opts.CrawlAll && (!depthPresent || opts.Depth == depthCurrent) {
		opts.Depth = depthAll // 旧所有页面：无 depth 或 depth=0 且 crawl_all=true
	}
	// crawl_all 为兼容字段：当前页面+子链/所有页面恒 true，当前/选中页面恒 false；
	// 两者靠 depth=-1/-3 区分，旧任务 depth=-1+crawl_all 仍是当前页面+子链。
	opts.CrawlAll = depthFollowsLinks(opts.Depth)
	opts.RetryCount = boundedInt(body["retry_count"], 50)
	opts.FreqWindow, opts.FreqLimit = parseFreq(body["freq"])
	opts.Interval = parseInterval(body["interval"])
	opts.BanWait = num(body["ban_wait"])
	if math.IsNaN(opts.BanWait) || math.IsInf(opts.BanWait, 0) {
		opts.BanWait = 0
	}
	opts.Proxy = str(body["proxy"])
	if opts.Proxy == "__config__" {
		cfgMu.RLock()
		if cfg != nil {
			opts.Proxy = cfg.Proxy
		}
		cfgMu.RUnlock()
	} else if opts.Proxy == "__direct__" {
		opts.Proxy = ""
	}
	if opts.Proxy != "" {
		if pu, err := url.Parse(opts.Proxy); err != nil || pu.Host == "" ||
			(pu.Scheme != "http" && pu.Scheme != "https" && pu.Scheme != "socks5" && pu.Scheme != "socks5h") {
			return nil, "", "代理地址无效（需 http/https/socks5://主机:端口）"
		}
	}
	// 鉴黄开启但地址为空不能静默失效：建任务时明确报错
	cfgMu.RLock()
	if cfg != nil && boolOf(cfg.Filter["nsfw_enabled"]) && strings.TrimSpace(str(cfg.Filter["nsfw_api_url"])) == "" && !testOnly {
		cfgMu.RUnlock()
		return nil, "", "已开启鉴黄过滤但未填写鉴黄 API 地址，请填写或关闭鉴黄"
	}
	cfgMu.RUnlock()
	if opts.BanWait < 0 {
		opts.BanWait = 0 // 0=封禁不等，不回退默认
	}
	if opts.BanWait > 86400 {
		opts.BanWait = 86400
	}
	// 数量语义：count/url_count 为 0 = 不限制；全部采集模式都不兜底，
	// 显式值按原值生效，不封顶
	if opts.MinSizeKB > 0 && opts.MaxSizeKB > 0 && opts.MinSizeKB > opts.MaxSizeKB {
		return nil, "", "最小大小不能大于最大大小"
	}
	if raw, ok := body["orientations"].([]any); ok {
		for _, o := range raw {
			if s := str(o); s == "landscape" || s == "portrait" || s == "square" {
				opts.Orientations[s] = true
			}
		}
	}
	tierByValue := map[string]int{}
	for i, t := range resolutionTiers {
		tierByValue[fmt.Sprintf("%dx%d", t[0], t[1])] = i
	}
	if picked, ok := body["resolutions"].([]any); ok {
		for _, v := range picked {
			if i, ok := tierByValue[str(v)]; ok {
				opts.Tiers[i] = true
			}
		}
	} else if res := strings.ToLower(strings.TrimSpace(str(body["resolution"]))); res != "" {
		if i, ok := tierByValue[res]; ok {
			for j := i; j < len(resolutionTiers); j++ {
				opts.Tiers[j] = true
			}
		}
	}
	if ext := strings.TrimSpace(str(body["ext"])); ext != "" {
		opts.AllowedExts = map[string]bool{}
		for _, e := range strings.Split(ext, ",") {
			e = strings.TrimSpace(strings.ToLower(e))
			if e != "" {
				opts.AllowedExts["."+strings.TrimPrefix(e, ".")] = true
			}
		}
		if opts.AllowedExts[".jpg"] {
			opts.AllowedExts[".jpeg"] = true
		}
		if opts.AllowedExts[".tiff"] {
			opts.AllowedExts[".tif"] = true
		}
	}
	keyword := strings.TrimSpace(str(body["keyword"]))
	var keys []string
	if raw, ok := body["categories"].([]any); ok {
		for _, k := range raw {
			keys = append(keys, str(k))
		}
	} else if body["category"] != nil {
		keys = []string{str(body["category"])}
	}
	all := allCategories()
	var presets []Category
	seenKey := map[string]bool{}
	for _, k := range keys {
		if seenKey[k] {
			continue
		}
		seenKey[k] = true
		for _, c := range all {
			if c.Key == k {
				presets = append(presets, c)
				opts.Categories = append(opts.Categories, c.Key)
			}
		}
	}
	if rawVal, present := body["sources"]; present && rawVal != nil {
		raw, ok := rawVal.([]any)
		if !ok {
			if strs, ok2 := rawVal.([]string); ok2 {
				opts.Sources = normalizeSources(strs)
			} else {
				return nil, "", "sources 必须是数组"
			}
		} else {
			var picked []string
			for _, s := range raw {
				picked = append(picked, str(s))
			}
			// 显式空/全未知 => 非 nil 空切片=无源，绝不回退全部
			opts.Sources = normalizeSources(picked)
			if (keyword != "" || len(presets) > 0) && len(opts.URLs) == 0 && len(opts.Sources) == 0 {
				// URLs 尚未解析，此处不提前报错；解析后统一校验
			}
		}
	}
	opts.Keyword = keyword
	// crawl_all 是兼容字段，表示递归采集（当前页面+子链/所有页面），
	// 不能清掉勾选的分类/关键词；具体模式由 depth 区分。
	var rawLines []string
	switch raw := body["urls"].(type) {
	case []any:
		for _, v := range raw {
			rawLines = append(rawLines, str(v))
		}
	case string:
		rawLines = strings.Split(raw, "\n")
	}
	if len(rawLines) == 0 {
		rawLines = strings.Split(str(body["url"]), "\n")
	}
	// selected_tags 与 urls 一一对应（前端选中清单）；有此字段才强制标签文件夹，
	// 无此字段的普通网址采集保持页面自身标签命名。
	var selectedTags []string
	hasSelectedTags := false
	switch raw := body["selected_tags"].(type) {
	case []any:
		hasSelectedTags = true
		for _, v := range raw {
			selectedTags = append(selectedTags, str(v))
		}
	case []string:
		hasSelectedTags = true
		selectedTags = append(selectedTags, raw...)
	}
	if hasSelectedTags {
		opts.URLTagSubs = map[string]string{}
	}
	seen := map[string]bool{}
	for i, line := range rawLines {
		u := strings.TrimSpace(line)
		if u == "" {
			continue
		}
		if parsed, err := url.Parse(u); err != nil || parsed.Scheme == "" {
			u = "https://" + u
		} else if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return nil, "", "网址只支持 http/https：" + u
		}
		key := canonicalPageURL(u)
		if !seen[key] { // 网址数不限；scheme/www/尾斜杠/跟踪参数变体只保留首次
			seen[key] = true
			opts.URLs = append(opts.URLs, u)
			// 重复网址只保留首次出现的标签，与 urls 去重保持对齐；全部建映射不截断错位
			if hasSelectedTags && i < len(selectedTags) {
				opts.URLTagSubs[u] = selectedTagSub(u, selectedTags[i])
			}
		}
	}
	if keyword == "" && len(presets) == 0 && len(opts.URLs) == 0 {
		return nil, "", "请选择分类、填关键词或填网址"
	}
	if (keyword != "" || len(presets) > 0) && len(opts.URLs) == 0 && opts.Sources != nil && len(opts.Sources) == 0 {
		return nil, "", "未选择任何数据源，请至少选择一个数据源"
	}
	if keyword != "" {
		opts.Subdir = sanitizePathComponent(keyword)
		if opts.Subdir == "" {
			opts.Subdir = "keyword"
		}
	}
	var parts []string
	if keyword != "" {
		kw := []rune(keyword)
		if len(kw) > 20 {
			keyword = string(kw[:20]) + "…"
		}
		parts = append(parts, fmt.Sprintf("关键词「%s」", keyword))
	}
	if len(presets) == 1 {
		parts = append(parts, presets[0].Name)
	} else if len(presets) > 1 && len(presets) == len(all) {
		parts = append(parts, fmt.Sprintf("全部%d个分类", len(presets)))
	} else if len(presets) > 1 {
		var names []string
		for i, p := range presets {
			if i < 4 {
				names = append(names, p.Name)
			}
		}
		name := strings.Join(names, "+")
		if len(presets) > 4 {
			name += fmt.Sprintf("等%d个分类", len(presets))
		}
		parts = append(parts, name)
	}
	if len(opts.URLs) > 0 {
		// 标题只显示首个站点+网址数, 不把每个网址的 host 重复拼接(201个标签曾拼出超长标题)
		hostSeen := map[string]bool{}
		var hosts []string
		for _, u := range opts.URLs {
			if p, err := url.Parse(u); err == nil && p.Host != "" && !hostSeen[p.Host] {
				hostSeen[p.Host] = true
				hosts = append(hosts, displayHostMain(p.Host))
			}
		}
		switch {
		case len(opts.URLs) == 1 && len(hosts) == 1:
			parts = append(parts, hosts[0])
		case len(hosts) >= 1:
			parts = append(parts, fmt.Sprintf("%s 等 %d 个网址", hosts[0], len(opts.URLs)))
		default:
			parts = append(parts, fmt.Sprintf("%d个网址", len(opts.URLs)))
		}
	}
	return opts, truncateTitle("采集 · " + strings.Join(parts, " + ")), ""
}

func str(v any) string  { s, _ := v.(string); return s }
func boolOf(v any) bool { b, _ := v.(bool); return b }

// ocrMinCharsOf 配置里没存/非法时回默认 8，前端不显示 0
// uploadDelayMinOf 延迟上传分钟数：缺失/负数=0 立即上传，封顶 1440（24 小时）
func uploadDelayMinOf(ol map[string]any) int {
	n := boundedInt(ol["upload_delay_min"], 1440)
	if n < 0 {
		return 0
	}
	if n > 1440 {
		return 1440
	}
	return n
}

func ocrMinCharsOf(flt map[string]any) int {
	if n := boundedInt(flt["ocr_min_chars"], 1000); n >= 1 && n <= 1000 {
		return n
	}
	return 8
}

// watermarkCropEnabledOf 边缘水印自动裁剪默认开：配置里没存过按开回显
func watermarkCropEnabledOf(flt map[string]any) bool {
	if v, ok := flt["watermark_crop_enabled"]; ok {
		return boolOf(v)
	}
	return true
}

// watermarkCropMaxPercentOf 裁剪上限默认 10，范围 1-50，非法回默认
func watermarkCropMaxPercentOf(flt map[string]any) int {
	if n := boundedInt(flt["watermark_crop_max_percent"], 50); n >= 1 && n <= 50 {
		return n
	}
	return 10
}

// watermarkCropMinPercentOf 裁剪下限默认 0，范围 0-50，非法回 0，且不超过上限
func watermarkCropMinPercentOf(flt map[string]any) int {
	n := boundedInt(flt["watermark_crop_min_percent"], 50)
	if n < 0 || n > 50 {
		return 0
	}
	if max := watermarkCropMaxPercentOf(flt); n > max {
		return max
	}
	return n
}

// ---------------------------------------------------------------- Telegram

var tgKeyboard = map[string]any{"inline_keyboard": []any{[]any{
	map[string]any{"text": "▶️ 开始采集", "callback_data": "crawl"},
	map[string]any{"text": "⏸ 暂停采集", "callback_data": "pause"},
	map[string]any{"text": "▶ 继续采集", "callback_data": "resume"},
	map[string]any{"text": "📊 状态", "callback_data": "status"},
}}}

func tgAPI(token, method string, payload map[string]any, timeout time.Duration) (map[string]any, error) {
	b, _ := json.Marshal(payload)
	req, err := http.NewRequest("POST", "https://api.telegram.org/bot"+token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		// 错误信息含 bot<token> 的完整 URL，必须脱敏后再上抛/回传前端
		return nil, fmt.Errorf("%s", strings.ReplaceAll(err.Error(), token, "***"))
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	out := map[string]any{}
	_ = json.Unmarshal(data, &out)
	if resp.StatusCode >= 400 {
		desc := str(out["description"])
		if desc == "" {
			desc = resp.Status
		}
		return out, fmt.Errorf("Telegram API %s: %s", method, desc)
	}
	if ok, has := out["ok"].(bool); has && !ok {
		return out, fmt.Errorf("Telegram API %s 失败: %s", method, str(out["description"]))
	}
	return out, nil
}

func tgConfig() (bool, string, string) {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	enabled, _ := cfg.Telegram["enabled"].(bool)
	return enabled, strings.TrimSpace(str(cfg.Telegram["bot_token"])), strings.TrimSpace(str(cfg.Telegram["chat_id"]))
}

// tgAllowedUsers 可选发送者白名单 telegram.allowed_user_ids（逗号分隔字符串或数组）
func tgAllowedUsers() map[string]bool {
	cfgMu.RLock()
	raw := cfg.Telegram["allowed_user_ids"]
	cfgMu.RUnlock()
	out := map[string]bool{}
	switch v := raw.(type) {
	case string:
		for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
			if p = strings.TrimSpace(p); p != "" {
				out[p] = true
			}
		}
	case []any:
		for _, e := range v {
			switch ev := e.(type) {
			case string:
				out[strings.TrimSpace(ev)] = true
			case float64:
				out[strconv.FormatInt(int64(ev), 10)] = true
			}
		}
	case float64:
		out[strconv.FormatInt(int64(v), 10)] = true
	}
	return out
}

var tgGroupWarnOnce sync.Once

// tgSenderOK 配置了 allowed_user_ids 时只认白名单发送者（群聊防他人控制）；
// 未配置保持仅 chat_id 校验，群聊场景日志提示一次。
func tgSenderOK(fromID string, chatType string) bool {
	allowed := tgAllowedUsers()
	if len(allowed) == 0 {
		if chatType == "group" || chatType == "supergroup" {
			tgGroupWarnOnce.Do(func() {
				log.Printf("警告：Telegram 在群聊中使用且未配置 allowed_user_ids，群内任何成员都可控制采集；建议在设置里填写允许的用户 ID")
			})
		}
		return true
	}
	return allowed[fromID]
}

func tgNotify(text string, buttons bool) (bool, string) {
	enabled, token, chatID := tgConfig()
	if !enabled {
		return false, "未启用"
	}
	if token == "" || chatID == "" {
		return false, "未填写 Bot Token 或 Chat ID"
	}
	payload := map[string]any{"chat_id": chatID, "text": text}
	if buttons {
		payload["reply_markup"] = tgKeyboard
	}
	res, err := tgAPI(token, "sendMessage", payload, 15*time.Second)
	if err != nil {
		return false, err.Error()
	}
	if ok, _ := res["ok"].(bool); ok {
		return true, ""
	}
	return false, "Telegram 返回失败"
}

func tgHandle(action string) string {
	site := siteName()
	tasksMu.Lock()
	list := append([]*Task{}, tasks...)
	tasksMu.Unlock()
	var active *Task
	for _, t := range list {
		t.mu.Lock()
		st := t.status
		t.mu.Unlock()
		if st == "running" {
			active = t
			break
		}
	}
	switch action {
	case "crawl":
		// 任务可同时采集，已有任务进行中也直接开始新任务（全局并发上限共享）
		cfgMu.RLock()
		var body map[string]any
		if cfg.LastCrawl != nil {
			body = deepCopyMap(cfg.LastCrawl)
		} else if b, ok := cfg.Schedule["body"].(map[string]any); ok {
			body = deepCopyMap(b)
		}
		cfgMu.RUnlock()
		if body == nil {
			return "⚠️ 还没有采集设置，先在网页点一次开始采集"
		}
		opts, title, errStr := buildCrawlOpts(body)
		if errStr != "" {
			return "⚠️ " + errStr
		}
		startTask(title, opts, body)
		return "▶️ 已开始采集：" + title
	case "pause":
		if active != nil {
			active.mu.Lock()
			paused := active.paused
			active.mu.Unlock()
			if !paused {
				active.pause()
				return "⏸ 已暂停：" + active.Title
			}
		}
		return "没有进行中的任务"
	case "resume":
		if active != nil {
			active.mu.Lock()
			paused := active.paused
			active.mu.Unlock()
			if paused {
				active.resume()
				return "▶ 已继续：" + active.Title
			}
		}
		return "没有已暂停的任务"
	case "status":
		if len(list) == 0 {
			return fmt.Sprintf("📊 %s：暂无任务", site)
		}
		t := list[0]
		t.mu.Lock()
		state := t.status
		if state == "running" && t.paused {
			state = "已暂停"
		} else if state == "running" {
			state = "进行中"
		} else if state == "done" {
			state = "已完成"
		} else if state == "failed" {
			state = "失败"
		}
		msg := fmt.Sprintf("📊 %s\n%s（%s）\n进度 %d/%d，成功 %d，跳过 %d，失败 %d，已上传 %d",
			site, t.Title, state, t.done, t.total, t.ok, t.skipped, t.failed, t.uploaded)
		t.mu.Unlock()
		return msg
	}
	return "命令：/crawl 开始 /pause 暂停 /resume 继续 /status 状态"
}

func tgOffsetPath() string {
	dir := filepath.Dir(configPath)
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "tg_offset.json")
}

func tgBotLoop() {
	offset := 0
	backoff := 5 * time.Second
	if data, err := os.ReadFile(tgOffsetPath()); err == nil {
		var saved map[string]any
		if json.Unmarshal(data, &saved) == nil {
			offset = int(num(saved["offset"]))
		}
	}
	for {
		enabled, token, chatID := tgConfig()
		if !enabled || token == "" || chatID == "" {
			time.Sleep(10 * time.Second)
			continue
		}
		resp, err := tgAPI(token, "getUpdates", map[string]any{"offset": offset, "timeout": 25}, 35*time.Second)
		if err != nil {
			log.Printf("Telegram getUpdates 失败，%v 后重试: %v", backoff, err)
			time.Sleep(backoff)
			backoff *= 2
			if backoff > 5*time.Minute {
				backoff = 5 * time.Minute
			}
			continue
		}
		backoff = 5 * time.Second
		updates, _ := resp["result"].([]any)
		for _, raw := range updates {
			upd, _ := raw.(map[string]any)
			offset = int(num(upd["update_id"])) + 1
			if data, err := json.Marshal(map[string]any{"offset": offset}); err == nil {
				_ = os.WriteFile(tgOffsetPath(), data, 0o600)
			}
			action := ""
			if cb, ok := upd["callback_query"].(map[string]any); ok {
				msg, _ := cb["message"].(map[string]any)
				chat, _ := msg["chat"].(map[string]any)
				if fmt.Sprint(int64(num(chat["id"]))) != chatID {
					continue
				}
				from, _ := cb["from"].(map[string]any)
				if !tgSenderOK(fmt.Sprint(int64(num(from["id"]))), str(chat["type"])) {
					continue
				}
				action = str(cb["data"])
				_, _ = tgAPI(token, "answerCallbackQuery", map[string]any{"callback_query_id": cb["id"]}, 15*time.Second)
			} else {
				msg, _ := upd["message"].(map[string]any)
				chat, _ := msg["chat"].(map[string]any)
				if fmt.Sprint(int64(num(chat["id"]))) != chatID {
					continue
				}
				from, _ := msg["from"].(map[string]any)
				if !tgSenderOK(fmt.Sprint(int64(num(from["id"]))), str(chat["type"])) {
					continue
				}
				text := strings.ToLower(strings.TrimSpace(str(msg["text"])))
				text = strings.Split(text, "@")[0]
				action = map[string]string{"/crawl": "crawl", "/start": "status", "/pause": "pause", "/resume": "resume", "/status": "status"}[text]
			}
			if action != "" {
				tgNotify(tgHandle(action), true)
			}
		}
	}
}

// ---------------------------------------------------------------- 续采/定时

func pendingPath() string {
	dir := filepath.Dir(configPath)
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "pending_task.json")
}

// pending 按任务 ID 保存（兼容旧单槽位格式），多任务并行不互相覆盖/误删。
var pendingMu sync.Mutex

func loadPendingLocked() map[string]map[string]any {
	out := map[string]map[string]any{}
	data, err := os.ReadFile(pendingPath())
	if err != nil {
		return out
	}
	var saved map[string]any
	if json.Unmarshal(data, &saved) != nil {
		return out
	}
	if entries, ok := saved["entries"].(map[string]any); ok {
		for id, raw := range entries {
			if entry, ok := raw.(map[string]any); ok {
				out[id] = entry
			}
		}
		return out
	}
	// 旧格式 {title, body} 或直接 body
	if body, ok := saved["body"].(map[string]any); ok {
		out["legacy"] = map[string]any{"title": str(saved["title"]), "body": body}
	} else if len(saved) > 0 {
		out["legacy"] = map[string]any{"title": "", "body": saved}
	}
	return out
}

func writePendingLocked(entries map[string]map[string]any) {
	if len(entries) == 0 {
		_ = os.Remove(pendingPath())
		return
	}
	data, err := json.Marshal(map[string]any{"entries": entries})
	if err != nil {
		return
	}
	if err := atomicWriteFile(pendingPath(), data, 0o600); err != nil {
		log.Printf("警告：pending 任务保存失败: %v", err)
	}
}

func savePending(title string, body map[string]any) {
	savePendingFor("", title, body)
}

func savePendingFor(id, title string, body map[string]any) {
	if id == "" {
		id = "title:" + title
	}
	pendingMu.Lock()
	defer pendingMu.Unlock()
	entries := loadPendingLocked()
	entries[id] = map[string]any{"title": title, "body": deepCopyMap(body)}
	writePendingLocked(entries)
}

func clearPending() {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	_ = os.Remove(pendingPath())
}

func clearPendingFor(title string) {
	clearPendingForID("", title)
}

func clearPendingForID(id, title string) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	entries := loadPendingLocked()
	changed := false
	if id != "" {
		if _, ok := entries[id]; ok {
			delete(entries, id)
			changed = true
		}
	}
	// 兼容旧标题键/legacy
	for key, entry := range entries {
		if key == "title:"+title || (key == "legacy" && str(entry["title"]) == title) {
			delete(entries, key)
			changed = true
		}
	}
	if changed {
		writePendingLocked(entries)
	}
}

// 任务持久化：更新/重启后任务不消失
func tasksPath() string {
	dir := filepath.Dir(configPath)
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "tasks.json")
}

var restoringTasks atomic.Bool

// 落盘合并：同一时间只跑一次全量写盘。运行期间的多次请求只标记待补跑一次，
// 不再每请求排一个 goroutine 串行写几十 MB（大任务曾排几万次，删除请求被堵死）。
// saveTasks 同步等待一次「包含本次请求」的落盘完成；requestSaveTasks 只登记不等待，
// 且纯异步补跑之间至少间隔 saveTasksMinInterval，避免大任务连续全量写盘烧 CPU。
const saveTasksMinInterval = 5 * time.Second

var saveStateMu sync.Mutex
var saveStateCond = sync.NewCond(&saveStateMu)
var saveRunning bool
var saveGen, saveDoneGen, saveSyncGen uint64
var saveLastStart time.Time

func saveTasks() {
	if restoringTasks.Load() {
		return
	}
	saveStateMu.Lock()
	saveGen++
	my := saveGen
	if my > saveSyncGen {
		saveSyncGen = my
	}
	if !saveRunning {
		saveRunning = true
		go saveTasksLoop()
	}
	for saveDoneGen < my {
		saveStateCond.Wait()
	}
	saveStateMu.Unlock()
}

// requestSaveTasks 异步请求落盘：合并到正在运行/下一次落盘，不阻塞调用方。
func requestSaveTasks() {
	if restoringTasks.Load() {
		return
	}
	saveStateMu.Lock()
	saveGen++
	if !saveRunning {
		saveRunning = true
		go saveTasksLoop()
	}
	saveStateMu.Unlock()
}

func saveTasksLoop() {
	for {
		saveStateMu.Lock()
		gen := saveGen
		// 纯异步补跑限频；有同步等待者时立即跑，不让删除/清空等请求久等
		if wait := saveTasksMinInterval - time.Since(saveLastStart); wait > 0 && saveSyncGen <= saveDoneGen && !saveLastStart.IsZero() {
			saveStateMu.Unlock()
			// 分段睡：同步请求（删除/清空）进来时尽快醒来立即落盘
			if wait > 100*time.Millisecond {
				wait = 100 * time.Millisecond
			}
			time.Sleep(wait)
			continue
		}
		saveLastStart = time.Now()
		saveStateMu.Unlock()

		saveTasksOnce()

		saveStateMu.Lock()
		if gen > saveDoneGen {
			saveDoneGen = gen
		}
		saveStateCond.Broadcast()
		if saveGen == gen {
			saveRunning = false
			saveStateMu.Unlock()
			return
		}
		saveStateMu.Unlock()
	}
}

// saveTasksOnce 保存任务状态与计数/文件清单，原子写 0600（body 可能含代理凭据）
func saveTasksOnce() {
	tasksMu.Lock()
	list := []map[string]any{}
	for _, t := range tasks {
		if o := t.getOpts(); o != nil && o.TestOnly {
			continue
		}
		t.mu.Lock()
		status := t.status
		if t.cancelled {
			status = "cancelled"
		}
		// paused 单独落盘, status 保留 running/queued: 重启时未暂停自动并行继续,
		// 只有用户真暂停(paused=true)才保持暂停, 不再把运行中任务误存成 paused
		catCounts := make(map[string]int, len(t.categoryCounts))
		for k, v := range t.categoryCounts {
			catCounts[k] = v
		}
		entry := map[string]any{
			"id": t.ID, "title": truncateTitle(t.Title), "body": deepCopyMap(t.Body), "status": status, "paused": t.paused,
			"total": t.total, "done": t.done, "ok": t.ok, "skipped": t.skipped,
			"failed": t.failed, "uploaded": t.uploaded, "files": append([]string{}, t.files...),
			"created_at": t.CreatedAt, "collect_found": t.collectFound, "collecting": t.collecting,
			"upload_total": t.uploadTotal, "upload_done": t.uploadDone,
			"upload_failed": t.uploadFailed, "upload_skipped": t.uploadSkipped,
			"deduped": t.deduped, "deleted": t.deleted,
			"nsfw_deleted": t.nsfwDeleted, "ocr_deleted": t.ocrDeleted, "watermark_cropped": t.watermarkCropped,
			"category_counts": catCounts, "save_root": t.saveRoot,
			"manual_files": append([]string{}, t.manualFiles...), "manual_retry": t.manualRetry,
		}
		t.mu.Unlock()
		t.addSourceMu.Lock()
		if len(t.pendingSources) > 0 {
			srcs := make([]map[string]any, 0, len(t.pendingSources))
			for _, b := range t.pendingSources {
				srcs = append(srcs, deepCopyMap(b))
			}
			entry["pending_sources"] = srcs
		}
		t.addSourceMu.Unlock()
		if done := t.urlsDoneList(); len(done) > 0 {
			entry["urls_done"] = done
		}
		if done := t.sourcesDoneList(); len(done) > 0 {
			entry["sources_done"] = done
		}
		pending := t.pendingSnapshot(0) // 不截断：pending 全量持久化
		// 采集阶段已采图片清单: 重启后跳过已采网址/来源, 从剩余继续, collect_found 不归零。
		// 下载阶段已有待下载清单时不重复存全量已发现清单, 避免每10张落盘都写几MB。
		// 已结束（done/failed/cancelled/cleared）任务不再续采，不存全量清单：
		// 大任务该清单可达几十万条，是 tasks.json 膨胀到几十 MB 的主因。
		finished := status == "done" || status == "failed" || status == "cancelled" || status == "cleared"
		if collected, ok := t.collectedSnapshot(0); ok && !finished && len(collected) > 0 && len(pending) == 0 {
			items := make([]map[string]any, 0, len(collected))
			for _, ci := range collected {
				items = append(items, map[string]any{
					"url": ci.URL, "referer": ci.Referer, "sub": ci.Sub, "has_sub": ci.HasSub, "album": ci.Album, "is_url": ci.isURL,
				})
			}
			entry["collected_items"] = items
		}
		if len(pending) > 0 {
			items := make([]map[string]any, 0, len(pending))
			for _, it := range pending {
				items = append(items, map[string]any{
					"url": it.URL, "referer": it.Referer, "sub": it.Sub, "has_sub": it.HasSub, "album": it.Album,
				})
			}
			entry["pending_items"] = items
		}
		list = append(list, entry)
	}
	tasksMu.Unlock()
	data, err := json.Marshal(list)
	if err != nil {
		log.Printf("警告：任务序列化失败，未保存: %v", err)
		return
	}
	if err := atomicWriteFile(tasksPath(), data, 0o600); err != nil {
		log.Printf("警告：任务保存失败: %v", err)
	}
}

// restorePaused 恢复时是否保持暂停: 只有用户真暂停(paused=true 或旧版 status=paused)
// 才等继续; running/queued 未暂停的重启后立即并行继续, 不再串行排队。
func restorePaused(entry map[string]any) bool {
	return boolOf(entry["paused"]) || str(entry["status"]) == "paused"
}

// restoreTasks 重启恢复：同步执行（main 在对外服务前调用），并与已有新任务合并，
// 不再睡 3 秒后因已有任务整批放弃恢复。已完成仅展示，未完成续采。
func restoreTasks() {
	data, err := os.ReadFile(tasksPath())
	if err != nil {
		resumePending()
		return
	}
	var list []map[string]any
	if json.Unmarshal(data, &list) != nil || len(list) == 0 {
		resumePending()
		return
	}
	restoringTasks.Store(true)
	defer restoringTasks.Store(false)
	tasksMu.Lock()
	existingIDs := map[string]bool{}
	for _, t := range tasks {
		existingIDs[t.ID] = true
	}
	tasksMu.Unlock()
	var unfinished []map[string]any
	legacy := 0
	for _, entry := range list {
		body, _ := entry["body"].(map[string]any)
		title, _ := entry["title"].(string)
		if body == nil {
			continue
		}
		if id := str(entry["id"]); id != "" && existingIDs[id] {
			continue
		}
		status, hasStatus := entry["status"].(string)
		if !hasStatus || status == "" {
			legacy++
			status = "done"
		}
		if status == "running" || status == "queued" || status == "paused" {
			if status == "paused" {
				entry["status"] = "queued"
				entry["paused"] = true
			}
			unfinished = append(unfinished, entry)
			continue
		}
		task := newTask(title)
		if id := str(entry["id"]); len(id) == 6 {
			task.ID = id
		}
		task.Body = deepCopyMap(body)
		applyRestoreEntry(task, entry)
		if opts, _, errStr := buildCrawlOpts(body); errStr == "" {
			task.setOpts(opts)
		}
		task.mu.Lock()
		task.status = status
		task.paused = false
		task.mu.Unlock()
		task.finishDone()
		tasksMu.Lock()
		tasks = append(tasks, task)
		tasksMu.Unlock()
	}
	if legacy > 0 {
		log.Printf("tasks.json 有 %d 个旧版任务无状态字段，按已完成恢复展示，不重跑", legacy)
	}
	for i := len(unfinished) - 1; i >= 0; i-- {
		entry := unfinished[i]
		body, _ := entry["body"].(map[string]any)
		title, _ := entry["title"].(string)
		opts, _, errStr := buildCrawlOpts(body)
		if errStr != "" {
			// 手动上传任务 body 可能为空/特殊：用空 opts 恢复，由 startTaskMode 按 manual_files 处理
			if len(manualFilesOf(entry)) == 0 {
				log.Printf("恢复任务 %s 参数无效，跳过: %s", title, errStr)
				continue
			}
			opts = &crawlOpts{}
		}
		task := startTaskMode(title, opts, deepCopyMap(body), true, entry)
		task.mu.Lock()
		doneN, totalN := task.done, task.total
		task.mu.Unlock()
		task.log(fmt.Sprintf("服务重启后断点续采：进度 %d/%d，%s", doneN, totalN,
			map[bool]string{true: "已暂停，点继续后采集", false: "自动继续采集（并行）"}[restorePaused(entry)]))
	}
	restoringTasks.Store(false)
	saveTasks()
}

func manualFilesOf(entry map[string]any) []string {
	var out []string
	if raw, ok := entry["manual_files"].([]any); ok {
		for _, v := range raw {
			if rel := str(v); rel != "" {
				out = append(out, rel)
			}
		}
	}
	return out
}

func resumePending() {
	pendingMu.Lock()
	entries := loadPendingLocked()
	pendingMu.Unlock()
	if len(entries) == 0 {
		return
	}
	tasksMu.Lock()
	existingIDs := map[string]bool{}
	existingTitles := map[string]bool{}
	for _, t := range tasks {
		existingIDs[t.ID] = true
		existingTitles[t.Title] = true
	}
	tasksMu.Unlock()
	for id, entry := range entries {
		if existingIDs[id] {
			continue
		}
		body, _ := entry["body"].(map[string]any)
		if body == nil {
			continue
		}
		title := str(entry["title"])
		if title != "" && existingTitles[title] && id == "legacy" {
			continue
		}
		opts, autoTitle, errStr := buildCrawlOpts(body)
		if errStr != "" {
			continue
		}
		if title == "" {
			title = "续采" + autoTitle
		}
		startTask(title, opts, deepCopyMap(body))
	}
}

// scheduleMarker 计算某时刻所属周期标记与计划时间；ok=false 表示该日不触发（weekly 非指定星期）
func scheduleMarker(freq string, hh, mm, weekday int, now time.Time) (when time.Time, marker string, ok bool) {
	switch freq {
	case "hourly": // 每小时的 mm 分（小时不参与，UI 已隐藏小时选择）
		when = time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), mm, 0, 0, now.Location())
		marker = when.Format("2006-01-02 15")
	case "daily":
		when = time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
		marker = when.Format("2006-01-02")
	case "weekly":
		if (int(now.Weekday())+6)%7 != weekday { // weekday 0=周一
			return when, "", false
		}
		when = time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
		marker = when.Format("2006-01-02")
	default:
		return when, "", false
	}
	return when, marker, true
}

func schedulerLoop() {
	for {
		time.Sleep(10 * time.Second)
		cfgMu.RLock()
		sched := deepCopyMap(cfg.Schedule)
		cfgMu.RUnlock()
		freq := str(sched["freq"])
		body, _ := sched["body"].(map[string]any)
		if freq == "" || body == nil {
			continue
		}
		now := time.Now()
		hh, mm, okTime := parseScheduleTime(str(sched["time"]))
		if !okTime {
			continue
		}
		when, marker, ok := scheduleMarker(freq, hh, mm, int(num(sched["weekday"])), now)
		if !ok || str(sched["last_run"]) == marker {
			continue
		}
		// 触发窗口：计划时间后 120 秒内正常触发；错过窗口（如停机）补跑一次：
		// hourly 本小时内、daily/weekly 12 小时内补跑，超过则等下一周期
		d := now.Sub(when)
		grace := 12 * time.Hour
		if freq == "hourly" {
			grace = time.Hour
		}
		if d < 0 || d >= grace {
			continue
		}
		opts, title, errStr := buildCrawlOpts(body)
		if errStr != "" {
			log.Printf("定时采集参数无效，本周期跳过: %s", errStr)
			cfgMu.Lock()
			snap := snapshotConfigLocked()
			if cfg.Schedule != nil {
				cfg.Schedule["last_run"] = marker
			}
			cfgMu.Unlock()
			if err := saveConfig(); err != nil {
				restoreConfigSnapshot(snap)
				log.Printf("定时 last_run 保存失败: %v", err)
			}
			continue
		}
		// 先原子认领本周期并落盘，再启动任务：崩溃最多漏跑一次，不重复触发。
		cfgMu.Lock()
		if cfg.Schedule == nil || str(cfg.Schedule["last_run"]) == marker {
			cfgMu.Unlock()
			continue
		}
		snap := snapshotConfigLocked()
		cfg.Schedule["last_run"] = marker
		cfgMu.Unlock()
		if err := saveConfig(); err != nil {
			restoreConfigSnapshot(snap)
			log.Printf("定时 last_run 保存失败，本周期不启动: %v", err)
			continue
		}
		startTask("定时"+title, opts, deepCopyMap(body))
		if d >= 120*time.Second {
			log.Printf("定时采集错过计划时间 %s，补跑一次", when.Format("15:04"))
		}
	}
}

func parseScheduleTime(v string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(v), ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	hh, err1 := strconv.Atoi(parts[0])
	mm, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0, false
	}
	return hh, mm, true
}

// ---------------------------------------------------------------- Web 服务

// 会话：token -> 过期时间（7 天）；改密/改用户名/清密码吊销全部会话
var sessionsMu sync.Mutex
var sessions = map[string]time.Time{}

const sessionTTL = 7 * 24 * time.Hour

func revokeAllSessions() {
	sessionsMu.Lock()
	sessions = map[string]time.Time{}
	sessionsMu.Unlock()
}

// ---- UI 密码哈希：PBKDF2-HMAC-SHA256（纯标准库自写）
// 存储格式 pbkdf2-sha256$迭代次数$salt(base64)$hash(base64)；旧明文兼容，登录成功自动升级
const pbkdf2Iter = 120000

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	hLen := sha256.Size
	numBlocks := (keyLen + hLen - 1) / hLen
	var dk []byte
	for block := 1; block <= numBlocks; block++ {
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u := mac.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iter; i++ {
			mac = hmac.New(sha256.New, password)
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func hashPassword(plain string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	dk := pbkdf2SHA256([]byte(plain), salt, pbkdf2Iter, 32)
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter,
		base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(dk))
}

func isHashedPassword(stored string) bool {
	return strings.HasPrefix(stored, "pbkdf2-sha256$")
}

// verifyPassword 返回是否匹配、是否需要升级为哈希（旧明文）
func verifyPassword(stored, plain string) (bool, bool) {
	if stored == "" {
		return false, false
	}
	if !isHashedPassword(stored) {
		return subtle.ConstantTimeCompare([]byte(stored), []byte(plain)) == 1, true
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 4 {
		return false, false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 || iter > 2000000 {
		return false, false
	}
	salt, err1 := base64.StdEncoding.DecodeString(parts[2])
	want, err2 := base64.StdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false, false
	}
	got := pbkdf2SHA256([]byte(plain), salt, iter, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1, iter < pbkdf2Iter
}

// ---- 登录/注册限流：同 IP 连续失败 5 次锁定，锁定时长递增（5 分钟起，翻倍，上限 60 分钟）
type loginAttempt struct {
	fails       int
	locks       int
	lockedUntil time.Time
	inFlight    int
	lastSeen    time.Time
}

var loginMu sync.Mutex
var loginAttempts = map[string]*loginAttempt{}

func clientIP(r *http.Request) string { return clientIPFromRequest(r) }

func cleanupLoginAttemptsLocked(now time.Time) {
	if len(loginAttempts) <= 1000 {
		return
	}
	for k, v := range loginAttempts {
		if v.inFlight == 0 && now.After(v.lockedUntil) && now.Sub(v.lastSeen) > time.Hour {
			delete(loginAttempts, k)
		}
	}
}

// beginLoginAttempt 预占一个登录/注册尝试名额：失败数+在途数达到 5 即拒绝，
// 并发突发不能在锁定前并行猜密码。返回剩余锁定秒数与释放函数。
func beginLoginAttempt(ip string) (int, func(success bool)) {
	loginMu.Lock()
	now := time.Now()
	cleanupLoginAttemptsLocked(now)
	a := loginAttempts[ip]
	if a == nil {
		if len(loginAttempts) > 10000 {
			loginMu.Unlock()
			return 60, func(bool) {}
		}
		a = &loginAttempt{}
		loginAttempts[ip] = a
	}
	a.lastSeen = now
	if remain := time.Until(a.lockedUntil); remain > 0 {
		loginMu.Unlock()
		return int(remain.Seconds()) + 1, func(bool) {}
	}
	if a.fails+a.inFlight >= 5 {
		loginMu.Unlock()
		return 60, func(bool) {}
	}
	a.inFlight++
	loginMu.Unlock()
	done := false
	return 0, func(success bool) {
		loginMu.Lock()
		defer loginMu.Unlock()
		if done {
			return
		}
		done = true
		cur := loginAttempts[ip]
		if cur == nil {
			return
		}
		if cur.inFlight > 0 {
			cur.inFlight--
		}
		cur.lastSeen = time.Now()
		if success {
			delete(loginAttempts, ip)
			return
		}
		cur.fails++
		if cur.fails >= 5 {
			cur.locks++
			lock := 5 * time.Minute << (cur.locks - 1)
			if lock > 60*time.Minute {
				lock = 60 * time.Minute
			}
			cur.lockedUntil = time.Now().Add(lock)
			cur.fails = 0
			log.Printf("登录失败过多，IP %s 锁定 %v", ip, lock)
		}
	}
}

func loginLocked(ip string) int {
	loginMu.Lock()
	defer loginMu.Unlock()
	a := loginAttempts[ip]
	if a == nil {
		return 0
	}
	if remain := time.Until(a.lockedUntil); remain > 0 {
		return int(remain.Seconds()) + 1
	}
	if a.fails+a.inFlight >= 5 {
		return 60
	}
	return 0
}

func loginFailed(ip string) {
	_, finish := beginLoginAttempt(ip)
	finish(false)
}

func loginSucceeded(ip string) {
	loginMu.Lock()
	delete(loginAttempts, ip)
	loginMu.Unlock()
}

func sendJSON(w http.ResponseWriter, obj any, code int) {
	data, _ := json.Marshal(obj)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

// readJSON 请求体上限 1MB 且必须 application/json（防大 body 打内存 + CSRF 简单请求）
func readJSON(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	out := map[string]any{}
	if r.ContentLength == 0 {
		return out, true
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if !strings.Contains(ct, "application/json") {
		sendJSON(w, map[string]any{"error": "Content-Type 必须是 application/json"}, 415)
		return nil, false
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		sendJSON(w, map[string]any{"error": "请求体过大或读取失败"}, 413)
		return nil, false
	}
	if len(data) > 0 && json.Unmarshal(data, &out) != nil {
		sendJSON(w, map[string]any{"error": "JSON 解析失败"}, 400)
		return nil, false
	}
	return out, true
}

var sessionRe = regexp.MustCompile(`session=([\w\-]+)`)

func sessionToken(r *http.Request) string {
	m := sessionRe.FindStringSubmatch(r.Header.Get("Cookie"))
	if m == nil {
		return ""
	}
	return m[1]
}

// authed 未注册（无 UI 密码）时一律不放行，只允许根页面与注册接口，防公网抢注
func authed(r *http.Request) bool {
	cfgMu.RLock()
	pw := cfg.UIPassword
	cfgMu.RUnlock()
	if pw == "" {
		return false
	}
	token := sessionToken(r)
	if token == "" {
		return false
	}
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	exp, ok := sessions[token]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(sessions, token)
		return false
	}
	return true
}

func serveHTML(w http.ResponseWriter, page string) {
	body := strings.ReplaceAll(page, "__SITE_NAME__", html.EscapeString(siteName()))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, body)
}

func isHTTPS(r *http.Request) bool { return requestIsHTTPS(r) }

func newSession(w http.ResponseWriter, r *http.Request) {
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	token := hex.EncodeToString(buf)
	sessionsMu.Lock()
	// 顺手清理过期会话
	now := time.Now()
	for k, exp := range sessions {
		if now.After(exp) {
			delete(sessions, k)
		}
	}
	sessions[token] = now.Add(sessionTTL)
	sessionsMu.Unlock()
	cookie := "session=" + token + "; Path=/; HttpOnly; SameSite=Lax; Max-Age=" + strconv.Itoa(int(sessionTTL.Seconds()))
	if isHTTPS(r) {
		cookie += "; Secure"
	}
	w.Header().Set("Set-Cookie", cookie)
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

// csrfOK 策略：带 Origin 或 Referer 时必须与 Host 同源；两者都无时放行
// （非浏览器客户端/同源旧浏览器；现代浏览器跨站 POST 必带 Origin，
// 且 Cookie SameSite=Lax + 强制 application/json 已挡住简单请求）
func csrfOK(r *http.Request) bool {
	for _, h := range []string{r.Header.Get("Origin"), r.Header.Get("Referer")} {
		if h == "" {
			continue
		}
		u, err := url.Parse(h)
		if err != nil || u.Host == "" {
			return false
		}
		return u.Host == r.Host
	}
	return true
}

func handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "same-origin")
	path := r.URL.Path
	if r.Method == "GET" {
		handleGET(w, r, path)
		return
	}
	if r.Method == "POST" {
		if !csrfOK(r) {
			sendJSON(w, map[string]any{"error": "跨站请求被拒绝"}, 403)
			return
		}
		handlePOST(w, r, path)
		return
	}
	sendJSON(w, map[string]any{"error": "not found"}, 404)
}

// maskProxy 掩码代理凭据，只保留协议/主机/端口供 UI 回填
func maskProxy(proxy string) string {
	if proxy == "" {
		return ""
	}
	u, err := url.Parse(proxy)
	if err != nil || u.Host == "" {
		return "********"
	}
	if u.User != nil {
		return u.Scheme + "://***@" + u.Host
	}
	return u.String()
}

func allowedUserIDsString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case []any:
		var parts []string
		for _, e := range t {
			parts = append(parts, allowedUserIDsString(e))
		}
		return strings.Join(parts, ",")
	}
	return ""
}

func numFromQuery(v string) float64 { f, _ := strconv.ParseFloat(v, 64); return f }

func handleGET(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/" {
		cfgMu.RLock()
		pw := cfg.UIPassword
		cfgMu.RUnlock()
		if pw == "" {
			serveHTML(w, registerHTML)
		} else if !authed(r) {
			serveHTML(w, loginHTML)
		} else {
			serveHTML(w, uiHTML)
		}
		return
	}
	if !authed(r) {
		sendJSON(w, map[string]any{"error": "unauthorized"}, 401)
		return
	}
	switch {
	case path == "/api/config":
		// 白名单返回，不回传 last_crawl/schedule.body/Extra 等敏感或无关字段
		cfgMu.RLock()
		ol := cfg.OpenList
		tg := cfg.Telegram
		flt := cfg.Filter
		sched := cfg.Schedule
		out := map[string]any{
			"save_dir": cfg.SaveDir, "subdir_by_category": cfg.SubdirByCategory,
			"concurrency": cfg.Concurrency, "dedupe": cfg.Dedupe,
			"custom_categories": deepCopyJSONValue(cfg.CustomCategories),
			"hidden_categories": append([]string{}, cfg.HiddenCategories...),
			"ui_prefs":          deepCopyMap(cfg.UIPrefs),
			"schedule": map[string]any{
				"freq": str(sched["freq"]), "time": str(sched["time"]),
				"weekday": int(num(sched["weekday"])),
			},
			"site_name": cfg.SiteName, "proxy": maskProxy(cfg.Proxy),
			"ui_username": cfg.UIUsername,
			"ui_password": map[bool]string{true: "********", false: ""}[cfg.UIPassword != ""],
			"openlist": map[string]any{
				"enabled": ol["enabled"], "url": str(ol["url"]),
				"username":            str(ol["username"]),
				"password":            map[bool]string{true: "********", false: ""}[str(ol["password"]) != ""],
				"remote_dir":          str(ol["remote_dir"]),
				"auto_upload":         ol["auto_upload"],
				"delete_after_upload": ol["delete_after_upload"],
				"upload_delay_min":    uploadDelayMinOf(ol),
			},
			"telegram": map[string]any{
				"enabled":          tg["enabled"],
				"bot_token":        map[bool]string{true: "********", false: ""}[str(tg["bot_token"]) != ""],
				"chat_id":          allowedUserIDsString(tg["chat_id"]),
				"allowed_user_ids": allowedUserIDsString(tg["allowed_user_ids"]),
			},
			"filter": map[string]any{
				"nsfw_enabled":               flt["nsfw_enabled"],
				"nsfw_api_url":               str(flt["nsfw_api_url"]),
				"nsfw_threshold":             num(flt["nsfw_threshold"]),
				"ocr_enabled":                flt["ocr_enabled"],
				"ocr_min_chars":              ocrMinCharsOf(flt),
				"watermark_crop_enabled":     watermarkCropEnabledOf(flt),
				"watermark_crop_min_percent": watermarkCropMinPercentOf(flt),
				"watermark_crop_max_percent": watermarkCropMaxPercentOf(flt),
				"classify_enabled":           flt["classify_enabled"],
				"upload_path_template":       str(flt["upload_path_template"]),
				"ai_api_url":                 str(flt["ai_api_url"]),
				"ai_api_key":                 map[bool]string{true: "********", false: ""}[str(flt["ai_api_key"]) != ""],
				"ai_model":                   str(flt["ai_model"]),
				"random_id_enabled":          flt["random_id_enabled"],
			},
			"config_path": configPath,
		}
		cfgMu.RUnlock()
		out["categories"] = allCategories()
		sendJSON(w, out, 200)
	case path == "/api/tasks":
		tasksMu.Lock()
		list := append([]*Task{}, tasks...)
		tasksMu.Unlock()
		out := []map[string]any{}
		for _, t := range list {
			out = append(out, t.toDict())
		}
		sendJSON(w, out, 200)
	case path == "/api/files":
		cfgMu.RLock()
		dir := cfg.SaveDir
		cfgMu.RUnlock()
		if tid := r.URL.Query().Get("task_id"); tid != "" {
			_ = dir
			id := tid
			tasksMu.Lock()
			var task *Task
			for _, t := range tasks {
				if t.ID == id {
					task = t
				}
			}
			tasksMu.Unlock()
			if task == nil {
				sendJSON(w, []map[string]any{}, 200)
				return
			}
			task.mu.Lock()
			rels := append([]string{}, task.files...)
			taskRoot := task.saveRoot
			task.mu.Unlock()
			if taskRoot != "" {
				dir = taskRoot
			}
			out := []map[string]any{}
			seen := map[string]bool{}
			for i := len(rels) - 1; i >= 0 && len(out) < 2000; i-- {
				rel := rels[i]
				if seen[rel] || !imageExts[strings.ToLower(filepath.Ext(rel))] {
					continue
				}
				seen[rel] = true
				full, okPath := safeJoinWithin(dir, rel)
				if !okPath {
					continue
				}
				info, err := os.Stat(full)
				if err != nil || info.IsDir() {
					continue
				}
				out = append(out, map[string]any{
					"name": info.Name(), "rel": rel,
					"size_kb": info.Size() / 1024, "mtime": info.ModTime().Unix(),
				})
			}
			sendJSON(w, out, 200)
			return
		}
		allFiles := listLocalFiles(dir)
		offset := boundedIntFromFloat(numFromQuery(r.URL.Query().Get("offset")), 10000000)
		limit := boundedIntFromFloat(numFromQuery(r.URL.Query().Get("limit")), 10000000)
		if limit <= 0 {
			limit = 500
		}
		if offset > len(allFiles) {
			offset = len(allFiles)
		}
		end := offset + limit
		if end > len(allFiles) {
			end = len(allFiles)
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(len(allFiles)))
		sendJSON(w, allFiles[offset:end], 200)
	case strings.HasPrefix(path, "/files/"):
		// r.URL.Path 已由 Go 解码一次，不再二次 PathUnescape
		rel := strings.TrimPrefix(path, "/files/")
		cfgMu.RLock()
		root := cfg.SaveDir
		cfgMu.RUnlock()
		full, ok := safeImagePath(root, rel)
		if !ok {
			sendJSON(w, map[string]any{"error": "not found"}, 404)
			return
		}
		f, err := os.Open(full)
		if err != nil {
			sendJSON(w, map[string]any{"error": "not found"}, 404)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			sendJSON(w, map[string]any{"error": "not found"}, 404)
			return
		}
		ext := strings.ToLower(filepath.Ext(full))
		ctype := "application/octet-stream"
		for ct, e := range contentTypeExt {
			if e == ext {
				ctype = ct
				break
			}
		}
		// 爬取文件同源回放防 XSS：sandbox CSP + nosniff，SVG 强制下载
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		if ext == ".svg" {
			w.Header().Set("Content-Disposition", "attachment")
			ctype = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ctype)
		http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	default:
		sendJSON(w, map[string]any{"error": "not found"}, 404)
	}
}

// safeImagePath 校验 rel 是保存目录内的图片文件：
// 禁绝对路径/.. /点文件，只允许图片扩展名，符号链接解析后仍在根目录内。
func safeImagePath(root, rel string) (string, bool) {
	clean, ok := safeRelPath(rel)
	if !ok || !imageExts[strings.ToLower(filepath.Ext(clean))] {
		return "", false
	}
	rootAbs := canonicalSaveRoot(root)
	full := filepath.Join(rootAbs, filepath.FromSlash(clean))
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", false
	}
	if resolved != rootAbs && !strings.HasPrefix(resolved, rootAbs+string(os.PathSeparator)) {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() {
		return "", false
	}
	return resolved, true
}

func handlePOST(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/api/register" {
		if configLoadErr != nil {
			sendJSON(w, map[string]any{"error": "配置文件损坏，已拒绝注册，请修复配置后重启"}, 503)
			return
		}
		ip := clientIP(r)
		remain, finishAttempt := beginLoginAttempt(ip)
		if remain > 0 {
			sendJSON(w, map[string]any{"error": fmt.Sprintf("尝试过多，请 %d 秒后再试", remain)}, 429)
			return
		}
		body, ok := readJSON(w, r)
		if !ok {
			finishAttempt(false)
			return
		}
		username := strings.TrimSpace(str(body["username"]))
		password := str(body["password"])
		if username == "" || len([]rune(password)) < 6 {
			finishAttempt(false)
			sendJSON(w, map[string]any{"error": "用户名必填，密码至少 6 个字符"}, 400)
			return
		}
		cfgMu.Lock()
		if cfg.UIPassword != "" {
			cfgMu.Unlock()
			finishAttempt(false)
			sendJSON(w, map[string]any{"error": "已注册，请登录"}, 400)
			return
		}
		snap := snapshotConfigLocked()
		cfg.UIUsername, cfg.UIPassword = username, hashPassword(password)
		cfgMu.Unlock()
		if err := saveConfig(); err != nil {
			restoreConfigSnapshot(snap)
			finishAttempt(false)
			sendJSON(w, map[string]any{"error": "注册保存失败: " + err.Error()}, 500)
			return
		}
		finishAttempt(true)
		newSession(w, r)
		return
	}
	if path == "/api/login" {
		ip := clientIP(r)
		remain, finishAttempt := beginLoginAttempt(ip)
		if remain > 0 {
			sendJSON(w, map[string]any{"error": fmt.Sprintf("登录失败过多，请 %d 秒后再试", remain)}, 429)
			return
		}
		body, ok := readJSON(w, r)
		if !ok {
			finishAttempt(false)
			return
		}
		cfgMu.RLock()
		user, pw := cfg.UIUsername, cfg.UIPassword
		cfgMu.RUnlock()
		if user == "" {
			user = "admin"
		}
		matched, upgrade := verifyPassword(pw, str(body["password"]))
		if pw != "" && str(body["username"]) == user && matched {
			if upgrade {
				cfgMu.Lock()
				snap := snapshotConfigLocked()
				changed := false
				if cfg.UIPassword == pw {
					cfg.UIPassword = hashPassword(str(body["password"]))
					changed = true
				}
				cfgMu.Unlock()
				if changed {
					if err := saveConfig(); err != nil {
						restoreConfigSnapshot(snap)
						log.Printf("警告：密码哈希升级保存失败，已回滚: %v", err)
					}
				}
			}
			finishAttempt(true)
			newSession(w, r)
			return
		}
		finishAttempt(false)
		sendJSON(w, map[string]any{"error": "用户名或密码错误"}, 401)
		return
	}
	if !authed(r) {
		sendJSON(w, map[string]any{"error": "unauthorized"}, 401)
		return
	}
	if path == "/api/logout" {
		if token := sessionToken(r); token != "" {
			sessionsMu.Lock()
			delete(sessions, token)
			sessionsMu.Unlock()
		}
		cookie := "session=; Path=/; HttpOnly; SameSite=Lax; Max-Age=0"
		if isHTTPS(r) {
			cookie += "; Secure"
		}
		w.Header().Set("Set-Cookie", cookie)
		sendJSON(w, map[string]any{"ok": true}, 200)
		return
	}
	body, ok := readJSON(w, r)
	if !ok {
		return
	}
	switch path {
	case "/api/config":
		if errStr, relogin := updateConfig(body); errStr != "" {
			sendJSON(w, map[string]any{"error": errStr}, 400)
		} else {
			sendJSON(w, map[string]any{"ok": true, "relogin": relogin}, 200)
		}
	case "/api/url-tags":
		handleURLTags(w, body)
	case "/api/url-tags/status":
		handleURLTagsStatus(w, body)
	case "/api/url-tags/pause":
		handleURLTagsPause(w, body)
	case "/api/url-tags/cancel":
		body["cancelled"] = true
		handleURLTagsPause(w, body)
	case "/api/hash-overlap":
		// 开始采集前查同网址哈希重叠：有记录才提示可清空重新采集
		var urls []string
		switch raw := body["urls"].(type) {
		case []any:
			for _, v := range raw {
				urls = append(urls, str(v))
			}
		case string:
			urls = strings.Split(raw, "\n")
		}
		cfgMu.RLock()
		dir := cfg.SaveDir
		cfgMu.RUnlock()
		overlap := hashOverlapForURLs(dir, urls)
		if overlap == nil {
			overlap = []hashOverlap{}
		}
		sendJSON(w, map[string]any{"ok": true, "overlap": overlap}, 200)
	case "/api/crawl":
		opts, title, errStr := buildCrawlOpts(body)
		if errStr != "" {
			sendJSON(w, map[string]any{"error": errStr}, 400)
			return
		}
		clearedHashes := 0
		if boolOf(body["clear_hashes"]) && !opts.TestOnly && len(opts.URLs) > 0 {
			// 用户确认清空该网址哈希重新采集：只清同域名记录，图片保留、云盘不动
			cfgMu.RLock()
			dir := cfg.SaveDir
			cfgMu.RUnlock()
			clearedHashes = clearHashesForURLs(dir, opts.URLs)
		}
		if !opts.TestOnly {
			clearTestTasks() // 添加真实任务后清空采集测试数据（默认表单参数保留在前端）
		}
		task := startTask(title, opts, body) // 立即并行执行, 旧 queue 入参忽略
		sendJSON(w, map[string]any{"ok": true, "task_id": task.ID, "queued": false, "cleared_hashes": clearedHashes}, 200)
	case "/api/openlist/test":
		cfgMu.RLock()
		ol := make(map[string]any, len(cfg.OpenList))
		for k, v := range cfg.OpenList {
			ol[k] = v
		}
		cfgMu.RUnlock()
		olURL := strings.TrimSpace(str(body["url"]))
		storedURL := strings.TrimSpace(str(ol["url"]))
		sameURL := olURL == "" || strings.EqualFold(strings.TrimSuffix(olURL, "/"), strings.TrimSuffix(storedURL, "/"))
		if olURL == "" {
			olURL = storedURL
		}
		username := str(body["username"])
		if username == "" {
			username = str(ol["username"])
		}
		password := str(body["password"])
		if password == "" || password == "********" {
			if !sameURL {
				// 防把已存密码发到任意地址：测试新地址必须显式填密码
				sendJSON(w, map[string]any{"ok": false, "error": "测试新地址需填写密码（不会使用已保存密码）"}, 200)
				return
			}
			password = str(ol["password"])
		}
		if olURL == "" || username == "" || password == "" {
			sendJSON(w, map[string]any{"ok": false, "error": "请填写地址、账号和密码"}, 200)
			return
		}
		client := &openListClient{base: strings.TrimSuffix(olURL, "/"), username: username, password: password}
		if err := client.login(); err != nil {
			sendJSON(w, map[string]any{"ok": false, "error": err.Error()}, 200)
			return
		}
		sendJSON(w, map[string]any{"ok": true}, 200)
	case "/api/telegram/test":
		ok, errStr := tgNotify(fmt.Sprintf("✅ %s Telegram 推送测试成功", siteName()), true)
		sendJSON(w, map[string]any{"ok": ok, "error": errStr}, 200)
	case "/api/upload":
		handleUpload(w, body)
	case "/api/delete":
		handleDelete(w, body)
	case "/api/categories":
		handleCategories(w, body)
	case "/api/task-control":
		handleTaskControl(w, body)
	case "/api/schedule":
		freq := str(body["freq"])
		if freq != "" && freq != "hourly" && freq != "daily" && freq != "weekly" {
			sendJSON(w, map[string]any{"error": "频率不对"}, 400)
			return
		}
		t := strings.TrimSpace(str(body["time"]))
		if t == "" {
			t = "08:00"
		}
		hh, mm, okTime := parseScheduleTime(t)
		if !okTime {
			sendJSON(w, map[string]any{"error": "定时时间无效（需 HH:MM，00:00-23:59）"}, 400)
			return
		}
		t = fmt.Sprintf("%02d:%02d", hh, mm)
		weekday := boundedInt(body["weekday"], 6)
		var crawlBody any
		if freq != "" {
			crawl, ok := body["crawl"].(map[string]any)
			if !ok || crawl == nil {
				sendJSON(w, map[string]any{"error": "定时采集缺少 crawl 参数"}, 400)
				return
			}
			if _, _, errStr := buildCrawlOpts(crawl); errStr != "" {
				sendJSON(w, map[string]any{"error": "定时采集参数无效: " + errStr}, 400)
				return
			}
			crawlBody = deepCopyMap(crawl)
		}
		cfgMu.Lock()
		old := cfg.Schedule
		lastRun := ""
		if old != nil && str(old["freq"]) == freq && str(old["time"]) == t &&
			int(num(old["weekday"])) == weekday {
			lastRun = str(old["last_run"])
		} else if freq != "" {
			// 设置变更：计划时间已过才标记本周期已处理（防保存即补跑）；
			// 计划时间还在今天稍后（如 07:00 改每天 08:00）不标记，今天照常触发。
			if when, marker, ok := scheduleMarker(freq, hh, mm, weekday, time.Now()); ok && !time.Now().Before(when) {
				lastRun = marker
			}
		}
		snap := snapshotConfigLocked()
		cfg.Schedule = map[string]any{"freq": freq, "time": t, "weekday": weekday, "body": crawlBody, "last_run": lastRun}
		cfgMu.Unlock()
		if err := saveConfig(); err != nil {
			restoreConfigSnapshot(snap)
			sendJSON(w, map[string]any{"error": "定时保存失败: " + err.Error()}, 500)
			return
		}
		sendJSON(w, map[string]any{"ok": true}, 200)
	case "/api/clear-traces":
		tasksMu.Lock()
		var running, removed []*Task
		for _, t := range tasks {
			t.mu.Lock()
			st := t.status
			t.mu.Unlock()
			if st == "running" {
				running = append(running, t)
			} else {
				removed = append(removed, t)
			}
		}
		tasks = running
		tasksMu.Unlock()
		for _, t := range removed {
			t.mu.Lock()
			st := t.status
			t.mu.Unlock()
			if st == "queued" {
				t.cancel()
				t.waitDone()
			}
			clearPendingForID(t.ID, t.Title)
		}
		cfgMu.RLock()
		dir := cfg.SaveDir
		cfgMu.RUnlock()
		resetHashIndex(dir)
		saveTasks()
		sendJSON(w, map[string]any{"ok": true, "cleared_tasks": len(removed)}, 200)
	default:
		sendJSON(w, map[string]any{"error": "not found"}, 404)
	}
}

// updateConfig 返回错误信息与是否需要重新登录（改密/改用户名/清密码吊销全部会话）
func updateConfig(body map[string]any) (string, bool) {
	// 先校验账号变更，避免校验失败时其他设置已部分生效
	newPassword := str(body["ui_password"])
	clearPassword := boolOf(body["ui_password_clear"])
	newUsername := strings.TrimSpace(str(body["ui_username"]))
	cfgMu.RLock()
	curUser, curPassword := cfg.UIUsername, cfg.UIPassword
	cfgMu.RUnlock()
	usernameChanged := newUsername != "" && newUsername != curUser
	if clearPassword {
		if !boolOf(body["ui_password_clear_confirm"]) {
			return "清除密码需要二次确认", false
		}
		if matched, _ := verifyPassword(curPassword, str(body["ui_password_current"])); !matched {
			return "当前密码不正确", false
		}
	} else if newPassword != "" {
		if len([]rune(newPassword)) < 6 {
			return "新密码至少 6 个字符", false
		}
		if matched, _ := verifyPassword(curPassword, str(body["ui_password_current"])); !matched {
			return "当前密码不正确（改密需填当前密码）", false
		}
	} else if usernameChanged {
		if matched, _ := verifyPassword(curPassword, str(body["ui_password_current"])); !matched {
			return "当前密码不正确（改用户名需填当前密码）", false
		}
	}

	// save_dir / proxy 先校验，失败不部分生效
	if v, has := body["save_dir"]; has {
		dir := strings.TrimSpace(str(v))
		if dir == "" {
			return "保存目录不能为空", false
		}
		if filepath.Clean(dir) == string(os.PathSeparator) {
			return "保存目录不能是根目录", false
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "保存目录不可用: " + err.Error(), false
		}
	}
	if v, has := body["proxy"].(string); has && strings.TrimSpace(v) != "" {
		pu, err := url.Parse(strings.TrimSpace(v))
		if err != nil || pu.Host == "" ||
			(pu.Scheme != "http" && pu.Scheme != "https" && pu.Scheme != "socks5" && pu.Scheme != "socks5h") {
			return "代理地址无效（需 http/https/socks5://主机:端口）", false
		}
	}

	if flt, ok := body["filter"].(map[string]any); ok {
		for _, k := range []string{"nsfw_api_url", "ai_api_url"} {
			if v := strings.TrimSpace(str(flt[k])); v != "" {
				pu, err := url.Parse(v)
				if err != nil || pu.Host == "" || (pu.Scheme != "http" && pu.Scheme != "https") {
					return k + " 无效（需 http/https://主机:端口/路径）", false
				}
			}
		}
		if v, has := flt["nsfw_threshold"]; has {
			if t := num(v); t <= 0 || t > 1 {
				return "nsfw_threshold 需在 0-1 之间", false
			}
		}
		if v, has := flt["ocr_min_chars"]; has {
			if t := num(v); t < 1 || t > 1000 || t != float64(int(t)) {
				return "ocr_min_chars 需为 1-1000 的整数", false
			}
		}
	}

	// 嵌套字段类型校验：错类型明确报错，不静默变空
	for _, section := range []string{"openlist", "telegram", "filter", "ui_prefs"} {
		if v, has := body[section]; has && v != nil {
			if _, ok := v.(map[string]any); !ok {
				return section + " 必须是对象", false
			}
		}
	}
	if ol, ok := body["openlist"].(map[string]any); ok {
		for _, k := range []string{"url", "username", "password", "remote_dir"} {
			if v, has := ol[k]; has {
				if _, ok := v.(string); !ok {
					return "openlist." + k + " 必须是字符串", false
				}
			}
		}
		for _, k := range []string{"enabled", "auto_upload", "delete_after_upload"} {
			if v, has := ol[k]; has {
				if _, ok := v.(bool); !ok {
					return "openlist." + k + " 必须是布尔值", false
				}
			}
		}
	}
	if flt, ok := body["filter"].(map[string]any); ok {
		enabled := boolOf(flt["nsfw_enabled"])
		if _, has := flt["nsfw_enabled"]; !has {
			cfgMu.RLock()
			enabled = boolOf(cfg.Filter["nsfw_enabled"])
			cfgMu.RUnlock()
		}
		nsfwURL := strings.TrimSpace(str(flt["nsfw_api_url"]))
		if _, has := flt["nsfw_api_url"]; !has {
			cfgMu.RLock()
			nsfwURL = strings.TrimSpace(str(cfg.Filter["nsfw_api_url"]))
			cfgMu.RUnlock()
		}
		if enabled && nsfwURL == "" {
			return "已开启鉴黄过滤但未填写鉴黄 API 地址，请填写或关闭鉴黄", false
		}
	}

	cfgMu.Lock()
	snap := snapshotConfigLocked()
	if cfg.Filter == nil {
		cfg.Filter = map[string]any{}
	}
	if cfg.OpenList == nil {
		cfg.OpenList = map[string]any{}
	}
	if cfg.Telegram == nil {
		cfg.Telegram = map[string]any{}
	}
	if cfg.Schedule == nil {
		cfg.Schedule = map[string]any{}
	}
	if cfg.UIPrefs == nil {
		cfg.UIPrefs = map[string]any{}
	}
	if v := str(body["save_dir"]); v != "" {
		cfg.SaveDir = v
	}
	if boolOf(body["proxy_clear"]) {
		cfg.Proxy = ""
	} else if v, ok := body["proxy"].(string); ok {
		v = strings.TrimSpace(v)
		if v == "" {
			cfg.Proxy = ""
		} else if nu, err := url.Parse(v); err == nil {
			ou, _ := url.Parse(cfg.Proxy)
			sameHost := ou != nil && ou.User != nil && nu.Scheme == ou.Scheme && nu.Host == ou.Host
			switch {
			case boolOf(body["proxy_clear_credentials"]):
				nu.User = nil
				cfg.Proxy = nu.String()
			case nu.User != nil && nu.User.Username() == "***":
				// 掩码回填：同主机保留已存凭据，换主机则不带旧凭据
				if sameHost {
					// 保留 cfg.Proxy 原样
				} else {
					nu.User = nil
					cfg.Proxy = nu.String()
				}
			case nu.User == nil:
				// 无凭据提交：同主机保留已存凭据（UI 留空保留），换主机不带旧凭据；
				// 显式 proxy_keep_credentials=false 时同主机也清除凭据。
				if sameHost && body["proxy_keep_credentials"] != false {
					// 保留 cfg.Proxy 原样
				} else {
					cfg.Proxy = v
				}
			default:
				// 有账号：密码留空且同主机同账号时保留旧密码（只改密码/只改账号都生效）
				if _, hasPass := nu.User.Password(); !hasPass && sameHost && ou.User.Username() == nu.User.Username() {
					if oldPass, ok := ou.User.Password(); ok {
						nu.User = url.UserPassword(nu.User.Username(), oldPass)
					}
				}
				cfg.Proxy = nu.String()
			}
		}
	}
	if v, ok := body["subdir_by_category"].(bool); ok {
		cfg.SubdirByCategory = v
	}
	if v, ok := body["dedupe"].(bool); ok {
		cfg.Dedupe = v
	}
	if v, ok := body["ui_prefs"].(map[string]any); ok {
		cfg.UIPrefs = deepCopyMap(v)
	}
	if _, ok := body["concurrency"]; ok {
		n := boundedInt(body["concurrency"], 64)
		if n < 1 {
			n = 1
		}
		cfg.Concurrency = n
	}
	if v := strings.TrimSpace(str(body["site_name"])); v != "" {
		if len([]rune(v)) > 60 {
			v = string([]rune(v)[:60])
		}
		cfg.SiteName = v
	}
	if newUsername != "" {
		cfg.UIUsername = newUsername
	}
	if clearPassword {
		cfg.UIPassword = ""
	} else if newPassword != "" {
		cfg.UIPassword = hashPassword(newPassword)
	}
	if ol, ok := body["openlist"].(map[string]any); ok {
		for _, k := range []string{"url", "username", "remote_dir"} {
			if v, has := ol[k].(string); has {
				cfg.OpenList[k] = strings.TrimSpace(v)
			}
		}
		if boolOf(ol["password_clear"]) {
			cfg.OpenList["password"] = ""
		} else if v := str(ol["password"]); v != "" && v != "********" {
			cfg.OpenList["password"] = v
		}
		for _, k := range []string{"enabled", "auto_upload", "delete_after_upload"} {
			if v, has := ol[k].(bool); has {
				cfg.OpenList[k] = v
			}
		}
		if _, has := ol["upload_delay_min"]; has {
			cfg.OpenList["upload_delay_min"] = uploadDelayMinOf(ol)
		}
	}
	if tg, ok := body["telegram"].(map[string]any); ok && len(tg) > 0 {
		if v, has := tg["enabled"].(bool); has {
			cfg.Telegram["enabled"] = v
		}
		if boolOf(tg["bot_token_clear"]) {
			cfg.Telegram["bot_token"] = ""
		} else if v := str(tg["bot_token"]); v != "" && v != "********" {
			cfg.Telegram["bot_token"] = strings.TrimSpace(v)
		}
		if _, has := tg["chat_id"]; has {
			cfg.Telegram["chat_id"] = allowedUserIDsString(tg["chat_id"])
		}
		if _, has := tg["allowed_user_ids"]; has {
			cfg.Telegram["allowed_user_ids"] = allowedUserIDsString(tg["allowed_user_ids"])
		}
	}
	if flt, ok := body["filter"].(map[string]any); ok {
		for _, k := range []string{"nsfw_enabled", "ocr_enabled", "watermark_crop_enabled", "classify_enabled", "random_id_enabled"} {
			if v, has := flt[k].(bool); has {
				cfg.Filter[k] = v
			}
		}
		for _, k := range []string{"nsfw_api_url", "upload_path_template", "ai_api_url", "ai_model"} {
			if v, has := flt[k].(string); has {
				cfg.Filter[k] = strings.TrimSpace(v)
			}
		}
		if v, has := flt["nsfw_threshold"]; has {
			cfg.Filter["nsfw_threshold"] = num(v)
		}
		if v, has := flt["ocr_min_chars"]; has {
			cfg.Filter["ocr_min_chars"] = boundedInt(v, 1000)
		}
		if v, has := flt["watermark_crop_max_percent"]; has {
			n := boundedInt(v, 50)
			if n < 1 {
				n = 1
			}
			if n > 50 {
				n = 50
			}
			cfg.Filter["watermark_crop_max_percent"] = n
		}
		if v, has := flt["watermark_crop_min_percent"]; has {
			n := boundedInt(v, 50)
			if n < 0 {
				n = 0
			}
			if n > 50 {
				n = 50
			}
			cfg.Filter["watermark_crop_min_percent"] = n
		}
		// 下限不超过上限（只改上限调低时也钳制已存下限）
		if _, has := cfg.Filter["watermark_crop_min_percent"]; has {
			cfg.Filter["watermark_crop_min_percent"] = watermarkCropMinPercentOf(cfg.Filter)
		}
		if boolOf(flt["ai_api_key_clear"]) {
			cfg.Filter["ai_api_key"] = ""
		} else if v := str(flt["ai_api_key"]); v != "" && v != "********" {
			cfg.Filter["ai_api_key"] = strings.TrimSpace(v)
		}
	}
	dir := cfg.SaveDir
	cfgMu.Unlock()
	if err := saveConfig(); err != nil {
		restoreConfigSnapshot(snap)
		return "设置保存失败: " + err.Error(), false
	}
	globalFetchSem.notify() // concurrency 调大后立即放行等待抓取的任务
	_ = os.MkdirAll(dir, 0o755)
	relogin := clearPassword || newPassword != "" || usernameChanged
	if relogin {
		revokeAllSessions()
		if clearPassword {
			log.Printf("UI 密码已清除，进入待注册锁定状态（除注册外接口不放行）")
		}
	}
	return "", relogin
}

func handleCategories(w http.ResponseWriter, body map[string]any) {
	action := str(body["action"])
	switch action {
	case "add":
		name := strings.TrimSpace(str(body["name"]))
		if len([]rune(name)) > 20 {
			name = string([]rune(name)[:20])
		}
		q := strings.TrimSpace(str(body["q"]))
		if len([]rune(q)) > 60 {
			q = string([]rune(q)[:60])
		}
		if q == "" {
			q = name
		}
		if name == "" {
			sendJSON(w, map[string]any{"error": "请填分类名称"}, 400)
			return
		}
		for _, c := range allCategories() {
			if c.Name == name {
				sendJSON(w, map[string]any{"error": "已有同名分类"}, 400)
				return
			}
		}
		sum := md5.Sum([]byte(name + fmt.Sprint(float64(time.Now().UnixNano())/1e9)))
		key := "custom_" + hex.EncodeToString(sum[:])[:10]
		cfgMu.Lock()
		snap := snapshotConfigLocked()
		cfg.CustomCategories = append(cfg.CustomCategories, map[string]any{"key": key, "name": name, "q": q})
		cfgMu.Unlock()
		if err := saveConfig(); err != nil {
			restoreConfigSnapshot(snap)
			sendJSON(w, map[string]any{"error": "保存失败: " + err.Error()}, 500)
			return
		}
		sendJSON(w, map[string]any{"ok": true, "key": key}, 200)
	case "delete":
		key := str(body["key"])
		cfgMu.Lock()
		snap := snapshotConfigLocked()
		found := false
		var kept []map[string]any
		for _, c := range cfg.CustomCategories {
			if str(c["key"]) == key {
				found = true
			} else {
				kept = append(kept, c)
			}
		}
		if found {
			cfg.CustomCategories = kept
		} else {
			for _, c := range categories {
				if c.Key == key {
					found = true
					exists := false
					for _, h := range cfg.HiddenCategories {
						if h == key {
							exists = true
						}
					}
					if !exists {
						cfg.HiddenCategories = append(cfg.HiddenCategories, key)
					}
				}
			}
		}
		cfgMu.Unlock()
		if !found {
			sendJSON(w, map[string]any{"error": "分类不存在"}, 400)
			return
		}
		if err := saveConfig(); err != nil {
			restoreConfigSnapshot(snap)
			sendJSON(w, map[string]any{"error": "保存失败: " + err.Error()}, 500)
			return
		}
		sendJSON(w, map[string]any{"ok": true}, 200)
	case "restore":
		cfgMu.Lock()
		snap := snapshotConfigLocked()
		cfg.HiddenCategories = []string{}
		cfgMu.Unlock()
		if err := saveConfig(); err != nil {
			restoreConfigSnapshot(snap)
			sendJSON(w, map[string]any{"error": "保存失败: " + err.Error()}, 500)
			return
		}
		sendJSON(w, map[string]any{"ok": true}, 200)
	default:
		sendJSON(w, map[string]any{"error": "未知操作"}, 400)
	}
}

func handleDelete(w http.ResponseWriter, body map[string]any) {
	cfgMu.RLock()
	root := cfg.SaveDir
	cfgMu.RUnlock()
	rootAbs := canonicalSaveRoot(root)
	deleted := 0
	deletedRels := map[string]bool{}
	if files, ok := body["files"].([]any); ok {
		for _, raw := range files {
			// 只删保存目录内的图片，禁点文件/符号链接逃逸/config.json
			full, ok := safeImagePath(root, str(raw))
			if !ok {
				continue
			}
			if err := os.Remove(full); err == nil {
				deleted++
				rel, _ := filepath.Rel(rootAbs, full)
				deletedRels[filepath.ToSlash(rel)] = true
			}
		}
	}
	if len(deletedRels) > 0 {
		index := getHashIndex(rootAbs, nil)
		indexMu.Lock()
		dead := map[string]bool{}
		for h, info := range index.Hashes {
			if info != nil && deletedRels[info.Rel] {
				dead[h] = true
				delete(index.Hashes, h)
			}
		}
		for u, h := range index.URLs {
			if dead[h] {
				delete(index.URLs, u)
			}
		}
		saveHashIndexLocked(rootAbs, index)
		indexMu.Unlock()
	}
	sendJSON(w, map[string]any{"ok": true, "deleted": deleted}, 200)
}

func handleUpload(w http.ResponseWriter, body map[string]any) {
	cfgMu.RLock()
	ol := deepCopyMap(cfg.OpenList)
	saveDir := cfg.SaveDir
	cfgMu.RUnlock()
	if v, ok := ol["enabled"].(bool); ok && !v {
		sendJSON(w, map[string]any{"error": "OpenList 已关闭"}, 400)
		return
	}
	olURL, olUser := str(ol["url"]), str(ol["username"])
	if olURL == "" || olUser == "" {
		sendJSON(w, map[string]any{"error": "未配置 OpenList"}, 400)
		return
	}
	// 上传枚举完整遍历保存目录（不限深度/数量），与画廊分页分离；
	// 带 task_id 时限定该任务保存根与文件清单
	if tid := str(body["task_id"]); tid != "" {
		tasksMu.Lock()
		var found *Task
		for _, t := range tasks {
			if t.ID == tid {
				found = t
				break
			}
		}
		tasksMu.Unlock()
		if found == nil {
			sendJSON(w, map[string]any{"error": "任务不存在"}, 404)
			return
		}
		if found.saveRoot != "" {
			saveDir = found.saveRoot
		}
	}
	allFiles := listAllLocalFiles(saveDir)
	byRel := map[string]map[string]any{}
	for _, f := range allFiles {
		byRel[str(f["rel"])] = f
	}
	var files []map[string]any
	if raw, ok := body["files"].([]any); ok && len(raw) > 0 {
		var missing []string
		seen := map[string]bool{}
		for _, v := range raw {
			rel := str(v)
			if seen[rel] {
				continue
			}
			seen[rel] = true
			if f, ok := byRel[rel]; ok {
				files = append(files, f)
			} else {
				missing = append(missing, rel)
			}
		}
		if len(missing) > 0 {
			sendJSON(w, map[string]any{"error": fmt.Sprintf("有 %d 个勾选文件不存在或不在保存目录内: %s", len(missing), strings.Join(missing, ", "))}, 400)
			return
		}
	} else if boolOf(body["all"]) {
		files = allFiles
	} else {
		sendJSON(w, map[string]any{"error": "请勾选要上传的图片（上传全部需显式 all:true）"}, 400)
		return
	}
	if len(files) == 0 {
		sendJSON(w, map[string]any{"error": "没有可上传的文件"}, 400)
		return
	}
	retries := boundedInt(body["retry_count"], 50)
	task := newTask(fmt.Sprintf("上传到 OpenList × %d", len(files)))
	task.saveRoot = canonicalSaveRoot(saveDir)
	task.manualRetry = retries
	for _, f := range files {
		task.manualFiles = append(task.manualFiles, str(f["rel"]))
	}
	task.Body = map[string]any{"manual_upload": true, "files": append([]string{}, task.manualFiles...), "retry_count": retries}
	task.setOpts(&crawlOpts{RetryCount: retries})
	task.mu.Lock()
	task.total = len(files)
	task.uploadTotal = len(files)
	task.mu.Unlock()
	tasksMu.Lock()
	tasks = append([]*Task{task}, tasks...)
	trimTasksLocked()
	tasksMu.Unlock()
	saveTasks() // 手动上传任务立即持久化，重启可恢复
	task.markStarted()
	go runManualUpload(task, files, ol, saveDir, retries)
	sendJSON(w, map[string]any{"ok": true, "task_id": task.ID}, 200)
}

func runManualUpload(task *Task, files []map[string]any, ol map[string]any, saveDir string, retries int) {
	defer task.finishDone()
	defer saveTasks()
	olURL, olUser, olPass := str(ol["url"]), str(ol["username"]), str(ol["password"])
	client := &openListClient{base: strings.TrimSuffix(olURL, "/"), username: olUser, password: olPass, ctx: task.ctx}
	if err := client.login(); err != nil {
		task.mu.Lock()
		if task.cancelled {
			task.status = "cancelled"
		} else {
			task.status = "failed"
		}
		task.mu.Unlock()
		task.log(fmt.Sprintf("OpenList 连接失败 (%v)", err))
		return
	}
	remoteBase := strings.TrimSuffix(str(ol["remote_dir"]), "/")
	if remoteBase == "" {
		remoteBase = "/images"
	}
	deleteAfter, _ := ol["delete_after_upload"].(bool)
	ensured := map[string]bool{}
	for _, f := range files {
		task.waitIfPaused()
		if task.isCancelled() {
			task.mu.Lock()
			task.status = "cancelled"
			task.mu.Unlock()
			task.log("上传已取消")
			return
		}
		rel := str(f["rel"])
		full, okPath := safeJoinWithin(saveDir, rel)
		if !okPath {
			task.mu.Lock()
			task.failed++
			task.uploadFailed++
			task.uploadDone++
			task.done++
			task.mu.Unlock()
			task.log("上传跳过（路径不在保存目录内）" + rel)
			continue
		}
		relDir := filepath.Dir(rel)
		remoteDir := remoteBase
		if relDir != "." {
			remoteDir += "/" + filepath.ToSlash(relDir)
		}
		if !ensured[remoteDir] {
			if err := client.ensureDir(remoteDir); err != nil {
				task.log(fmt.Sprintf("创建远程目录失败 %s (%v)，继续尝试上传", remoteDir, err))
			} else {
				ensured[remoteDir] = true
			}
		}
		if err := retryUpload(client, full, remoteDir, retries, task.log, task); err != nil {
			task.mu.Lock()
			task.failed++
			task.uploadFailed++
			task.uploadDone++
			task.mu.Unlock()
			task.log(fmt.Sprintf("上传失败 %s (%v)", rel, err))
		} else {
			// 上传成功即标记 Uploaded，与是否删除本地分离
			markUploaded(saveDir, rel)
			task.mu.Lock()
			task.uploaded++
			task.uploadDone++
			task.ok++
			task.mu.Unlock()
			task.log("已上传 " + rel)
			if deleteAfter {
				if err := os.Remove(full); err != nil {
					task.log(fmt.Sprintf("删除本地失败 %s (%v)，已标记已上传", rel, err))
				} else {
					task.mu.Lock()
					task.deleted++
					task.mu.Unlock()
					task.log("已删除本地 " + rel)
				}
			}
		}
		task.mu.Lock()
		task.done++
		task.mu.Unlock()
	}
	task.mu.Lock()
	if task.cancelled {
		task.status = "cancelled"
	} else if task.ok == 0 && task.failed > 0 {
		task.status = "failed"
	} else {
		task.status = "done"
	}
	ok, failed := task.ok, task.failed
	task.mu.Unlock()
	task.log(fmt.Sprintf("上传完成：成功 %d，失败 %d", ok, failed))
}

func handleTaskControl(w http.ResponseWriter, body map[string]any) {
	id := str(body["id"])
	tasksMu.Lock()
	var task *Task
	for _, t := range tasks {
		if t.ID == id {
			task = t
		}
	}
	tasksMu.Unlock()
	if task == nil {
		sendJSON(w, map[string]any{"error": "任务不存在"}, 400)
		return
	}
	action := str(body["action"])
	switch action {
	case "clear":
		task.mu.Lock()
		st := task.status
		files := append([]string(nil), task.files...)
		saveRoot := task.saveRoot
		task.mu.Unlock()
		if st == "running" || st == "queued" {
			task.cancel()
			task.waitDone() // 等全部 worker 退出，旧 goroutine 不再写文件/计数/索引
		}
		if saveRoot == "" {
			cfgMu.RLock()
			saveRoot = cfg.SaveDir
			cfgMu.RUnlock()
		}
		saveRoot = canonicalSaveRoot(saveRoot)
		removed := 0
		relSet := map[string]bool{}
		for _, rel := range files {
			clean, ok := safeRelPath(rel)
			if !ok {
				continue
			}
			relSet[clean] = true
			if full, ok := safeJoinWithin(saveRoot, clean); ok {
				if err := os.Remove(full); err == nil {
					removed++
				}
			}
		}
		index := getHashIndex(saveRoot, nil)
		indexMu.Lock()
		dead := map[string]bool{}
		for h, info := range index.Hashes {
			if info != nil && relSet[info.Rel] {
				dead[h] = true
				delete(index.Hashes, h)
			}
		}
		for u, h := range index.URLs {
			if dead[h] {
				delete(index.URLs, u)
			}
		}
		saveHashIndexLocked(saveRoot, index)
		indexMu.Unlock()
		clearPendingForID(task.ID, task.Title)
		task.resetAfterClear()
		saveTasks()
		sendJSON(w, map[string]any{"ok": true, "removed_files": removed}, 200)
		return
	case "delete":
		task.mu.Lock()
		st := task.status
		task.mu.Unlock()
		if st == "running" || st == "queued" {
			task.cancel()
			task.waitDone()
		}
		tasksMu.Lock()
		var kept []*Task
		for _, t := range tasks {
			if t != task {
				kept = append(kept, t)
			}
		}
		tasks = kept
		tasksMu.Unlock()
		clearPendingForID(task.ID, task.Title)
		saveTasks()
		sendJSON(w, map[string]any{"ok": true}, 200)
		return
	}
	task.mu.Lock()
	st := task.status
	cancelled := task.cancelled
	task.mu.Unlock()
	if st != "running" && st != "queued" {
		sendJSON(w, map[string]any{"error": "任务已结束"}, 400)
		return
	}
	if cancelled && action != "cancel" {
		sendJSON(w, map[string]any{"error": "任务已取消"}, 400)
		return
	}
	switch action {
	case "cancel":
		task.cancel()
		saveTasks()
	case "pause":
		task.pause()
		saveTasks()
		go tgNotify("⏸ 已暂停："+task.Title, true)
	case "resume":
		if crawl, ok := body["crawl"].(map[string]any); ok && boolOf(body["editing"]) {
			newOpts, _, errStr := buildCrawlOpts(crawl)
			if errStr != "" {
				sendJSON(w, map[string]any{"error": "参数无效: " + errStr}, 400)
				return
			}
			// 全部参数生效（模式/标签/数量/来源/分类/网址），不只子集
			task.setOpts(newOpts)
			task.setProxy(newOpts.Proxy)
			task.mu.Lock()
			task.Body = deepCopyMap(crawl)
			task.mu.Unlock()
			task.log("已应用暂停期间修改的参数")
			task.queueAddSource(deepCopyMap(crawl))
			task.log("来源变更已排队，下载阶段追加/重采")
		}
		task.resume()
		saveTasks()
		go tgNotify("▶ 已继续："+task.Title, true)
	default:
		sendJSON(w, map[string]any{"error": "未知操作"}, 400)
		return
	}
	sendJSON(w, map[string]any{"ok": true}, 200)
}
