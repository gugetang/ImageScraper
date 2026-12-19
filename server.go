package main

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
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
	Sorting, Keyword, Subdir, SaveDir                        string
	Categories, URLs                                         []string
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
	return window, count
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
	if v, ok := cfg.OpenList["enabled"].(bool); ok {
		olEnabled = v
	}
	cfgMu.RUnlock()
	testOnly, _ := body["test_only"].(bool)
	opts := &crawlOpts{
		Count: parseLimit("count", 24), URLCount: parseLimit("url_count", 0),
		MinSizeKB: parseLimit("min_size_kb", 0), MaxSizeKB: parseLimit("max_size_kb", 0),
		Upload: olEnabled && !testOnly, TestOnly: testOnly,
		Sorting: str(body["sorting"]), CrawlAll: boolOf(body["crawl_all"]),
		URLParallel: boolOf(body["url_parallel"]),
		Tiers:       map[int]bool{}, Orientations: map[string]bool{},
	}
	opts.Depth = int(num(body["depth"]))
	if opts.Depth < 0 {
		opts.Depth = 0
	}
	if opts.Depth > 3 {
		opts.Depth = 3
	}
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
		opts.Proxy = cfg.Proxy
		cfgMu.RUnlock()
	}
	if opts.BanWait <= 0 {
		opts.BanWait = 30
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
	for _, c := range all {
		for _, k := range keys {
			if c.Key == k {
				presets = append(presets, c)
				opts.Categories = append(opts.Categories, c.Key)
			}
		}
	}
	opts.Keyword = keyword
	if opts.CrawlAll {
		opts.Categories = nil
		opts.Keyword = ""
		keyword = ""
		presets = nil
	}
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
	seen := map[string]bool{}
	for _, line := range rawLines {
		u := strings.TrimSpace(line)
		if u == "" {
			continue
		}
		if parsed, err := url.Parse(u); err != nil || parsed.Scheme == "" {
			u = "https://" + u
		}
		if !seen[u] {
			seen[u] = true
			opts.URLs = append(opts.URLs, u)
		}
	}
	if len(opts.URLs) > 50 {
		opts.URLs = opts.URLs[:50]
	}
	if keyword == "" && len(presets) == 0 && len(opts.URLs) == 0 {
		return nil, "", "请选择分类、填关键词或填网址"
	}
	if keyword != "" {
		opts.Subdir = cleanTagRe.ReplaceAllString(keyword, "_")
	}
	var parts []string
	if keyword != "" {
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
		var hosts []string
		for _, u := range opts.URLs {
			if p, err := url.Parse(u); err == nil && p.Host != "" {
				hosts = append(hosts, p.Host)
			}
		}
		if len(hosts) > 0 {
			parts = append(parts, strings.Join(hosts, " + "))
		} else {
			parts = append(parts, fmt.Sprintf("%d个网址", len(opts.URLs)))
		}
	}
	return opts, "采集 · " + strings.Join(parts, " + "), ""
}

func str(v any) string  { s, _ := v.(string); return s }
func boolOf(v any) bool { b, _ := v.(bool); return b }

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
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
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
		if active != nil {
			active.mu.Lock()
			paused := active.paused
			active.mu.Unlock()
			if !paused {
				return "⏳ 已有任务进行中：" + active.Title
			}
		}
		cfgMu.RLock()
		body := cfg.LastCrawl
		if body == nil {
			if b, ok := cfg.Schedule["body"].(map[string]any); ok {
				body = b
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
		startTask(title, opts, body, false)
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

func tgBotLoop() {
	offset := 0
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
			action := ""
			if cb, ok := upd["callback_query"].(map[string]any); ok {
				msg, _ := cb["message"].(map[string]any)
				chat, _ := msg["chat"].(map[string]any)
				if fmt.Sprint(int64(num(chat["id"]))) != chatID {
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

func savePending(body map[string]any) {
	_ = os.MkdirAll(filepath.Dir(pendingPath()), 0o755)
	if data, err := json.Marshal(body); err == nil {
		_ = os.WriteFile(pendingPath(), data, 0o644)
	}
}

func clearPending() { _ = os.Remove(pendingPath()) }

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
		if t.Opts != nil && t.Opts.TestOnly {
			continue
		}
		t.mu.Lock()
		status := t.status
		if t.cancelled {
			status = "cancelled"
		} else if (status == "running" || status == "queued") && t.paused {
			status = "paused"
		}
		entry := map[string]any{
			"title": t.Title, "body": t.Body, "status": status,
			"total": t.total, "done": t.done, "ok": t.ok, "skipped": t.skipped,
			"failed": t.failed, "uploaded": t.uploaded, "files": append([]string{}, t.files...),
			"created_at": t.CreatedAt,
		}
		t.mu.Unlock()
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

// restoreTasks 重启恢复：已完成/失败/取消仅恢复展示不重跑；
// 未完成（running/queued/paused）走队列串行恢复；旧版无 status 字段视为已完成。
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
			unfinished = append(unfinished, entry)
			continue
		}
		task := newTask(title)
		task.Body = body
		if opts, _, errStr := buildCrawlOpts(body); errStr == "" {
			task.Opts = opts
		}
		task.mu.Lock()
		task.status = status
		task.total, task.done = int(num(entry["total"])), int(num(entry["done"]))
		task.ok, task.skipped, task.failed = int(num(entry["ok"])), int(num(entry["skipped"])), int(num(entry["failed"]))
		task.uploaded = int(num(entry["uploaded"]))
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
	// 未完成按旧→新入队串行（startTaskMode 前插，逆序启动保持列表新→旧）
	for i := len(unfinished) - 1; i >= 0; i-- {
		entry := unfinished[i]
		body, _ := entry["body"].(map[string]any)
		title, _ := entry["title"].(string)
		opts, _, errStr := buildCrawlOpts(body)
		if errStr != "" {
			continue
		}
		task := startTaskMode(title, opts, body, true, true)
		if raw, ok := entry["files"].([]any); ok {
			task.mu.Lock()
			for _, f := range raw {
				if rel := str(f); rel != "" {
					task.files = append(task.files, rel)
				}
			}
			task.mu.Unlock()
		}
		if str(entry["status"]) == "paused" {
			task.pause()
		}
		task.log("服务重启后恢复未完成任务，已加入队列")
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
	var body map[string]any
	if json.Unmarshal(data, &body) != nil {
		return
	}
	opts, title, errStr := buildCrawlOpts(body)
	if errStr == "" {
		startTask("续采"+title, opts, body, true)
	}
}

func schedulerLoop() {
	for {
		time.Sleep(10 * time.Second)
		cfgMu.RLock()
		sched := cfg.Schedule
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
		var when time.Time
		var marker string
		switch freq {
		case "hourly":
			when = time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), mm, 0, 0, now.Location())
			marker = when.Format("2006-01-02 15")
		case "daily":
			when = time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
			marker = when.Format("2006-01-02")
		case "weekly":
			weekday := int(num(sched["weekday"])) // 0=周一
			goWeekday := (int(now.Weekday()) + 6) % 7
			if goWeekday != weekday {
				continue
			}
			when = time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
			marker = when.Format("2006-01-02")
		default:
			continue
		}
		if d := now.Sub(when); d < 0 || d >= 120*time.Second {
			continue
		}
		if str(sched["last_run"]) == marker {
			continue
		}
		cfgMu.Lock()
		cfg.Schedule["last_run"] = marker
		cfgMu.Unlock()
		saveConfig()
		opts, title, errStr := buildCrawlOpts(body)
		if errStr == "" {
			startTask("定时"+title, opts, body, false)
		}
	}
}

// ---------------------------------------------------------------- Web 服务

var sessionsMu sync.Mutex
var sessions = map[string]bool{}

func sendJSON(w http.ResponseWriter, obj any, code int) {
	data, _ := json.Marshal(obj)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func readJSON(r *http.Request) map[string]any {
	data, _ := io.ReadAll(r.Body)
	out := map[string]any{}
	if len(data) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

var sessionRe = regexp.MustCompile(`session=([\w\-]+)`)

func authed(r *http.Request) bool {
	cfgMu.RLock()
	pw := cfg.UIPassword
	cfgMu.RUnlock()
	if pw == "" {
		return true
	}
	m := sessionRe.FindStringSubmatch(r.Header.Get("Cookie"))
	if m == nil {
		return false
	}
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	return sessions[m[1]]
}

func serveHTML(w http.ResponseWriter, page string) {
	body := strings.ReplaceAll(page, "__SITE_NAME__", html.EscapeString(siteName()))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, body)
}

func newSession(w http.ResponseWriter) {
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	token := hex.EncodeToString(buf)
	sessionsMu.Lock()
	sessions[token] = true
	sessionsMu.Unlock()
	w.Header().Set("Set-Cookie", "session="+token+"; Path=/; HttpOnly")
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

func handle(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.Method == "GET" {
		handleGET(w, r, path)
		return
	}
	if r.Method == "POST" {
		handlePOST(w, r, path)
		return
	}
	sendJSON(w, map[string]any{"error": "not found"}, 404)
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
		cfgMu.RLock()
		data, _ := json.Marshal(cfg)
		cfgMu.RUnlock()
		out := map[string]any{}
		_ = json.Unmarshal(data, &out)
		if ol, ok := out["openlist"].(map[string]any); ok && str(ol["password"]) != "" {
			ol["password"] = "********"
		}
		if str(out["ui_password"]) != "" {
			out["ui_password"] = "********"
		}
		if tg, ok := out["telegram"].(map[string]any); ok && str(tg["bot_token"]) != "" {
			tg["bot_token"] = "********"
		}
		out["categories"] = allCategories()
		out["config_path"] = configPath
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
			id, _ := strconv.Atoi(tid)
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
				if seen[rel] {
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
		rel, _ := url.PathUnescape(strings.TrimPrefix(path, "/files/"))
		cfgMu.RLock()
		root, _ := filepath.Abs(cfg.SaveDir)
		cfgMu.RUnlock()
		full, _ := filepath.Abs(filepath.Join(root, rel))
		if !strings.HasPrefix(full, root+string(os.PathSeparator)) {
			sendJSON(w, map[string]any{"error": "not found"}, 404)
			return
		}
		data, err := os.ReadFile(full)
		if err != nil {
			sendJSON(w, map[string]any{"error": "not found"}, 404)
			return
		}
		ctype := "application/octet-stream"
		ext := strings.ToLower(filepath.Ext(full))
		for ct, e := range contentTypeExt {
			if e == ext {
				ctype = ct
				break
			}
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = w.Write(data)
	default:
		sendJSON(w, map[string]any{"error": "not found"}, 404)
	}
}

func handlePOST(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/api/register" {
		cfgMu.RLock()
		pw := cfg.UIPassword
		cfgMu.RUnlock()
		if pw != "" {
			sendJSON(w, map[string]any{"error": "已注册，请登录"}, 400)
			return
		}
		body := readJSON(r)
		username := strings.TrimSpace(str(body["username"]))
		password := str(body["password"])
		if username == "" || len(password) < 6 {
			sendJSON(w, map[string]any{"error": "用户名必填，密码至少 6 位"}, 400)
			return
		}
		cfgMu.Lock()
		cfg.UIUsername, cfg.UIPassword = username, password
		cfgMu.Unlock()
		saveConfig()
		newSession(w)
		return
	}
	if path == "/api/login" {
		body := readJSON(r)
		cfgMu.RLock()
		user, pw := cfg.UIUsername, cfg.UIPassword
		cfgMu.RUnlock()
		if user == "" {
			user = "admin"
		}
		if str(body["username"]) == user && str(body["password"]) == pw {
			newSession(w)
			return
		}
		sendJSON(w, map[string]any{"error": "用户名或密码错误"}, 401)
		return
	}
	if !authed(r) {
		sendJSON(w, map[string]any{"error": "unauthorized"}, 401)
		return
	}
	body := readJSON(r)
	switch path {
	case "/api/config":
		updateConfig(body)
		sendJSON(w, map[string]any{"ok": true}, 200)
	case "/api/crawl":
		opts, title, errStr := buildCrawlOpts(body)
		if errStr != "" {
			sendJSON(w, map[string]any{"error": errStr}, 400)
			return
		}
		task := startTask(title, opts, body, boolOf(body["queue"]))
		task.mu.Lock()
		queued := task.status == "queued"
		task.mu.Unlock()
		sendJSON(w, map[string]any{"ok": true, "task_id": task.ID, "queued": queued}, 200)
	case "/api/openlist/test":
		cfgMu.RLock()
		ol := cfg.OpenList
		cfgMu.RUnlock()
		olURL := str(body["url"])
		if olURL == "" {
			olURL = str(ol["url"])
		}
		username := str(body["username"])
		if username == "" {
			username = str(ol["username"])
		}
		password := str(body["password"])
		if password == "" || password == "********" {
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
		cfg.Schedule = map[string]any{"freq": freq, "time": t, "weekday": weekday, "body": crawlBody, "last_run": ""}
		cfgMu.Unlock()
		saveConfig()
		sendJSON(w, map[string]any{"ok": true}, 200)
	case "/api/clear-traces":
		tasksMu.Lock()
		var running []*Task
		for _, t := range tasks {
			t.mu.Lock()
			if t.status == "running" {
				running = append(running, t)
			}
			t.mu.Unlock()
		}
		cleared := len(tasks) - len(running)
		tasks = running
		tasksMu.Unlock()
		cfgMu.RLock()
		dir := cfg.SaveDir
		cfgMu.RUnlock()
		resetHashIndex(dir)
		sendJSON(w, map[string]any{"ok": true, "cleared_tasks": cleared}, 200)
	default:
		sendJSON(w, map[string]any{"error": "not found"}, 404)
	}
}

func updateConfig(body map[string]any) {
	cfgMu.Lock()
	if v := str(body["save_dir"]); v != "" {
		cfg.SaveDir = v
	}
	if v, ok := body["proxy"].(string); ok {
		cfg.Proxy = v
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
	if v := strings.TrimSpace(str(body["ui_username"])); v != "" {
		cfg.UIUsername = v
	}
	if boolOf(body["ui_password_clear"]) {
		cfg.UIPassword = ""
	} else if v := str(body["ui_password"]); v != "" {
		cfg.UIPassword = v
	}
	if ol, ok := body["openlist"].(map[string]any); ok {
		for _, k := range []string{"url", "username", "remote_dir"} {
			if v, has := ol[k]; has {
				cfg.OpenList[k] = v
			}
		}
		if v := str(ol["password"]); v != "" && v != "********" {
			cfg.OpenList["password"] = v
		}
		for _, k := range []string{"enabled", "auto_upload", "delete_after_upload"} {
			if v, has := ol[k].(bool); has {
				cfg.OpenList[k] = v
			}
		}
	}
	if tg, ok := body["telegram"].(map[string]any); ok && len(tg) > 0 {
		if v, has := tg["enabled"].(bool); has {
			cfg.Telegram["enabled"] = v
		}
		if v := str(tg["bot_token"]); v != "" && v != "********" {
			cfg.Telegram["bot_token"] = strings.TrimSpace(v)
		}
		if _, has := tg["chat_id"]; has {
			cfg.Telegram["chat_id"] = strings.TrimSpace(fmt.Sprint(tg["chat_id"]))
		}
	}
	dir := cfg.SaveDir
	cfgMu.Unlock()
	saveConfig()
	_ = os.MkdirAll(dir, 0o755)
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
	root, _ := filepath.Abs(cfg.SaveDir)
	cfgMu.RUnlock()
	deleted := 0
	deletedRels := map[string]bool{}
	if files, ok := body["files"].([]any); ok {
		for _, raw := range files {
			full, _ := filepath.Abs(filepath.Join(root, str(raw)))
			if !strings.HasPrefix(full, root+string(os.PathSeparator)) {
				continue
			}
			if err := os.Remove(full); err == nil {
				deleted++
				rel, _ := filepath.Rel(root, full)
				deletedRels[filepath.ToSlash(rel)] = true
			}
		}
	}
	if len(deletedRels) > 0 {
		index := getHashIndex(root, nil)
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
		saveHashIndexLocked(root, index)
		indexMu.Unlock()
	}
	sendJSON(w, map[string]any{"ok": true, "deleted": deleted}, 200)
}

func handleUpload(w http.ResponseWriter, body map[string]any) {
	cfgMu.RLock()
	ol := cfg.OpenList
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
		client := &openListClient{base: strings.TrimSuffix(olURL, "/"), username: olUser, password: olPass}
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
			rel := str(f["rel"])
			relDir := filepath.Dir(rel)
			remoteDir := remoteBase
			if relDir != "." {
				remoteDir += "/" + filepath.ToSlash(relDir)
			}
			client.ensureDir(remoteDir)
			if err := retryUpload(client, filepath.Join(saveDir, rel), remoteDir, retries, task.log, nil); err != nil {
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
					_ = os.Remove(filepath.Join(saveDir, rel))
					markUploaded(saveDir, rel)
					task.log("已删除本地 " + rel)
				}
			}
			task.mu.Lock()
			task.done++
			task.mu.Unlock()
		}
		task.mu.Lock()
		task.status = "done"
		ok, failed := task.ok, task.failed
		task.mu.Unlock()
		task.log(fmt.Sprintf("上传完成：成功 %d，失败 %d", ok, failed))
	}()
	sendJSON(w, map[string]any{"ok": true, "task_id": task.ID}, 200)
}

func handleTaskControl(w http.ResponseWriter, body map[string]any) {
	id := int(num(body["id"]))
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
		task.logs = nil
		task.done, task.ok, task.skipped, task.failed, task.uploaded = 0, 0, 0, 0, 0
		task.deduped, task.deleted, task.retrying = 0, 0, 0
		task.uploadDone, task.uploadFailed, task.uploadSkipped = 0, 0, 0
		task.mu.Unlock()
		task.log("已清空任务记录")
		sendJSON(w, map[string]any{"ok": true}, 200)
		return
	case "delete":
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
		clearPending()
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
		if crawl, ok := body["crawl"].(map[string]any); ok && task.Opts != nil {
			if newOpts, _, errStr := buildCrawlOpts(crawl); errStr == "" {
				task.Opts.Interval = newOpts.Interval
				task.Opts.RetryCount = newOpts.RetryCount
				task.Opts.BanWait = newOpts.BanWait
				task.Opts.Proxy = newOpts.Proxy
				task.setProxy(newOpts.Proxy)
				task.Opts.Count, task.Opts.Depth, task.Opts.URLParallel, task.Opts.Sorting = newOpts.Count, newOpts.Depth, newOpts.URLParallel, newOpts.Sorting
				task.Body = crawl
				task.Opts.FreqWindow, task.Opts.FreqLimit = newOpts.FreqWindow, newOpts.FreqLimit
				task.Opts.MinSizeKB, task.Opts.MaxSizeKB = newOpts.MinSizeKB, newOpts.MaxSizeKB
				task.Opts.AllowedExts, task.Opts.Tiers, task.Opts.Orientations = newOpts.AllowedExts, newOpts.Tiers, newOpts.Orientations
				task.log("已应用暂停期间修改的参数")
			}
			if task.addSource != nil {
				task.adding.Store(true)
				go func() {
					defer task.adding.Store(false)
					defer func() {
						if r := recover(); r != nil {
							task.log(fmt.Sprintf("追加采集出错: %v", r))
						}
					}()
					task.addSource(crawl)
				}()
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
