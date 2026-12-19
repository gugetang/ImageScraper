package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------------------------------------------------------- OpenList

type openListClient struct {
	base, username, password, token string
}

func (c *openListClient) api(path string, payload any, method string, raw []byte, headers map[string]string, timeout time.Duration) (map[string]any, int, error) {
	var body io.Reader
	if raw != nil {
		body = bytes.NewReader(raw)
	} else if payload != nil {
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	if c.token != "" {
		req.Header.Set("Authorization", c.token)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(data) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	return out, resp.StatusCode, nil
}

func (c *openListClient) login() error {
	res, _, err := c.api("/api/auth/login", map[string]any{"username": c.username, "password": c.password}, "POST", nil, nil, 60*time.Second)
	if err != nil {
		return err
	}
	if num(res["code"]) != 200 {
		return fmt.Errorf("登录失败: %v", res["message"])
	}
	data, _ := res["data"].(map[string]any)
	c.token, _ = data["token"].(string)
	return nil
}

func (c *openListClient) ensureDir(remoteDir string) {
	cur := ""
	for _, part := range strings.Split(remoteDir, "/") {
		if part == "" {
			continue
		}
		cur += "/" + part
		_, _, _ = c.api("/api/fs/mkdir", map[string]any{"path": cur}, "POST", nil, nil, 60*time.Second)
	}
}

func (c *openListClient) uploadFile(localPath, remoteDir string) (string, error) {
	if c.token == "" {
		if err := c.login(); err != nil {
			return "", err
		}
	}
	name := filepath.Base(localPath)
	remotePath := strings.TrimSuffix(remoteDir, "/") + "/" + name
	data, err := os.ReadFile(localPath)
	if err != nil {
		return "", err
	}
	put := func() (map[string]any, int, error) {
		return c.api("/api/fs/put", nil, "PUT", data, map[string]string{
			"File-Path":    url.PathEscape(remotePath),
			"Content-Type": "application/octet-stream",
		}, 300*time.Second)
	}
	res, code, err := put()
	if err == nil && code == 401 {
		c.token = ""
		if err := c.login(); err != nil {
			return "", err
		}
		res, _, err = put()
	}
	if err != nil {
		return "", err
	}
	if num(res["code"]) != 200 {
		return "", fmt.Errorf("上传失败 %s: %v", name, res["message"])
	}
	return remotePath, nil
}

func retryUpload(client *openListClient, path, remoteDir string, retries int, log func(string), task *Task) error {
	for attempt := 0; ; attempt++ {
		_, err := client.uploadFile(path, remoteDir)
		if err == nil {
			return nil
		}
		if attempt >= retries {
			return err
		}
		if task != nil {
			task.addRetrying()
		}
		log(fmt.Sprintf("上传重试 %d/%d %s", attempt+1, retries, filepath.Base(path)))
		time.Sleep(time.Duration(min(2*(attempt+1), 10)) * time.Second)
	}
}

// ---------------------------------------------------------------- 去重索引

const indexName = ".image_hashes.json"

type hashInfo struct {
	Rel      string `json:"rel"`
	Uploaded bool   `json:"uploaded"`
}
type hashIndex struct {
	Hashes map[string]*hashInfo `json:"hashes"`
	URLs   map[string]string    `json:"urls"`
	NoScan bool                 `json:"no_scan,omitempty"`
}

func loadHashIndex(saveRoot string, log func(string)) *hashIndex {
	index := &hashIndex{Hashes: map[string]*hashInfo{}, URLs: map[string]string{}}
	if data, err := os.ReadFile(filepath.Join(saveRoot, indexName)); err == nil {
		_ = json.Unmarshal(data, index)
		if index.Hashes == nil {
			index.Hashes = map[string]*hashInfo{}
		}
		if index.URLs == nil {
			index.URLs = map[string]string{}
		}
	}
	dead := map[string]bool{}
	for h, info := range index.Hashes {
		if !info.Uploaded {
			if _, err := os.Stat(filepath.Join(saveRoot, info.Rel)); err != nil {
				dead[h] = true
			}
		}
	}
	for h := range dead {
		delete(index.Hashes, h)
	}
	if len(dead) > 0 {
		for u, h := range index.URLs {
			if dead[h] {
				delete(index.URLs, u)
			}
		}
	}
	known := map[string]bool{}
	for _, info := range index.Hashes {
		known[info.Rel] = true
	}
	added := 0
	if !index.NoScan {
		_ = filepath.Walk(saveRoot, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !imageExts[strings.ToLower(filepath.Ext(path))] {
				return nil
			}
			rel, _ := filepath.Rel(saveRoot, path)
			rel = filepath.ToSlash(rel)
			if known[rel] {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return nil
			}
			h := md5.New()
			_, _ = io.Copy(h, f)
			f.Close()
			digest := hex.EncodeToString(h.Sum(nil))
			if _, ok := index.Hashes[digest]; !ok {
				index.Hashes[digest] = &hashInfo{Rel: rel}
			}
			added++
			return nil
		})
	}
	if added > 0 && log != nil {
		log(fmt.Sprintf("去重索引补建：扫描到 %d 张已有图片", added))
		saveHashIndex(saveRoot, index)
	}
	return index
}

func saveHashIndex(saveRoot string, index *hashIndex) {
	_ = os.MkdirAll(saveRoot, 0o755)
	data, err := json.Marshal(index)
	if err != nil {
		return
	}
	tmp := filepath.Join(saveRoot, indexName+".tmp")
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(saveRoot, indexName))
	}
}

func markUploaded(saveRoot, rel string) {
	index := loadHashIndex(saveRoot, nil)
	for _, info := range index.Hashes {
		if info.Rel == rel {
			info.Uploaded = true
		}
	}
	saveHashIndex(saveRoot, index)
}

// ---------------------------------------------------------------- 任务

type Task struct {
	ID        int
	Title     string
	CreatedAt string
	Body      map[string]any
	Opts      *crawlOpts

	mu            sync.Mutex
	status        string
	paused        bool
	cancelled     bool
	resumeCh      chan struct{}
	total, done   int
	ok, skipped   int
	failed        int
	uploaded      int
	uploadTotal   int
	uploadDone    int
	uploadFailed  int
	uploadSkipped int
	deduped       int
	deleted       int
	retrying      int
	logs          []string
	urls          []map[string]string
	current       string

	addSource func(map[string]any)
	adding    atomic.Bool
}

var taskSeq atomic.Int64
var tasksMu sync.Mutex
var tasks []*Task

func newTask(title string) *Task {
	return &Task{
		ID: int(taskSeq.Add(1)), Title: title, status: "running",
		CreatedAt: time.Now().Format("15:04:05"), resumeCh: make(chan struct{}),
	}
}

func (t *Task) log(msg string) {
	t.mu.Lock()
	t.logs = append(t.logs, fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg))
	if len(t.logs) > 80 {
		t.logs = t.logs[len(t.logs)-80:]
	}
	t.mu.Unlock()
}

func (t *Task) pause() {
	t.mu.Lock()
	if !t.paused {
		t.paused = true
		t.resumeCh = make(chan struct{})
	}
	t.mu.Unlock()
	t.log("已暂停")
}

func (t *Task) resume() {
	t.mu.Lock()
	if t.paused {
		t.paused = false
		close(t.resumeCh)
	}
	t.mu.Unlock()
	t.log("已继续")
}

func (t *Task) waitIfPaused() {
	t.mu.Lock()
	paused, ch := t.paused, t.resumeCh
	t.mu.Unlock()
	if paused {
		<-ch
	}
}

func (t *Task) isCancelled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelled
}

func (t *Task) cancel() {
	t.mu.Lock()
	t.cancelled = true
	if t.paused {
		t.paused = false
		close(t.resumeCh)
	}
	t.mu.Unlock()
	t.log("已取消")
}

func (t *Task) addRetrying() { t.mu.Lock(); t.retrying++; t.mu.Unlock() }

func (t *Task) toDict() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	status := t.status
	if t.cancelled {
		status = "cancelled"
	} else if status == "running" && t.paused {
		status = "paused"
	}
	logs := t.logs
	if len(logs) > 30 {
		logs = logs[len(logs)-30:]
	}
	urls := make([]map[string]string, len(t.urls))
	copy(urls, t.urls)
	body := t.Body
	if body == nil {
		body = map[string]any{}
	}
	return map[string]any{
		"id": t.ID, "title": t.Title, "status": status,
		"total": t.total, "done": t.done, "ok": t.ok, "skipped": t.skipped,
		"failed": t.failed, "uploaded": t.uploaded, "upload_total": t.uploadTotal,
		"upload_done": t.uploadDone, "upload_failed": t.uploadFailed,
		"upload_skipped": t.uploadSkipped, "deduped": t.deduped,
		"deleted": t.deleted, "body": body, "retrying": t.retrying,
		"logs": append([]string{}, logs...), "urls": urls,
		"current": t.current, "created_at": t.CreatedAt,
	}
}

// ---------------------------------------------------------------- 采集任务

func runCrawlTask(task *Task, opts *crawlOpts) {
	activeProxy = opts.Proxy
	defer func() {
		clearPending()
		if opts.TestOnly {
			tasksMu.Lock()
			var kept []*Task
			for _, x := range tasks {
				if x != task {
					kept = append(kept, x)
				}
			}
			tasks = kept
			tasksMu.Unlock()
		}
		task.mu.Lock()
		status, ok, skipped, failed, uploaded := task.status, task.ok, task.skipped, task.failed, task.uploaded
		task.mu.Unlock()
		if status == "done" {
			go tgNotify(fmt.Sprintf("✅ %s 任务完成：%s\n成功 %d，跳过 %d，失败 %d，已上传 %d", siteName(), task.Title, ok, skipped, failed, uploaded), true)
		} else if status == "failed" {
			go tgNotify(fmt.Sprintf("❌ %s 任务失败：%s", siteName(), task.Title), true)
		}
	}()
	cfgMu.RLock()
	saveRoot := cfg.SaveDir
	subdirByCat := cfg.SubdirByCategory
	dedupe := cfg.Dedupe
	concurrency := cfg.Concurrency
	olCfg := cfg.OpenList
	cfgMu.RUnlock()
	if opts.SaveDir != "" {
		saveRoot = opts.SaveDir
	}
	saveDir := saveRoot
	if subdirByCat && opts.Subdir != "" {
		saveDir = filepath.Join(saveRoot, opts.Subdir)
	}
	_ = os.MkdirAll(saveDir, 0o755)

	var images []imgItem
	seenURLs := map[string]bool{}
	var seenMu sync.Mutex
	addFound := func(found []imgItem, sub string, hasSub bool) {
		seenMu.Lock()
		defer seenMu.Unlock()
		for _, it := range found {
			if !it.HasSub && hasSub {
				it.Sub, it.HasSub = sub, true
			}
			if !seenURLs[it.URL] {
				seenURLs[it.URL] = true
				images = append(images, it)
			}
		}
	}

	count := opts.Count
	if count == 0 {
		count = 1000000000
	}
	presets := []Category{}
	for _, c := range allCategories() {
		for _, k := range opts.Categories {
			if c.Key == k {
				presets = append(presets, c)
			}
		}
	}
	setCurrent := func(s string) { task.mu.Lock(); task.current = s; task.mu.Unlock() }
	if opts.Keyword != "" {
		setCurrent(fmt.Sprintf("关键词「%s」正在采集中", opts.Keyword))
		task.log(fmt.Sprintf("关键词「%s」搜索中…", opts.Keyword))
		var first *Category
		if len(presets) > 0 {
			first = &presets[0]
		}
		addFound(collectFromCategory(first, opts.Keyword, opts.Sorting, count, opts.MinSizeKB, task.log, opts.Tiers), "", false)
	}
	if opts.Keyword == "" || len(presets) > 0 {
		for i := range presets {
			preset := presets[i]
			setCurrent(fmt.Sprintf("分类「%s」正在采集中", preset.Name))
			task.log(fmt.Sprintf("分类「%s」搜索中…", preset.Name))
			addFound(collectFromCategory(&preset, "", opts.Sorting, count, opts.MinSizeKB, task.log, opts.Tiers), cleanTagRe.ReplaceAllString(preset.Name, "_"), true)
		}
	}

	pageURLs := opts.URLs
	task.mu.Lock()
	task.urls = nil
	for _, u := range pageURLs {
		task.urls = append(task.urls, map[string]string{"url": u, "state": "pending"})
	}
	task.mu.Unlock()

	type urlResult struct {
		host  string
		found []imgItem
	}
	crawlOneURL := func(idx int, pageURL string) urlResult {
		task.mu.Lock()
		if idx < len(task.urls) {
			task.urls[idx]["state"] = "active"
		}
		task.current = pageURL + " 正在采集中"
		task.mu.Unlock()
		host := ""
		if u, err := url.Parse(pageURL); err == nil {
			host = u.Host
		}
		var found []imgItem
		if strings.Contains(host, "konachan.net") {
			task.log("konachan API 采集（post.json 分页）")
			found = collectKonachan(pageURL, opts.Count, task.log, task)
		} else if strings.Contains(host, "veil.ortlinde.com") {
			n := opts.Count
			if n == 0 {
				task.log(fmt.Sprintf("veil API 采集 %s（不限制，抽到重复为止）", pageURL))
			} else {
				task.log(fmt.Sprintf("veil API 采集 %s（抽 %d 套）", pageURL, n))
			}
			found = collectVeilAPI(pageURL, n, task.log, task)
		} else if opts.CrawlAll {
			task.log(fmt.Sprintf("整站采集 %s（递归所有同站页面，最多 2000 页）", pageURL))
			found = collectGenericAPI(pageURL, opts.Count, task.log, task)
			if len(found) == 0 {
				found = collectFromURL(pageURL, 999, 2000, task.log, task)
			}
		} else {
			task.log("采集 " + pageURL)
			found = collectFromURL(pageURL, opts.Depth, 50, task.log, task)
		}
		task.mu.Lock()
		if idx < len(task.urls) {
			task.urls[idx]["state"] = "done"
		}
		task.mu.Unlock()
		return urlResult{host, found}
	}
	results := make([]urlResult, len(pageURLs))
	if opts.URLParallel && len(pageURLs) > 1 {
		task.log(fmt.Sprintf("%d 个网址同时采集", len(pageURLs)))
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for i, u := range pageURLs {
			wg.Add(1)
			go func(i int, u string) {
				defer wg.Done()
				sem <- struct{}{}
				results[i] = crawlOneURL(i, u)
				<-sem
			}(i, u)
		}
		wg.Wait()
	} else {
		for i, u := range pageURLs {
			results[i] = crawlOneURL(i, u)
		}
	}
	var urlImages []imgItem
	seenMu.Lock()
	for _, r := range results {
		for _, it := range r.found {
			if !it.HasSub {
				it.Sub, it.HasSub = r.host, true
			}
			if !seenURLs[it.URL] {
				seenURLs[it.URL] = true
				urlImages = append(urlImages, it)
			}
		}
	}
	seenMu.Unlock()
	if opts.CrawlAll || opts.URLCount == 0 {
		images = append(images, urlImages...)
		if len(images) > 20000 {
			images = images[:20000]
		}
	} else {
		if len(urlImages) > opts.URLCount {
			urlImages = urlImages[:opts.URLCount]
		}
		images = append(images, urlImages...)
		if len(images) > 1000 {
			images = images[:1000]
		}
	}

	task.mu.Lock()
	task.total = len(images)
	task.current = "正在下载图片"
	task.mu.Unlock()
	task.log(fmt.Sprintf("共 %d 张，保存到 %s", len(images), saveDir))
	if len(images) == 0 {
		task.mu.Lock()
		task.status = "done"
		task.mu.Unlock()
		return
	}

	var index *hashIndex
	if dedupe {
		index = loadHashIndex(saveRoot, task.log)
		task.log(fmt.Sprintf("去重索引已有 %d 张，已下载的会自动跳过", len(index.Hashes)))
	}
	seenHashes := map[string]bool{}
	usedNames := map[string]bool{}
	knownNames := map[string]bool{}
	if dedupe && index != nil {
		for _, info := range index.Hashes {
			knownNames[filepath.Base(info.Rel)] = true
		}
	}
	var stateMu sync.Mutex
	var throttleMu sync.Mutex
	var throttleLast time.Time
	var freqMu sync.Mutex
	var freqTimes []time.Time
	var savedFiles []string
	uploadQueue := make(chan string, 1024)

	downloadOne := func(item imgItem) string {
		sub, hasSub := opts.Subdir, opts.Subdir != ""
		if item.HasSub {
			sub, hasSub = item.Sub, true
		}
		itemDir := saveRoot
		if subdirByCat && hasSub && sub != "" {
			itemDir = filepath.Join(saveRoot, sub)
		}
		_ = os.MkdirAll(itemDir, 0o755)
		task.waitIfPaused()
		bump := func(fn func()) { task.mu.Lock(); fn(); task.mu.Unlock() }
		if opts.TestOnly {
			bump(func() { task.done++; task.ok++ })
			return "测试采集"
		}
		task.mu.Lock()
		cancelled := task.cancelled
		task.mu.Unlock()
		if cancelled {
			bump(func() { task.done++ })
			return "已取消"
		}
		if opts.Interval > 0 {
			throttleMu.Lock()
			wait := time.Until(throttleLast.Add(time.Duration(opts.Interval * float64(time.Second))))
			if wait > 0 {
				time.Sleep(wait)
			}
			throttleLast = time.Now()
			throttleMu.Unlock()
		}
		skip := func(reason string, dedup bool) string {
			bump(func() {
				task.skipped++
				task.done++
				if dedup {
					task.deduped++
				}
			})
			return reason
		}
		if dedupe && index != nil {
			stateMu.Lock()
			_, known := index.URLs[item.URL]
			stateMu.Unlock()
			if known {
				return skip("跳过（已下载过）"+item.URL, true)
			}
		}
		urlName := ""
		if u, err := url.Parse(item.URL); err == nil {
			urlName = filepath.Base(u.Path)
		}
		if dedupe && urlName != "" {
			stateMu.Lock()
			known := knownNames[urlName]
			stateMu.Unlock()
			if known {
				return skip("跳过（已下载过）"+urlName, true)
			}
		}
		if len(opts.AllowedExts) > 0 && urlName != "" {
			ext0 := strings.ToLower(filepath.Ext(urlName))
			if imageExts[ext0] && !opts.AllowedExts[ext0] {
				return skip("跳过（格式不符）"+urlName, false)
			}
		}
		if opts.FreqWindow > 0 && opts.FreqLimit > 0 {
			for {
				freqMu.Lock()
				now := time.Now()
				cut := now.Add(-time.Duration(opts.FreqWindow * float64(time.Second)))
				kept := freqTimes[:0]
				for _, t := range freqTimes {
					if t.After(cut) {
						kept = append(kept, t)
					}
				}
				freqTimes = kept
				if len(freqTimes) < opts.FreqLimit {
					freqTimes = append(freqTimes, now)
					freqMu.Unlock()
					break
				}
				wait := time.Until(freqTimes[0].Add(time.Duration(opts.FreqWindow * float64(time.Second))))
				freqMu.Unlock()
				if wait > 5*time.Second {
					wait = 5 * time.Second
				}
				time.Sleep(wait)
			}
		}
		var data []byte
		var ctype string
		for attempt := 0; ; attempt++ {
			var err error
			data, ctype, _, err = fetch(item.URL, item.Referer, 30*time.Second)
			if err == nil {
				break
			}
			if attempt >= opts.RetryCount {
				bump(func() { task.failed++; task.done++ })
				return fmt.Sprintf("失败 %s (%v)", item.URL, err)
			}
			task.addRetrying()
			task.log(fmt.Sprintf("重试 %d/%d %s", attempt+1, opts.RetryCount, item.URL))
			time.Sleep(time.Duration(min(2*(attempt+1), 10)) * time.Second)
		}
		ext := ""
		if u, err := url.Parse(item.URL); err == nil {
			ext = strings.ToLower(filepath.Ext(u.Path))
		}
		if ctype != "" && !strings.HasPrefix(ctype, "image/") && !imageExts[ext] {
			return skip("跳过（不是图片）"+item.URL, false)
		}
		if len(data) < opts.MinSizeKB*1024 {
			return skip(fmt.Sprintf("跳过（太小 %dKB）%s", len(data)/1024, item.URL), false)
		}
		if opts.MaxSizeKB > 0 && len(data) > opts.MaxSizeKB*1024 {
			return skip(fmt.Sprintf("跳过（太大 %dKB）%s", len(data)/1024, item.URL), false)
		}
		if len(opts.Tiers) > 0 || len(opts.Orientations) > 0 {
			w, h, known := imageDimensions(data)
			if known && len(opts.Tiers) > 0 && !resolutionOK(w, h, true, opts.Tiers) {
				return skip(fmt.Sprintf("跳过（画质 %dx%d 不在选中档位）%s", w, h, item.URL), false)
			}
			if known && len(opts.Orientations) > 0 {
				orient, label := "square", "方图"
				if w > h {
					orient, label = "landscape", "横屏"
				} else if h > w {
					orient, label = "portrait", "竖屏"
				}
				if !opts.Orientations[orient] {
					return skip(fmt.Sprintf("跳过（方向 %s %dx%d 不在选中）%s", label, w, h, item.URL), false)
				}
			}
		}
		sum := md5.Sum(data)
		digest := hex.EncodeToString(sum[:])
		name := safeFilename(item.URL, ctype)
		if len(opts.AllowedExts) > 0 && !opts.AllowedExts[strings.ToLower(filepath.Ext(name))] {
			return skip("跳过（格式不符）"+name, false)
		}
		stateMu.Lock()
		if seenHashes[digest] {
			stateMu.Unlock()
			return skip("跳过（内容重复）"+name, true)
		}
		if dedupe && index != nil {
			if _, ok := index.Hashes[digest]; ok {
				index.URLs[item.URL] = digest
				stateMu.Unlock()
				return skip("跳过（已下载过，内容相同）"+name, true)
			}
		}
		seenHashes[digest] = true
		if usedNames[name] {
			if _, err := os.Stat(filepath.Join(itemDir, name)); err == nil {
				// 同 Python：used 或已存在才改名（此处 used 已满足）
			}
			e := filepath.Ext(name)
			name = strings.TrimSuffix(name, e) + "_" + digest[:8] + e
		} else if _, err := os.Stat(filepath.Join(itemDir, name)); err == nil {
			e := filepath.Ext(name)
			name = strings.TrimSuffix(name, e) + "_" + digest[:8] + e
		}
		usedNames[name] = true
		stateMu.Unlock()
		path := filepath.Join(itemDir, name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			bump(func() { task.failed++; task.done++ })
			return fmt.Sprintf("失败（写入）%s (%v)", name, err)
		}
		bump(func() { task.ok++; task.done++ })
		stateMu.Lock()
		savedFiles = append(savedFiles, path)
		knownNames[name] = true
		if dedupe && index != nil {
			rel, _ := filepath.Rel(saveRoot, path)
			index.Hashes[digest] = &hashInfo{Rel: filepath.ToSlash(rel)}
			index.URLs[item.URL] = digest
		}
		stateMu.Unlock()
		uploadQueue <- path
		return fmt.Sprintf("完成 %s (%dKB)", name, len(data)/1024)
	}

	if opts.Interval > 0 {
		task.log(fmt.Sprintf("采集间隔 %v 秒", opts.Interval))
	}
	workers := concurrency
	if workers < 1 {
		workers = 8
	}
	if workers > 64 {
		workers = 64
	}
	task.log(fmt.Sprintf("下载并发数 %d", workers))

	uploadEnabled := opts.Upload
	task.mu.Lock()
	task.uploadTotal = task.total
	task.mu.Unlock()
	olEnabled, _ := olCfg["enabled"].(bool)
	olURL, _ := olCfg["url"].(string)
	olUser, _ := olCfg["username"].(string)
	olPass, _ := olCfg["password"].(string)
	if uploadEnabled {
		if _, has := olCfg["enabled"]; has && !olEnabled {
			task.log("OpenList 已关闭，跳过上传")
			uploadEnabled = false
		} else if olURL == "" || olUser == "" {
			task.log("未配置 OpenList，跳过上传")
			uploadEnabled = false
		}
	}
	var uploaderDone chan struct{}
	if uploadEnabled {
		remoteBase, _ := olCfg["remote_dir"].(string)
		if remoteBase == "" {
			remoteBase = "/images"
		}
		remoteBase = strings.TrimSuffix(remoteBase, "/")
		deleteAfter, _ := olCfg["delete_after_upload"].(bool)
		uploaderDone = make(chan struct{})
		go func() {
			defer close(uploaderDone)
			client := &openListClient{base: strings.TrimSuffix(olURL, "/"), username: olUser, password: olPass}
			if err := client.login(); err != nil {
				task.log(fmt.Sprintf("OpenList 连接失败 (%v)", err))
				for range uploadQueue {
					task.mu.Lock()
					task.uploadFailed++
					task.uploadDone++
					task.mu.Unlock()
				}
				return
			}
			ensured := map[string]bool{}
			for path := range uploadQueue {
				task.waitIfPaused()
				task.mu.Lock()
				cancelled := task.cancelled
				task.mu.Unlock()
				if cancelled {
					task.mu.Lock()
					task.uploadDone++
					task.mu.Unlock()
					continue
				}
				relDir, _ := filepath.Rel(saveRoot, filepath.Dir(path))
				remoteDir := remoteBase
				if relDir != "." {
					remoteDir += "/" + filepath.ToSlash(relDir)
				}
				if !ensured[remoteDir] {
					client.ensureDir(remoteDir)
					ensured[remoteDir] = true
				}
				if err := retryUpload(client, path, remoteDir, opts.RetryCount, task.log, task); err != nil {
					task.mu.Lock()
					task.uploadFailed++
					task.uploadDone++
					task.mu.Unlock()
					task.log(fmt.Sprintf("上传失败 %s (%v)", filepath.Base(path), err))
					continue
				}
				task.mu.Lock()
				task.uploaded++
				task.uploadDone++
				task.mu.Unlock()
				task.log("已上传 " + filepath.Base(path))
				if deleteAfter {
					_ = os.Remove(path)
					task.mu.Lock()
					task.deleted++
					task.mu.Unlock()
					if dedupe && index != nil {
						rel, _ := filepath.Rel(saveRoot, path)
						rel = filepath.ToSlash(rel)
						stateMu.Lock()
						for _, info := range index.Hashes {
							if info.Rel == rel {
								info.Uploaded = true
							}
						}
						stateMu.Unlock()
					}
					task.log("已删除本地 " + filepath.Base(path))
				}
			}
		}()
	}

	downloadQueue := make(chan imgItem, 1024)
	for _, it := range images {
		downloadQueue <- it
	}
	srcCats := map[string]bool{}
	for _, k := range opts.Categories {
		srcCats[k] = true
	}
	srcURLs := map[string]bool{}
	for _, u := range opts.URLs {
		srcURLs[u] = true
	}
	srcKeyword := opts.Keyword
	var srcMu sync.Mutex
	task.addSource = func(body map[string]any) {
		newOpts, _, errStr := buildCrawlOpts(body)
		if errStr != "" {
			return
		}
		var added []imgItem
		srcMu.Lock()
		defer srcMu.Unlock()
		for _, preset := range allCategories() {
			wanted := false
			for _, k := range newOpts.Categories {
				if k == preset.Key {
					wanted = true
				}
			}
			if !wanted || srcCats[preset.Key] {
				continue
			}
			srcCats[preset.Key] = true
			setCurrent(fmt.Sprintf("分类「%s」正在采集中", preset.Name))
			task.log(fmt.Sprintf("新增分类「%s」搜索中…", preset.Name))
			p := preset
			sub := cleanTagRe.ReplaceAllString(preset.Name, "_")
			for _, it := range collectFromCategory(&p, "", newOpts.Sorting, count, newOpts.MinSizeKB, task.log, newOpts.Tiers) {
				seenMu.Lock()
				if !seenURLs[it.URL] {
					seenURLs[it.URL] = true
					it.Sub, it.HasSub = sub, true
					added = append(added, it)
				}
				seenMu.Unlock()
			}
		}
		if newOpts.Keyword != "" && newOpts.Keyword != srcKeyword {
			srcKeyword = newOpts.Keyword
			setCurrent(fmt.Sprintf("关键词「%s」正在采集中", newOpts.Keyword))
			task.log(fmt.Sprintf("新增关键词「%s」搜索中…", newOpts.Keyword))
			for _, it := range collectFromCategory(nil, newOpts.Keyword, newOpts.Sorting, count, newOpts.MinSizeKB, task.log, newOpts.Tiers) {
				seenMu.Lock()
				if !seenURLs[it.URL] {
					seenURLs[it.URL] = true
					added = append(added, it)
				}
				seenMu.Unlock()
			}
		}
		for _, pageURL := range newOpts.URLs {
			if srcURLs[pageURL] {
				continue
			}
			srcURLs[pageURL] = true
			task.mu.Lock()
			task.urls = append(task.urls, map[string]string{"url": pageURL, "state": "active"})
			task.current = pageURL + " 正在采集中"
			task.mu.Unlock()
			task.log("新增网址采集 " + pageURL)
			host := ""
			if u, err := url.Parse(pageURL); err == nil {
				host = u.Host
			}
			var found []imgItem
			if strings.Contains(host, "konachan.net") {
				found = collectKonachan(pageURL, newOpts.Count, task.log, task)
			} else if strings.Contains(host, "veil.ortlinde.com") {
				found = collectVeilAPI(pageURL, newOpts.Count, task.log, task)
			} else {
				maxPages := 50
				depth := newOpts.Depth
				if newOpts.CrawlAll {
					depth, maxPages = 999, 2000
				}
				found = collectFromURL(pageURL, depth, maxPages, task.log, task)
			}
			task.mu.Lock()
			if len(task.urls) > 0 {
				task.urls[len(task.urls)-1]["state"] = "done"
			}
			task.mu.Unlock()
			for _, it := range found {
				if !it.HasSub {
					it.Sub, it.HasSub = host, true
				}
				seenMu.Lock()
				if !seenURLs[it.URL] {
					seenURLs[it.URL] = true
					added = append(added, it)
				}
				seenMu.Unlock()
			}
		}
		if len(added) > 0 {
			task.mu.Lock()
			task.total += len(added)
			task.uploadTotal = task.total
			task.mu.Unlock()
			for _, it := range added {
				downloadQueue <- it
			}
			task.log(fmt.Sprintf("已追加 %d 张到采集队列", len(added)))
		}
		setCurrent("正在下载图片")
	}

	var dlWG sync.WaitGroup
	for i := 0; i < workers; i++ {
		dlWG.Add(1)
		go func() {
			defer dlWG.Done()
			for it := range downloadQueue {
				func() {
					defer func() {
						if r := recover(); r != nil {
							task.log(fmt.Sprintf("失败 %s (%v)", it.URL, r))
						}
					}()
					task.log(downloadOne(it))
				}()
			}
		}()
	}
	for {
		task.mu.Lock()
		done, total, cancelled := task.done, task.total, task.cancelled
		task.mu.Unlock()
		if len(downloadQueue) == 0 && !task.adding.Load() && (done >= total || cancelled) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	close(downloadQueue)
	dlWG.Wait()
	if dedupe && index != nil {
		saveHashIndex(saveRoot, index)
	}
	close(uploadQueue)
	if uploaderDone != nil {
		<-uploaderDone
	} else {
		task.mu.Lock()
		task.uploadSkipped = len(savedFiles)
		task.uploadDone = len(savedFiles)
		task.mu.Unlock()
	}
	task.mu.Lock()
	task.uploadTotal = task.uploadDone
	if task.cancelled {
		task.status = "cancelled"
	} else {
		task.status = "done"
	}
	ok, skipped, failed, uploaded := task.ok, task.skipped, task.failed, task.uploaded
	cancelled := task.cancelled
	task.mu.Unlock()
	if dedupe && index != nil {
		saveHashIndex(saveRoot, index)
	}
	verb := "完成"
	if cancelled {
		verb = "已取消"
	}
	task.log(fmt.Sprintf("任务%s：成功 %d，跳过 %d，失败 %d，已上传 %d", verb, ok, skipped, failed, uploaded))
}

func startTask(title string, opts *crawlOpts, body map[string]any, queue bool) *Task {
	task := newTask(title)
	task.Opts = opts
	task.Body = body
	if body == nil {
		task.Body = map[string]any{}
	}
	tasksMu.Lock()
	tasks = append([]*Task{task}, tasks...)
	if len(tasks) > 20 {
		tasks = tasks[:20]
	}
	tasksMu.Unlock()
	saveTasks()
	if body != nil {
		savePending(body)
		cfgMu.Lock()
		cfg.LastCrawl = body
		cfgMu.Unlock()
		saveConfig()
		go tgNotify(fmt.Sprintf("▶️ %s 开始采集：%s", siteName(), title), true)
	}
	if queue {
		task.mu.Lock()
		task.status = "queued"
		task.mu.Unlock()
		task.log("已加入队列，等待前面的任务完成")
		go func() {
			for {
				tasksMu.Lock()
				busy := false
				for _, t := range tasks {
					if t == task {
						continue
					}
					t.mu.Lock()
					st := t.status
					t.mu.Unlock()
					if st == "running" || (st == "queued" && t.ID < task.ID) {
						busy = true
					}
				}
				tasksMu.Unlock()
				if !busy {
					break
				}
				time.Sleep(2 * time.Second)
			}
			task.mu.Lock()
			task.status = "running"
			task.mu.Unlock()
			runCrawlTask(task, opts)
		}()
	} else {
		go runCrawlTask(task, opts)
	}
	return task
}

func listLocalFiles(saveRoot string) []map[string]any {
	type item struct {
		m     map[string]any
		mtime int64
	}
	var items []item
	_ = filepath.Walk(saveRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(saveRoot, path)
		depth := strings.Count(rel, string(os.PathSeparator))
		if info.IsDir() {
			if depth > 3 {
				return filepath.SkipDir
			}
			return nil
		}
		if depth > 3 || !imageExts[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		items = append(items, item{map[string]any{
			"name": info.Name(), "rel": filepath.ToSlash(rel),
			"size_kb": info.Size() / 1024, "mtime": info.ModTime().Unix(),
		}, info.ModTime().Unix()})
		return nil
	})
	sort.Slice(items, func(i, j int) bool { return items[i].mtime > items[j].mtime })
	out := []map[string]any{}
	for i, it := range items {
		if i >= 120 {
			break
		}
		out = append(out, it.m)
	}
	return out
}
