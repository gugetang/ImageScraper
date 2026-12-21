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
	"net"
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
	if f < 0 {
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
		n := int(num(v))
		if n < 0 {
			return 0
		}
		return n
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
	opts.Depth = normalizeDepth(depthRaw, depthPresent)
	if boolOf(body["selected_only"]) || opts.Depth == depthSelected {
		opts.Depth = depthSelected // 选中页面优先于旧 crawl_all
	} else if opts.CrawlAll {
		opts.Depth = depthSublink // 旧所有页面 crawl_all=true 并入当前页面+子链
	}
	// crawl_all 为兼容字段：子链模式恒 true，当前/选中页面恒 false
	opts.CrawlAll = opts.Depth == depthSublink
	opts.RetryCount = int(num(body["retry_count"]))
	if opts.RetryCount < 0 {
		opts.RetryCount = 0
	}
	if opts.RetryCount > 50 {
		opts.RetryCount = 50
	}
	opts.FreqWindow, opts.FreqLimit = parseFreq(body["freq"])
	opts.Interval = parseInterval(body["interval"])
	opts.BanWait = num(body["ban_wait"])
	opts.Proxy = str(body["proxy"])
	if opts.Proxy == "__config__" {
		cfgMu.RLock()
		if cfg != nil {
			opts.Proxy = cfg.Proxy
		}
		cfgMu.RUnlock()
	}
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
	if raw, ok := body["sources"].([]any); ok {
		var picked []string
		for _, s := range raw {
			picked = append(picked, str(s))
		}
		opts.Sources = normalizeSources(picked)
	}
	opts.Keyword = keyword
	// crawl_all 是兼容字段，表示采集模式「当前页面+子链」（翻页/子链不限制），
	// 不能再沿用旧整站模式清掉勾选的分类/关键词。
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
		if !seen[u] { // 网址数不限
			seen[u] = true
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
	if keyword != "" {
		opts.Subdir = cleanTagRe.ReplaceAllString(keyword, "_")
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
	n := int(num(ol["upload_delay_min"]))
	if n < 0 {
		return 0
	}
	if n > 1440 {
		return 1440
	}
	return n
}

func ocrMinCharsOf(flt map[string]any) int {
	if n := int(num(flt["ocr_min_chars"])); n >= 1 && n <= 1000 {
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
	if n := int(num(flt["watermark_crop_max_percent"])); n >= 1 && n <= 50 {
		return n
	}
	return 10
}

// watermarkCropMinPercentOf 裁剪下限默认 0，范围 0-50，非法回 0，且不超过上限
func watermarkCropMinPercentOf(flt map[string]any) int {
	n := int(num(flt["watermark_crop_min_percent"]))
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
			out[strings.TrimSpace(fmt.Sprint(e))] = true
		}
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
			body = make(map[string]any, len(cfg.LastCrawl))
			for k, v := range cfg.LastCrawl {
				body[k] = v
			}
		} else if b, ok := cfg.Schedule["body"].(map[string]any); ok {
			body = make(map[string]any, len(b))
			for k, v := range b {
				body[k] = v
			}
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
			time.Sleep(10 * time.Second)
			continue
		}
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

// pending 带任务标题，删除/清空时只清对应任务的续采记录。
// 多任务并行同时 save/clear 时串行化 + 原子写，避免写坏/误删他任务记录。
var pendingMu sync.Mutex

func savePending(title string, body map[string]any) {
	data, err := json.Marshal(map[string]any{"title": title, "body": body})
	if err != nil {
		return
	}
	pendingMu.Lock()
	defer pendingMu.Unlock()
	dir := filepath.Dir(pendingPath())
	_ = os.MkdirAll(dir, 0o755)
	tmp, err := os.CreateTemp(dir, ".pending-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(tmpName, pendingPath())
}

func clearPending() {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	_ = os.Remove(pendingPath())
}

// clearPendingFor 只在 pending 属于该任务标题时才清除
func clearPendingFor(title string) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	data, err := os.ReadFile(pendingPath())
	if err != nil {
		return
	}
	var saved map[string]any
	if json.Unmarshal(data, &saved) == nil && str(saved["title"]) == title {
		_ = os.Remove(pendingPath())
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

var saveTasksMu sync.Mutex
var restoringTasks atomic.Bool

// saveTasks 保存任务状态与计数/文件清单，原子写 0600（body 可能含代理凭据）
func saveTasks() {
	if restoringTasks.Load() {
		return
	}
	saveTasksMu.Lock()
	defer saveTasksMu.Unlock()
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
		entry := map[string]any{
			"id": t.ID, "title": truncateTitle(t.Title), "body": t.Body, "status": status, "paused": t.paused,
			"total": t.total, "done": t.done, "ok": t.ok, "skipped": t.skipped,
			"failed": t.failed, "uploaded": t.uploaded, "files": append([]string{}, t.files...),
			"created_at": t.CreatedAt, "collect_found": t.collectFound, "collecting": t.collecting,
			"upload_total": t.uploadTotal, "upload_done": t.uploadDone,
			"upload_failed": t.uploadFailed, "upload_skipped": t.uploadSkipped,
			"deduped": t.deduped, "deleted": t.deleted,
			"nsfw_deleted": t.nsfwDeleted, "ocr_deleted": t.ocrDeleted, "category_counts": t.categoryCounts,
		}
		t.mu.Unlock()
		if done := t.urlsDoneList(); len(done) > 0 {
			entry["urls_done"] = done
		}
		if done := t.sourcesDoneList(); len(done) > 0 {
			entry["sources_done"] = done
		}
		pending := t.pendingSnapshot(5000)
		// 采集阶段已采图片清单: 重启后跳过已采网址/来源, 从剩余继续, collect_found 不归零。
		// 下载阶段已有待下载清单时不重复存全量已发现清单, 避免每10张落盘都写几MB
		if collected, ok := t.collectedSnapshot(20000); ok && len(collected) > 0 && len(pending) == 0 {
			items := make([]map[string]any, 0, len(collected))
			for _, ci := range collected {
				items = append(items, map[string]any{
					"url": ci.URL, "referer": ci.Referer, "sub": ci.Sub, "has_sub": ci.HasSub, "album": ci.Album, "is_url": ci.isURL,
				})
			}
			entry["collected_items"] = items
		} else if !ok && len(pending) == 0 {
			entry["collected_truncated"] = true // 清单过大未存: 恢复时不跳过已采网址, 重新采集+去重防丢图
		}
		// 待下载清单上限 5000 张持久化；超过则不存清单，恢复时用已发现清单+去重续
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
	dir := filepath.Dir(tasksPath())
	_ = os.MkdirAll(dir, 0o755)
	data, err := json.Marshal(list)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".tasks-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(tmpName, tasksPath())
}

// restorePaused 恢复时是否保持暂停: 只有用户真暂停(paused=true 或旧版 status=paused)
// 才等继续; running/queued 未暂停的重启后立即并行继续, 不再串行排队。
func restorePaused(entry map[string]any) bool {
	return boolOf(entry["paused"]) || str(entry["status"]) == "paused"
}

// restoreTasks 重启恢复：已完成/失败/取消仅恢复展示不重跑；
// 未完成（running/queued/paused）恢复续采；旧版无 status 字段视为已完成。
func restoreTasks() {
	time.Sleep(3 * time.Second)
	tasksMu.Lock()
	existing := len(tasks)
	tasksMu.Unlock()
	if existing > 0 {
		return // 启动后已有新任务，不再恢复/续采，避免重复
	}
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
	var unfinished []map[string]any
	legacy := 0
	// list 为新→旧；展示任务按原顺序恢复
	for _, entry := range list {
		body, _ := entry["body"].(map[string]any)
		title, _ := entry["title"].(string)
		if body == nil {
			continue
		}
		status, hasStatus := entry["status"].(string)
		if !hasStatus || status == "" {
			legacy++
			status = "done"
		}
		if status == "running" || status == "queued" || status == "paused" {
			if status == "paused" { // 旧版: paused 混在 status 里, 还原为 queued+paused 标记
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
		task.Body = body
		if opts, _, errStr := buildCrawlOpts(body); errStr == "" {
			task.Opts = opts
		}
		task.mu.Lock()
		task.status = status
		task.total, task.done = int(num(entry["total"])), int(num(entry["done"]))
		task.ok, task.skipped, task.failed = int(num(entry["ok"])), int(num(entry["skipped"])), int(num(entry["failed"]))
		task.uploaded = int(num(entry["uploaded"]))
		task.nsfwDeleted = int(num(entry["nsfw_deleted"]))
		task.ocrDeleted = int(num(entry["ocr_deleted"]))
		if ca := str(entry["created_at"]); ca != "" {
			task.CreatedAt = ca
		}
		if raw, ok := entry["files"].([]any); ok {
			for _, f := range raw {
				if rel := str(f); rel != "" {
					task.files = append(task.files, rel)
				}
			}
		}
		task.mu.Unlock()
		tasksMu.Lock()
		tasks = append(tasks, task)
		tasksMu.Unlock()
	}
	if legacy > 0 {
		log.Printf("tasks.json 有 %d 个旧版任务无状态字段，按已完成恢复展示，不重跑", legacy)
	}
	// 未完成按旧→新逆序启动（startTaskMode 前插，保持列表新→旧）；未暂停的立即并行续采
	for i := len(unfinished) - 1; i >= 0; i-- {
		entry := unfinished[i]
		body, _ := entry["body"].(map[string]any)
		title, _ := entry["title"].(string)
		opts, _, errStr := buildCrawlOpts(body)
		if errStr != "" {
			continue
		}
		task := startTaskMode(title, opts, body, true, entry)
		task.mu.Lock()
		doneN, totalN := task.done, task.total
		task.mu.Unlock()
		task.log(fmt.Sprintf("服务重启后断点续采：进度 %d/%d，%s", doneN, totalN,
			map[bool]string{true: "已暂停，点继续后采集", false: "自动继续采集（并行）"}[restorePaused(entry)]))
	}
	restoringTasks.Store(false)
	saveTasks()
}

func resumePending() {
	time.Sleep(3 * time.Second)
	tasksMu.Lock()
	existing := len(tasks)
	tasksMu.Unlock()
	if existing > 0 {
		return
	}
	data, err := os.ReadFile(pendingPath())
	if err != nil {
		return
	}
	var saved map[string]any
	if json.Unmarshal(data, &saved) != nil {
		return
	}
	body, _ := saved["body"].(map[string]any)
	if body == nil {
		body = saved // 旧版 pending 直接是 body
	}
	opts, title, errStr := buildCrawlOpts(body)
	if errStr == "" {
		startTask("续采"+title, opts, body)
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
		sched := make(map[string]any, len(cfg.Schedule))
		for k, v := range cfg.Schedule {
			sched[k] = v
		}
		cfgMu.RUnlock()
		freq := str(sched["freq"])
		body, _ := sched["body"].(map[string]any)
		if freq == "" || body == nil {
			continue
		}
		now := time.Now()
		hh, mm := 8, 0
		if parts := strings.Split(str(sched["time"]), ":"); len(parts) == 2 {
			hh, _ = strconv.Atoi(parts[0])
			mm, _ = strconv.Atoi(parts[1])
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
			// 标记本周期已处理，避免每 10 秒重复报错；下周期再试
			cfgMu.Lock()
			if cfg.Schedule != nil {
				cfg.Schedule["last_run"] = marker
			}
			cfgMu.Unlock()
			saveConfig()
			continue
		}
		// 定时任务立即并行开始（与手动任务共享全局并发上限）；成功启动后才落盘 last_run
		startTask("定时"+title, opts, body)
		if d >= 120*time.Second {
			log.Printf("定时采集错过计划时间 %s，补跑一次", when.Format("15:04"))
		}
		cfgMu.Lock()
		if cfg.Schedule == nil {
			cfg.Schedule = map[string]any{}
		}
		cfg.Schedule["last_run"] = marker
		cfgMu.Unlock()
		saveConfig()
	}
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
}

var loginMu sync.Mutex
var loginAttempts = map[string]*loginAttempt{}

// clientIP 反代场景取 X-Forwarded-For 最后一项（反代追加的真实 IP），无则 RemoteAddr
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// loginLocked 返回剩余锁定秒数（0=未锁）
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
	return 0
}

func loginFailed(ip string) {
	loginMu.Lock()
	defer loginMu.Unlock()
	a := loginAttempts[ip]
	if a == nil {
		a = &loginAttempt{}
		loginAttempts[ip] = a
	}
	a.fails++
	if a.fails >= 5 {
		a.locks++
		lock := 5 * time.Minute << (a.locks - 1)
		if lock > 60*time.Minute {
			lock = 60 * time.Minute
		}
		a.lockedUntil = time.Now().Add(lock)
		a.fails = 0
		log.Printf("登录失败过多，IP %s 锁定 %v", ip, lock)
	}
	// 防 map 无限膨胀
	if len(loginAttempts) > 10000 {
		for k, v := range loginAttempts {
			if time.Until(v.lockedUntil) <= 0 && v.fails == 0 {
				delete(loginAttempts, k)
			}
		}
	}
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

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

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
			"custom_categories": cfg.CustomCategories,
			"hidden_categories": cfg.HiddenCategories,
			"ui_prefs":          cfg.UIPrefs,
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
				"chat_id":          str(tg["chat_id"]),
				"allowed_user_ids": str(tg["allowed_user_ids"]),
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
			task.mu.Unlock()
			out := []map[string]any{}
			seen := map[string]bool{}
			for i := len(rels) - 1; i >= 0 && len(out) < 2000; i-- {
				rel := rels[i]
				if seen[rel] || !imageExts[strings.ToLower(filepath.Ext(rel))] {
					continue
				}
				seen[rel] = true
				full := filepath.Join(dir, filepath.FromSlash(rel))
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
		sendJSON(w, listLocalFiles(dir), 200)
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
// 禁点文件/点目录、只允许图片扩展名、EvalSymlinks 后仍在根目录内
func safeImagePath(root, rel string) (string, bool) {
	rel = filepath.Clean(filepath.FromSlash(rel))
	if rel == "." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || rel == ".." || filepath.IsAbs(rel) {
		return "", false
	}
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		if strings.HasPrefix(part, ".") {
			return "", false
		}
	}
	if !imageExts[strings.ToLower(filepath.Ext(rel))] {
		return "", false
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = resolved
	}
	full := filepath.Join(rootAbs, rel)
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
		ip := clientIP(r)
		if remain := loginLocked(ip); remain > 0 {
			sendJSON(w, map[string]any{"error": fmt.Sprintf("尝试过多，请 %d 秒后再试", remain)}, 429)
			return
		}
		body, ok := readJSON(w, r)
		if !ok {
			return
		}
		username := strings.TrimSpace(str(body["username"]))
		password := str(body["password"])
		if username == "" || len(password) < 6 {
			loginFailed(ip)
			sendJSON(w, map[string]any{"error": "用户名必填，密码至少 6 位"}, 400)
			return
		}
		cfgMu.Lock()
		if cfg.UIPassword != "" { // 写锁内复查，防并发注册覆盖管理员
			cfgMu.Unlock()
			sendJSON(w, map[string]any{"error": "已注册，请登录"}, 400)
			return
		}
		cfg.UIUsername, cfg.UIPassword = username, hashPassword(password)
		cfgMu.Unlock()
		saveConfig()
		loginSucceeded(ip)
		newSession(w, r)
		return
	}
	if path == "/api/login" {
		ip := clientIP(r)
		if remain := loginLocked(ip); remain > 0 {
			sendJSON(w, map[string]any{"error": fmt.Sprintf("登录失败过多，请 %d 秒后再试", remain)}, 429)
			return
		}
		body, ok := readJSON(w, r)
		if !ok {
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
			if upgrade { // 旧明文/低迭代哈希登录成功后自动升级
				cfgMu.Lock()
				if cfg.UIPassword == pw {
					cfg.UIPassword = hashPassword(str(body["password"]))
				}
				cfgMu.Unlock()
				saveConfig()
			}
			loginSucceeded(ip)
			newSession(w, r)
			return
		}
		loginFailed(ip)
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
		t := str(body["time"])
		if t == "" {
			t = "08:00"
		}
		if len(t) > 5 {
			t = t[:5]
		}
		weekday := int(num(body["weekday"]))
		if weekday < 0 {
			weekday = 0
		}
		if weekday > 6 {
			weekday = 6
		}
		var crawlBody any
		if freq != "" {
			crawlBody = body["crawl"]
		}
		cfgMu.Lock()
		old := cfg.Schedule
		lastRun := ""
		if old != nil && str(old["freq"]) == freq && str(old["time"]) == t &&
			int(num(old["weekday"])) == weekday {
			lastRun = str(old["last_run"]) // 设置未变保留 last_run，窗口内保存不重复触发
		} else if freq != "" {
			// 设置变更：标记当前周期已处理，从下一周期开始触发，避免保存即补跑
			hh, mm := 8, 0
			if parts := strings.Split(t, ":"); len(parts) == 2 {
				hh, _ = strconv.Atoi(parts[0])
				mm, _ = strconv.Atoi(parts[1])
			}
			if _, marker, ok := scheduleMarker(freq, hh, mm, weekday, time.Now()); ok {
				lastRun = marker
			}
		}
		cfg.Schedule = map[string]any{"freq": freq, "time": t, "weekday": weekday, "body": crawlBody, "last_run": lastRun}
		cfgMu.Unlock()
		saveConfig()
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
			}
			clearPendingFor(t.Title)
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
		if len(newPassword) < 6 {
			return "新密码至少 6 位", false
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

	cfgMu.Lock()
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
	if v, ok := body["proxy"].(string); ok {
		// UI 回填的是掩码代理（无凭据）：协议/主机/端口未变时保留已存凭据
		keep := false
		if nu, err1 := url.Parse(v); err1 == nil && nu.User == nil {
			if ou, err2 := url.Parse(cfg.Proxy); err2 == nil && ou.User != nil &&
				nu.Scheme == ou.Scheme && nu.Host == ou.Host {
				keep = true
			}
		}
		if !keep {
			cfg.Proxy = v
		}
	}
	if v, ok := body["subdir_by_category"].(bool); ok {
		cfg.SubdirByCategory = v
	}
	if v, ok := body["dedupe"].(bool); ok {
		cfg.Dedupe = v
	}
	if v, ok := body["ui_prefs"].(map[string]any); ok {
		cfg.UIPrefs = v
	}
	if _, ok := body["concurrency"]; ok {
		n := int(num(body["concurrency"]))
		if n < 1 {
			n = 1
		}
		if n > 64 {
			n = 64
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
			if v, has := ol[k]; has {
				cfg.OpenList[k] = v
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
			cfg.Telegram["chat_id"] = strings.TrimSpace(fmt.Sprint(tg["chat_id"]))
		}
		if _, has := tg["allowed_user_ids"]; has {
			cfg.Telegram["allowed_user_ids"] = strings.TrimSpace(fmt.Sprint(tg["allowed_user_ids"]))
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
			cfg.Filter["ocr_min_chars"] = int(num(v))
		}
		if v, has := flt["watermark_crop_max_percent"]; has {
			n := int(num(v))
			if n < 1 {
				n = 1
			}
			if n > 50 {
				n = 50
			}
			cfg.Filter["watermark_crop_max_percent"] = n
		}
		if v, has := flt["watermark_crop_min_percent"]; has {
			n := int(num(v))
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
	globalFetchSem.notify() // concurrency 调大后立即放行等待抓取的任务
	saveConfig()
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
		cfg.CustomCategories = append(cfg.CustomCategories, map[string]any{"key": key, "name": name, "q": q})
		cfgMu.Unlock()
		saveConfig()
		sendJSON(w, map[string]any{"ok": true, "key": key}, 200)
	case "delete":
		key := str(body["key"])
		cfgMu.Lock()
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
		saveConfig()
		sendJSON(w, map[string]any{"ok": true}, 200)
	case "restore":
		cfgMu.Lock()
		cfg.HiddenCategories = []string{}
		cfgMu.Unlock()
		saveConfig()
		sendJSON(w, map[string]any{"ok": true}, 200)
	default:
		sendJSON(w, map[string]any{"error": "未知操作"}, 400)
	}
}

func handleDelete(w http.ResponseWriter, body map[string]any) {
	cfgMu.RLock()
	root := cfg.SaveDir
	cfgMu.RUnlock()
	rootAbs, _ := filepath.Abs(root)
	if resolved, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = resolved
	}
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
			if deletedRels[info.Rel] {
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
	ol := make(map[string]any, len(cfg.OpenList))
	for k, v := range cfg.OpenList {
		ol[k] = v
	}
	saveDir := cfg.SaveDir
	cfgMu.RUnlock()
	if v, ok := ol["enabled"].(bool); ok && !v {
		sendJSON(w, map[string]any{"error": "OpenList 已关闭"}, 400)
		return
	}
	olURL, olUser, olPass := str(ol["url"]), str(ol["username"]), str(ol["password"])
	if olURL == "" || olUser == "" {
		sendJSON(w, map[string]any{"error": "未配置 OpenList"}, 400)
		return
	}
	files := listLocalFiles(saveDir)
	wanted := map[string]bool{}
	if raw, ok := body["files"].([]any); ok {
		for _, f := range raw {
			wanted[str(f)] = true
		}
	}
	if len(wanted) == 0 && !boolOf(body["all"]) {
		// 空 files 不再默认上传全部，必须显式 all:true
		sendJSON(w, map[string]any{"error": "请勾选要上传的图片（上传全部需显式 all:true）"}, 400)
		return
	}
	if len(wanted) > 0 {
		var kept []map[string]any
		for _, f := range files {
			if wanted[str(f["rel"])] {
				kept = append(kept, f)
			}
		}
		files = kept
	}
	if len(files) == 0 {
		sendJSON(w, map[string]any{"error": "没有可上传的文件"}, 400)
		return
	}
	task := newTask(fmt.Sprintf("上传到 OpenList × %d", len(files)))
	task.mu.Lock()
	task.total = len(files)
	task.uploadTotal = len(files)
	task.mu.Unlock()
	tasksMu.Lock()
	tasks = append([]*Task{task}, tasks...)
	trimTasksLocked()
	tasksMu.Unlock()
	retries := int(num(body["retry_count"]))
	if retries < 0 {
		retries = 0
	}
	if retries > 50 {
		retries = 50
	}
	go func() {
		client := &openListClient{base: strings.TrimSuffix(olURL, "/"), username: olUser, password: olPass, ctx: task.ctx}
		if err := client.login(); err != nil {
			task.mu.Lock()
			task.status = "failed"
			task.mu.Unlock()
			task.log(fmt.Sprintf("OpenList 连接失败 (%v)", err))
			return
		}
		remoteBase := strings.TrimSuffix(str(ol["remote_dir"]), "/")
		if remoteBase == "" {
			remoteBase = "/images"
		}
		deleteAfter, _ := ol["delete_after_upload"].(bool)
		for _, f := range files {
			task.waitIfPaused()
			if task.isCancelled() {
				task.mu.Lock()
				task.status = "cancelled"
				task.mu.Unlock()
				task.log("上传已取消")
				saveTasks()
				return
			}
			rel := str(f["rel"])
			relDir := filepath.Dir(rel)
			remoteDir := remoteBase
			if relDir != "." {
				remoteDir += "/" + filepath.ToSlash(relDir)
			}
			if err := client.ensureDir(remoteDir); err != nil {
				task.log(fmt.Sprintf("创建远程目录失败 %s (%v)，继续尝试上传", remoteDir, err))
			}
			if err := retryUpload(client, filepath.Join(saveDir, rel), remoteDir, retries, task.log, task); err != nil {
				task.mu.Lock()
				task.failed++
				task.uploadFailed++
				task.uploadDone++
				task.mu.Unlock()
				task.log(fmt.Sprintf("上传失败 %s (%v)", rel, err))
			} else {
				task.mu.Lock()
				task.uploaded++
				task.uploadDone++
				task.ok++
				task.mu.Unlock()
				task.log("已上传 " + rel)
				if deleteAfter {
					if err := os.Remove(filepath.Join(saveDir, rel)); err != nil {
						task.log(fmt.Sprintf("删除本地失败 %s (%v)，未标记已上传删除", rel, err))
					} else {
						task.mu.Lock()
						task.deleted++
						task.mu.Unlock()
						markUploaded(saveDir, rel)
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
			task.status = "failed" // 上传全失败
		} else {
			task.status = "done"
		}
		ok, failed := task.ok, task.failed
		task.mu.Unlock()
		task.log(fmt.Sprintf("上传完成：成功 %d，失败 %d", ok, failed))
		saveTasks()
	}()
	sendJSON(w, map[string]any{"ok": true, "task_id": task.ID}, 200)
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
		// 清空任务 = 删除全部数据和痕迹：停任务、删本地图片、清去重索引条目、
		// 清断点清单、删任务记录（云盘已上传文件不在此列）
		task.mu.Lock()
		st := task.status
		files := append([]string(nil), task.files...)
		task.mu.Unlock()
		if st == "running" || st == "queued" {
			task.cancel()
		}
		cfgMu.RLock()
		dir := cfg.SaveDir
		cfgMu.RUnlock()
		removed := 0
		relSet := map[string]bool{}
		for _, rel := range files {
			relSet[rel] = true
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(rel))); err == nil {
				removed++
			}
		}
		index := getHashIndex(dir, nil)
		indexMu.Lock()
		dead := map[string]bool{}
		for h, info := range index.Hashes {
			if relSet[info.Rel] {
				dead[h] = true
				delete(index.Hashes, h)
			}
		}
		for u, h := range index.URLs {
			if dead[h] {
				delete(index.URLs, u)
			}
		}
		saveHashIndexLocked(dir, index)
		indexMu.Unlock()
		clearPendingFor(task.Title)
		// 保留任务壳（参数在 Body），状态 cleared，前端按钮变「重新采集」
		task.mu.Lock()
		task.status = "cleared"
		task.paused, task.cancelled = false, false
		task.total, task.done, task.collectFound = 0, 0, 0
		task.ok, task.skipped, task.failed, task.uploaded = 0, 0, 0, 0
		task.uploadTotal, task.uploadDone, task.uploadFailed, task.uploadSkipped = 0, 0, 0, 0
		task.deduped, task.deleted, task.retrying = 0, 0, 0
		task.nsfwDeleted, task.ocrDeleted, task.watermarkCropped, task.categoryCounts = 0, 0, 0, nil
		task.logs, task.urls, task.files, task.current = nil, nil, nil, ""
		task.pendingItems, task.pendingOrder = nil, nil
		task.mu.Unlock()
		saveTasks()
		sendJSON(w, map[string]any{"ok": true, "removed_files": removed}, 200)
		return
	case "delete":
		// 关闭任务标签走此接口：先 cancel 结束所有动作（采集/下载/上传队列，
		// paused 是 running/queued 上的标记，cancel 一并解除暂停），再删任务记录；
		// 已完成/失败任务直接删记录。未关闭任务仍在列表中，刷新后恢复标签。
		task.mu.Lock()
		st := task.status
		task.mu.Unlock()
		if st == "running" || st == "queued" {
			task.cancel()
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
		clearPendingFor(task.Title)
		saveTasks()
		sendJSON(w, map[string]any{"ok": true}, 200)
		return
	}
	task.mu.Lock()
	st := task.status
	task.mu.Unlock()
	if st != "running" && st != "queued" {
		sendJSON(w, map[string]any{"error": "任务已结束"}, 400)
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
		// 普通继续不带 crawl、不重复追加来源；仅编辑状态（editing:true）应用参数并追加新增来源
		if crawl, ok := body["crawl"].(map[string]any); ok && boolOf(body["editing"]) {
			if newOpts, _, errStr := buildCrawlOpts(crawl); errStr == "" {
				if cur := task.getOpts(); cur != nil {
					merged := *cur
					merged.Interval = newOpts.Interval
					merged.RetryCount = newOpts.RetryCount
					merged.BanWait = newOpts.BanWait
					merged.Proxy = newOpts.Proxy
					merged.Count, merged.Depth = newOpts.Count, newOpts.Depth
					merged.URLParallel, merged.Sorting = newOpts.URLParallel, newOpts.Sorting
					merged.ClassifyMode = newOpts.ClassifyMode
					merged.FreqWindow, merged.FreqLimit = newOpts.FreqWindow, newOpts.FreqLimit
					merged.MinSizeKB, merged.MaxSizeKB = newOpts.MinSizeKB, newOpts.MaxSizeKB
					merged.AllowedExts, merged.Tiers, merged.Orientations = newOpts.AllowedExts, newOpts.Tiers, newOpts.Orientations
					merged.URLTagSubs = newOpts.URLTagSubs
					merged.Sources = newOpts.Sources
					task.setOpts(&merged)
					task.setProxy(newOpts.Proxy)
				}
				task.mu.Lock()
				task.Body = crawl
				task.mu.Unlock()
				task.log("已应用暂停期间修改的参数")
				if task.queueAddSource(crawl) {
					task.log("新增来源已排队，下载阶段追加采集")
				}
			}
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
