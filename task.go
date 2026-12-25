package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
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
	ctx                             context.Context // 任务取消时中断上传请求
	mu                              sync.Mutex
	ensured                         map[string]bool
}

func (c *openListClient) api(path string, payload any, method string, raw []byte, headers map[string]string, timeout time.Duration) (map[string]any, int, error) {
	var body io.Reader
	if raw != nil {
		body = bytes.NewReader(raw)
	} else if payload != nil {
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	}
	return c.apiStream(path, payload != nil, method, body, -1, headers, timeout)
}

// apiStream 流式请求体（上传大文件不整文件读内存），contentLength<0 表示未知
func (c *openListClient) apiStream(path string, jsonBody bool, method string, body io.Reader, contentLength int64, headers map[string]string, timeout time.Duration) (map[string]any, int, error) {
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, 0, err
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	req.Header.Set("User-Agent", userAgent)
	if c.token != "" {
		req.Header.Set("Authorization", c.token)
	}
	if jsonBody {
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
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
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
	if c.token == "" {
		return fmt.Errorf("登录失败: 响应未返回 token")
	}
	return nil
}

// ensureDir 逐级建目录；已存在不算失败，其余错误返回给调用方记日志
func (c *openListClient) ensureDir(remoteDir string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ensured == nil {
		c.ensured = map[string]bool{}
	}
	if c.ensured[remoteDir] {
		return nil
	}
	cur := ""
	for _, part := range strings.Split(remoteDir, "/") {
		if part == "" {
			continue
		}
		cur += "/" + part
		res, _, err := c.api("/api/fs/mkdir", map[string]any{"path": cur}, "POST", nil, nil, 60*time.Second)
		if err != nil {
			return err
		}
		if code := num(res["code"]); code != 200 {
			msg := fmt.Sprint(res["message"])
			if !strings.Contains(strings.ToLower(msg), "exist") {
				return fmt.Errorf("mkdir %s: %s", cur, msg)
			}
		}
	}
	c.ensured[remoteDir] = true // 成功后才标记，失败下次重试
	return nil
}

func (c *openListClient) uploadFile(localPath, remoteDir string) (string, error) {
	if c.token == "" {
		if err := c.login(); err != nil {
			return "", err
		}
	}
	name := filepath.Base(localPath)
	remotePath := strings.TrimSuffix(remoteDir, "/") + "/" + name
	info, err := os.Stat(localPath)
	if err != nil {
		return "", err
	}
	put := func() (map[string]any, int, error) {
		f, err := os.Open(localPath)
		if err != nil {
			return nil, 0, err
		}
		defer f.Close()
		return c.apiStream("/api/fs/put", false, "PUT", f, info.Size(), map[string]string{
			"File-Path":    url.PathEscape(remotePath),
			"Content-Type": "application/octet-stream",
		}, 300*time.Second)
	}
	res, code, err := put()
	// token 过期：HTTP 401 或 JSON code=401 都重登重试一次
	if err == nil && (code == 401 || num(res["code"]) == 401) {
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
		// 全局上传上限 3（多任务共享）；退避等待在额度外，不堵其他任务
		release, aerr := acquireForTask(globalUploadSem, task)
		if aerr != nil {
			return aerr
		}
		if err := client.ensureDir(remoteDir); err != nil {
			release()
			if attempt >= retries {
				return err
			}
			if task != nil {
				task.addRetrying()
			}
			ok := sleepCancellable(task, retryBackoff(attempt+1), "重试等待")
			if task != nil {
				task.doneRetrying()
			}
			if !ok {
				return fmt.Errorf("已取消")
			}
			continue
		}
		_, err := client.uploadFile(path, remoteDir)
		release()
		if err == nil {
			return nil
		}
		if attempt >= retries {
			return err
		}
		if task != nil && task.isCancelled() {
			return fmt.Errorf("已取消")
		}
		if task != nil {
			task.addRetrying()
		}
		log(fmt.Sprintf("上传重试 %d/%d %s", attempt+1, retries, filepath.Base(path)))
		ok := sleepCancellable(task, retryBackoff(attempt+1), "重试等待")
		if task != nil {
			task.doneRetrying()
		}
		if !ok {
			return fmt.Errorf("已取消")
		}
	}
}

// ---------------------------------------------------------------- 去重索引

const indexName = ".image_hashes.json"

type hashInfo struct {
	Rel      string `json:"rel"`
	Uploaded bool   `json:"uploaded"`
	Size     int64  `json:"size,omitempty"`
	ModTime  int64  `json:"mtime,omitempty"`
	Source   string `json:"source,omitempty"` // 来源站 host（同网址清空哈希按域名匹配）
}
type hashIndex struct {
	Hashes map[string]*hashInfo `json:"hashes"`
	URLs   map[string]string    `json:"urls"`
	NoScan bool                 `json:"no_scan,omitempty"`
	// Cleared 已清空的哈希墓碑：本地图片保留时重启扫描不能把哈希加回来，
	// 否则同网址重新采集又被去重；图片重新下载保存时移除墓碑。
	Cleared map[string]bool `json:"cleared,omitempty"`
	// Reserved 内容哈希全局预留（不落盘）：两任务同内容并发只写一份
	Reserved map[string]bool `json:"-"`
}

// 去重索引全局单例（按保存目录）：所有任务/markUploaded/删除共用同一份，
// indexMu 串行化 load/save 与增量修改，避免多写者互相覆盖
var indexMu sync.Mutex
var indexRegistry = map[string]*hashIndex{}

// getHashIndex 返回共享索引（首次加载+扫描，之后复用）
func getHashIndex(saveRoot string, log func(string)) *hashIndex {
	saveRoot = canonicalSaveRoot(saveRoot)
	indexMu.Lock()
	defer indexMu.Unlock()
	if idx, ok := indexRegistry[saveRoot]; ok {
		return idx
	}
	idx := loadHashIndexLocked(saveRoot, log)
	indexRegistry[saveRoot] = idx
	return idx
}

// resetHashIndex 清空索引（clear-traces 用）
func resetHashIndex(saveRoot string) {
	saveRoot = canonicalSaveRoot(saveRoot)
	indexMu.Lock()
	defer indexMu.Unlock()
	idx, ok := indexRegistry[saveRoot]
	if !ok {
		idx = &hashIndex{}
		indexRegistry[saveRoot] = idx
	}
	// 原地清空同一对象：运行中任务持有旧指针也不会把旧索引写回
	idx.Hashes = map[string]*hashInfo{}
	idx.URLs = map[string]string{}
	idx.Cleared = map[string]bool{}
	idx.NoScan = true
	saveHashIndexLocked(saveRoot, idx)
}

func loadHashIndexLocked(saveRoot string, log func(string)) *hashIndex {
	saveRoot = canonicalSaveRoot(saveRoot)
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
		if info == nil {
			dead[h] = true
			continue
		}
		if clean, ok := safeRelPath(info.Rel); ok {
			info.Rel = clean
		} else {
			dead[h] = true
			continue
		}
		if !info.Uploaded {
			full, ok := safeJoinWithin(saveRoot, info.Rel)
			if !ok {
				dead[h] = true
			} else if _, err := os.Stat(full); err != nil {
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
	known := map[string]string{} // rel -> digest
	for digest, info := range index.Hashes {
		if info != nil {
			known[info.Rel] = digest
		}
	}
	added, changed := 0, false
	if !index.NoScan {
		_ = filepath.Walk(saveRoot, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !imageExts[strings.ToLower(filepath.Ext(path))] {
				return nil
			}
			rel, _ := filepath.Rel(saveRoot, path)
			rel = filepath.ToSlash(rel)
			if digest, ok := known[rel]; ok {
				hi := index.Hashes[digest]
				// size+mtime 未变跳过重算哈希（大图库启动优化）；
				// 旧索引无元数据时信任已有条目并补记，下次起可跳过
				if hi.Size == 0 && hi.ModTime == 0 {
					hi.Size, hi.ModTime = info.Size(), info.ModTime().Unix()
					changed = true
					return nil
				}
				if hi.Size == info.Size() && hi.ModTime == info.ModTime().Unix() {
					return nil
				}
				// 内容被替换：重算并更新索引（保留 Uploaded 标记）
				f, err := os.Open(path)
				if err != nil {
					return nil
				}
				h := md5.New()
				_, _ = io.Copy(h, f)
				f.Close()
				nd := hex.EncodeToString(h.Sum(nil))
				if nd != digest {
					uploaded := hi.Uploaded
					delete(index.Hashes, digest)
					for u, d := range index.URLs {
						if d == digest {
							index.URLs[u] = nd
						}
					}
					index.Hashes[nd] = &hashInfo{Rel: rel, Uploaded: uploaded, Size: info.Size(), ModTime: info.ModTime().Unix()}
				} else {
					hi.Size, hi.ModTime = info.Size(), info.ModTime().Unix()
				}
				changed = true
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
			if index.Cleared[digest] {
				return nil // 已清空哈希的保留图片，扫描不回填
			}
			if _, ok := index.Hashes[digest]; !ok {
				index.Hashes[digest] = &hashInfo{Rel: rel, Size: info.Size(), ModTime: info.ModTime().Unix()}
				added++ // 只计真正新增，重复内容不虚报
			}
			changed = true
			return nil
		})
	}
	if added > 0 && log != nil {
		log(fmt.Sprintf("去重索引补建：扫描到 %d 张已有图片", added))
	}
	if changed {
		saveHashIndexLocked(saveRoot, index)
	}
	return index
}

// saveHashIndexLocked 调用方须持有 indexMu；原子写+fsync，失败记日志不静默。
func saveHashIndexLocked(saveRoot string, index *hashIndex) {
	saveRoot = canonicalSaveRoot(saveRoot)
	data, err := json.Marshal(index)
	if err != nil {
		log.Printf("警告：去重索引序列化失败: %v", err)
		return
	}
	if err := atomicWriteFile(filepath.Join(saveRoot, indexName), data, 0o600); err != nil {
		log.Printf("警告：去重索引保存失败: %v", err)
	}
}

// saveHashIndex 串行化落盘（增量 flush 与任务结束共用）
func saveHashIndex(saveRoot string, index *hashIndex) {
	indexMu.Lock()
	defer indexMu.Unlock()
	saveHashIndexLocked(saveRoot, index)
}

// pipeRoom 流水线限额：全部采集模式都不兜底，无总量上限，采到队列空为止
// （每词数量 count 在来源采集层按用户显式值限制，0=不限）；
// 仅用户显式设的 url_count 仍限网址图数量。
func pipeRoom(crawlAll bool, depth, enqueued, urlEnqueued, urlCount int, isURL bool) (room int, limited bool) {
	if isURL && urlCount > 0 {
		room = urlCount - urlEnqueued
		if room < 0 {
			room = 0
		}
		return room, true
	}
	return 0, false
}

func markUploaded(saveRoot, rel string) {
	index := getHashIndex(saveRoot, nil)
	indexMu.Lock()
	defer indexMu.Unlock()
	for _, info := range index.Hashes {
		if info != nil && info.Rel == rel {
			info.Uploaded = true
		}
	}
	saveHashIndexLocked(canonicalSaveRoot(saveRoot), index)
}

// ---------------------------------------------------------------- 同网址清空哈希
//
// 关闭任务标签只删任务记录，哈希保留；重新添加同网址采集会被去重跳过。
// 开始采集时若网址域名已有哈希记录，前端提示可清空该网址哈希重新采集：
// 只清该域名相关的哈希/URL 记录（已下载图片保留、云盘不动），其它网址不受影响。

// registrableDomain 取可注册域名（www.xsnvshen.com / img.xsnvshen.com -> xsnvshen.com；
// co.jp 这类二级后缀保留三段），用于同站匹配。
func registrableDomain(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimPrefix(host, "www.")
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	parts := strings.Split(host, ".")
	if len(parts) <= 2 {
		return host
	}
	second := map[string]bool{"co": true, "com": true, "net": true, "org": true, "ac": true, "gov": true, "edu": true, "ne": true, "or": true}
	if len(parts[len(parts)-1]) == 2 && second[parts[len(parts)-2]] && len(parts) >= 3 {
		return strings.Join(parts[len(parts)-3:], ".")
	}
	return strings.Join(parts[len(parts)-2:], ".")
}

func hostOf(raw string) string {
	if p, err := url.Parse(strings.TrimSpace(raw)); err == nil && p.Host != "" {
		return p.Host
	}
	return ""
}

// itemSourceHost 图片来源站 host：页面 Referer 优先，其次标签子目录首段（host/标签），最后图片自身 host
func itemSourceHost(item imgItem, sub string) string {
	if h := hostOf(item.Referer); h != "" {
		return h
	}
	if first, _, _ := strings.Cut(sub, "/"); strings.Contains(first, ".") {
		return first
	}
	return hostOf(item.URL)
}

// hashDomainsOf 一条哈希记录可归属的域名集合：Source、保存路径首段（host 目录）、图片 URL host
func hashDomainsOf(info *hashInfo, imgURLs []string) map[string]bool {
	out := map[string]bool{}
	add := func(host string) {
		if host != "" {
			out[registrableDomain(host)] = true
		}
	}
	if info != nil {
		add(info.Source)
		if first, _, _ := strings.Cut(info.Rel, "/"); strings.Contains(first, ".") {
			add(first)
		}
	}
	for _, u := range imgURLs {
		add(hostOf(u))
	}
	return out
}

// matchingHashDigests 返回与给定网址同域名的哈希 digest -> 域名（调用方持有 indexMu）
func matchingHashDigests(index *hashIndex, urls []string) map[string]string {
	want := map[string]bool{}
	for _, u := range urls {
		if h := hostOf(u); h != "" {
			want[registrableDomain(h)] = true
		}
	}
	out := map[string]string{}
	if len(want) == 0 {
		return out
	}
	urlsByDigest := map[string][]string{}
	for u, d := range index.URLs {
		urlsByDigest[d] = append(urlsByDigest[d], u)
	}
	for digest, info := range index.Hashes {
		for dom := range hashDomainsOf(info, urlsByDigest[digest]) {
			if want[dom] {
				out[digest] = dom
				break
			}
		}
	}
	return out
}

type hashOverlap struct {
	Host  string `json:"host"`
	Count int    `json:"count"`
}

// hashOverlapForURLs 查给定网址域名已有的哈希记录数（无重叠返回空）
func hashOverlapForURLs(saveRoot string, urls []string) []hashOverlap {
	index := getHashIndex(saveRoot, nil)
	indexMu.Lock()
	defer indexMu.Unlock()
	counts := map[string]int{}
	for _, dom := range matchingHashDigests(index, urls) {
		counts[dom]++
	}
	var out []hashOverlap
	for dom, n := range counts {
		out = append(out, hashOverlap{Host: dom, Count: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// clearHashesForURLs 只清给定网址域名相关的哈希/URL 记录，返回清除条数。
// 已下载图片保留；墓碑防重启扫描把保留图片的哈希加回来。
func clearHashesForURLs(saveRoot string, urls []string) int {
	index := getHashIndex(saveRoot, nil)
	indexMu.Lock()
	defer indexMu.Unlock()
	dead := matchingHashDigests(index, urls)
	if len(dead) == 0 {
		return 0
	}
	if index.Cleared == nil {
		index.Cleared = map[string]bool{}
	}
	for digest := range dead {
		delete(index.Hashes, digest)
		index.Cleared[digest] = true
	}
	for u, d := range index.URLs {
		if _, ok := dead[d]; ok {
			delete(index.URLs, u)
		}
	}
	saveHashIndexLocked(saveRoot, index)
	return len(dead)
}

// ---------------------------------------------------------------- 任务

type Task struct {
	ID        string
	Title     string
	CreatedAt string
	Body      map[string]any
	Opts      *crawlOpts

	mu               sync.Mutex
	status           string
	paused           bool
	cancelled        bool
	resumeCh         chan struct{}
	total, done      int
	collectFound     int  // 已发现图片数（流水线边采边下，total 随采集动态增长）
	collecting       bool // 主采集/追加采集进行中（phase 判定，total>0 也不误报下载阶段）
	ok, skipped      int
	failed           int
	uploaded         int
	uploadTotal      int
	uploadDelayMin   int // 最近一次入队时读到的延迟上传分钟数（运行中改设置也生效，进度条显示用）
	uploadDone       int
	uploadFailed     int
	uploadSkipped    int
	deduped          int
	deleted          int
	nsfwDeleted      int
	ocrDeleted       int
	watermarkCropped int
	categoryCounts   map[string]int
	retrying         int
	logs             []string
	urls             []map[string]string
	current          string
	proxy            string
	files            []string
	waiters          map[int]*waitInfo
	waitSeq          int

	cancelCh  chan struct{}
	ctx       context.Context
	jar       http.CookieJar // 任务内会话隔离，不与其它任务/提取共享
	cancelFn  context.CancelFunc
	addSource func(map[string]any)
	adding    atomic.Int64

	// 断点续采：待下载清单（URL->item + 顺序），周期落盘，重启直接续下载队列
	pendingItems map[string]imgItem
	pendingOrder []string
	pendingGen   map[string]int64
	pendingSeq   int64
	resumeItems  []imgItem // 重启恢复时带回的待下载清单
	restored     bool      // 计数已从持久化带回，runCrawl 不清零

	// 采集阶段断点：已采网址/来源 + 已发现图片清单，周期落盘，
	// 重启跳过已采部分从剩余继续，collect_found 不归零
	urlsDone          map[string]bool
	sourcesDone       map[string]bool
	collected         []collectedItem
	collectedSeen     map[string]bool
	resumeCollected   []collectedItem
	resumeURLsDone    map[string]bool
	resumeSourcesDone map[string]bool
	lastCheckpoint    time.Time

	// 流水线入队：runCrawlTask 启动下载工人后设置，采集回调把新图直接入下载队列
	pipeMu sync.Mutex
	pipeFn func(items []imgItem, isURL bool)

	throttleMu   sync.Mutex
	throttleLast time.Time
	freqMu       sync.Mutex
	freqTimes    []time.Time
	// opts 原子替换：继续任务改参数不与 worker 并发读写同一结构体
	optsPtr     atomic.Pointer[crawlOpts]
	saveRoot    string // 任务创建/恢复时的保存根，相对 files 始终按此根解释
	manualFiles []string
	manualRetry int
	doneCh      chan struct{}
	doneOnce    sync.Once
	started     bool
	generation  int
	// addSource 在下载阶段才赋值；采集阶段的新增来源先排队，赋值后排空
	addSourceMu    sync.Mutex
	pendingSources []map[string]any
}

func (t *Task) getOpts() *crawlOpts {
	return t.optsPtr.Load()
}

func (t *Task) setOpts(o *crawlOpts) {
	t.optsPtr.Store(o)
	t.mu.Lock()
	t.Opts = o
	t.mu.Unlock()
}

// queueAddSource 下载阶段已就绪则直接异步追加，否则排队等 addSource 赋值后执行。
// adding 是计数而非布尔：多次追加并发时先结束者不会清掉仍在追加的状态。
func (t *Task) queueAddSource(body map[string]any) bool {
	body = deepCopyMap(body)
	t.adding.Add(1)
	t.addSourceMu.Lock()
	fn := t.addSource
	if fn == nil {
		t.pendingSources = append(t.pendingSources, body)
		t.addSourceMu.Unlock()
		saveTasks() // 追加来源持久化，重启不丢
		return true
	}
	t.addSourceMu.Unlock()
	go func() {
		defer t.adding.Add(-1)
		defer func() {
			if r := recover(); r != nil {
				t.log(fmt.Sprintf("追加采集出错: %v", r))
			}
		}()
		fn(body)
	}()
	return false
}

// setPending 登记待下载清单（下载阶段开始/追加时）
func (t *Task) setPending(items []imgItem) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pendingItems == nil {
		t.pendingItems = map[string]imgItem{}
	}
	if t.pendingGen == nil {
		t.pendingGen = map[string]int64{}
	}
	for _, it := range items {
		if _, ok := t.pendingItems[it.URL]; !ok {
			t.pendingOrder = append(t.pendingOrder, it.URL)
		}
		t.pendingSeq++
		t.pendingGen[it.URL] = t.pendingSeq
		t.pendingItems[it.URL] = it
	}
}

// completePendingGen 只清同一代 pending，旧上传完成不删新一代同 URL 条目。
func (t *Task) completePendingGen(url string, gen int64) {
	t.mu.Lock()
	if gen == 0 || t.pendingGen[url] == gen {
		delete(t.pendingItems, url)
		delete(t.pendingGen, url)
	}
	// pendingOrder 定期压缩，避免只增不删
	if len(t.pendingOrder) > 4096 && len(t.pendingOrder) > len(t.pendingItems)*4 {
		kept := t.pendingOrder[:0]
		for _, u := range t.pendingOrder {
			if _, ok := t.pendingItems[u]; ok {
				kept = append(kept, u)
			}
		}
		t.pendingOrder = kept
	}
	t.mu.Unlock()
}

func (t *Task) completePending(url string) { t.completePendingGen(url, 0) }

func (t *Task) pendingGenOf(url string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pendingGen[url]
}

// pendingSnapshot 待下载清单快照（按原顺序）；超过上限返回 nil 表示不持久化清单
func (t *Task) pendingSnapshot(limit int) []imgItem {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.pendingItems) == 0 || (limit > 0 && len(t.pendingItems) > limit) {
		return nil
	}
	out := make([]imgItem, 0, len(t.pendingItems))
	for _, u := range t.pendingOrder {
		if it, ok := t.pendingItems[u]; ok {
			out = append(out, it)
		}
	}
	return out
}

func (t *Task) markURLDone(u string) {
	t.mu.Lock()
	if t.urlsDone == nil {
		t.urlsDone = map[string]bool{}
	}
	t.urlsDone[u] = true
	t.mu.Unlock()
}

func (t *Task) markSourceDone(key string) {
	t.mu.Lock()
	if t.sourcesDone == nil {
		t.sourcesDone = map[string]bool{}
	}
	t.sourcesDone[key] = true
	t.mu.Unlock()
}

// checkpointSave 采集断点落盘节流: 网址多(不限)时每页都写全量清单太重,
// 距上次落盘不足10秒则跳过(最多丢最后几页进度, 重启重采+去重兜底)
func (t *Task) checkpointSave() {
	t.mu.Lock()
	if time.Since(t.lastCheckpoint) < 10*time.Second {
		t.mu.Unlock()
		return
	}
	t.lastCheckpoint = time.Now()
	t.mu.Unlock()
	saveTasks()
}

func (t *Task) urlsDoneList() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.urlsDone))
	for u := range t.urlsDone {
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

func (t *Task) sourcesDoneList() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.sourcesDone))
	for k := range t.sourcesDone {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// addCollected 登记采集阶段已发现图片（去重），返回新增数
func (t *Task) addCollected(items []imgItem, isURL bool) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.collectedSeen == nil {
		t.collectedSeen = map[string]bool{}
	}
	n := 0
	for _, it := range items {
		if !t.collectedSeen[it.URL] {
			t.collectedSeen[it.URL] = true
			t.collected = append(t.collected, collectedItem{it, isURL})
			n++
		}
	}
	return n
}

// addCollectedItems 同 addCollected，返回真正新增的条目（流水线入队用）
func (t *Task) addCollectedItems(items []imgItem, isURL bool) []imgItem {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.collectedSeen == nil {
		t.collectedSeen = map[string]bool{}
	}
	var fresh []imgItem
	for _, it := range items {
		if !t.collectedSeen[it.URL] {
			t.collectedSeen[it.URL] = true
			t.collected = append(t.collected, collectedItem{it, isURL})
			fresh = append(fresh, it)
		}
	}
	return fresh
}

// noteFound 采集途中实时登记新发现图片并增量更新采集进度（collectFound），
// 返回全局去重后的新增数（日志与进度同一口径）。登记进已发现清单后，
// 来源采完合并时再 noteFound 同一批返回 0，不双计；断点落盘走已有节流，
// 重启带回已发现清单后重采同一页也只计真正新增。
func (t *Task) noteFound(items []imgItem, isURL bool) int {
	if t == nil {
		return len(items)
	}
	fresh := t.addCollectedItems(items, isURL)
	if len(fresh) > 0 {
		t.mu.Lock()
		t.collectFound += len(fresh)
		t.mu.Unlock()
		// 流水线：采到一批立即入下载队列边采边下（入队含限额/total 动态增长）
		t.pipeMu.Lock()
		fn := t.pipeFn
		t.pipeMu.Unlock()
		if fn != nil {
			fn(fresh, isURL)
		}
		t.checkpointSave()
	}
	return len(fresh)
}

// itemSaveDir 本地保存目录：标签子目录下再按图集名分一层（分类/图集名）；
// 未开按分类分子目录时平铺 saveRoot。
func itemSaveDir(saveRoot, sub string, hasSub bool, album string, subdirByCat bool) string {
	dir := canonicalSaveRoot(saveRoot)
	if !subdirByCat {
		return dir
	}
	if hasSub && sub != "" {
		if clean := sanitizeRelDir(sub); clean != "" {
			dir = filepath.Join(dir, filepath.FromSlash(clean))
		}
	}
	if album != "" {
		if clean := sanitizePathComponent(album); clean != "" {
			dir = filepath.Join(dir, filepath.FromSlash(clean))
		}
	}
	return dir
}

// foundCallback 构造采集通道的实时进度回调：先补齐子目录（与采完合并时
// 的归目录规则一致，断点清单里的 sub 才正确），再登记计数。
// forcedSub 非 nil 时强制覆盖（选中一级标签），否则仅给无子目录的补 defaultSub。
func (t *Task) foundCallback(isURL bool, forcedSub *string, defaultSub string) foundFunc {
	return func(items []imgItem) int {
		cp := make([]imgItem, len(items))
		for i, it := range items {
			if forcedSub != nil {
				it.Sub, it.HasSub = *forcedSub, true
			} else if !it.HasSub && defaultSub != "" {
				it.Sub, it.HasSub = defaultSub, true
			}
			cp[i] = it
		}
		return t.noteFound(cp, isURL)
	}
}

// collectedSnapshot 已发现清单快照；超过上限 ok=false 表示未持久化（恢复时重新采集）
func (t *Task) collectedSnapshot(limit int) ([]collectedItem, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if limit > 0 && len(t.collected) > limit {
		return nil, false
	}
	return append([]collectedItem{}, t.collected...), true
}

type waitInfo struct {
	until time.Time
	label string
}

var tasksMu sync.Mutex
var tasks []*Task

// collectedItem 采集阶段已发现图片（isURL 区分网址图/分类图, 恢复后分别限额）
type collectedItem struct {
	imgItem
	isURL bool
}

var taskIDMu sync.Mutex
var usedTaskIDs = map[string]bool{}

// newTaskID 6位随机字母数字，避开现有任务
func newTaskID() string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	for {
		b := make([]byte, 6)
		if _, err := rand.Read(b); err != nil {
			// 随机源异常时用时间兜底，仍保持6位字母数字
			n := time.Now().UnixNano()
			for i := range b {
				b[i] = chars[n%int64(len(chars))]
				n /= int64(len(chars))
			}
		} else {
			for i := range b {
				b[i] = chars[int(b[i])%len(chars)]
			}
		}
		id := string(b)
		taskIDMu.Lock()
		dup := usedTaskIDs[id]
		if !dup {
			usedTaskIDs[id] = true
		}
		taskIDMu.Unlock()
		if !dup {
			return id
		}
	}
}

func newTask(title string) *Task {
	ctx, cancelFn := context.WithCancel(context.Background())
	jar, _ := cookiejar.New(nil)
	return &Task{
		jar: jar, doneCh: make(chan struct{}),
		ID: newTaskID(), Title: truncateTitle(title), status: "running",
		CreatedAt: time.Now().Format("15:04:05"), resumeCh: make(chan struct{}),
		cancelCh: make(chan struct{}), waiters: map[int]*waitInfo{},
		ctx: ctx, cancelFn: cancelFn,
	}
}

func (t *Task) log(msg string) {
	t.mu.Lock()
	t.logs = append(t.logs, fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg))
	if len(t.logs) > 500 {
		t.logs = t.logs[len(t.logs)-500:]
	}
	t.mu.Unlock()
}

func (t *Task) pause() {
	t.mu.Lock()
	if t.cancelled || t.status == "done" || t.status == "failed" || t.status == "cancelled" || t.status == "cleared" {
		t.mu.Unlock()
		return
	}
	if !t.paused {
		t.paused = true
		t.resumeCh = make(chan struct{})
	}
	t.mu.Unlock()
	t.log("已暂停")
}

func (t *Task) resume() {
	t.mu.Lock()
	if t.paused && !t.cancelled {
		t.paused = false
		close(t.resumeCh)
	}
	t.mu.Unlock()
	t.log("已继续")
}

func (t *Task) waitIfPaused() {
	for {
		t.mu.Lock()
		paused, ch, cancelled := t.paused, t.resumeCh, t.cancelled
		t.mu.Unlock()
		if cancelled || !paused {
			return
		}
		select {
		case <-ch:
		case <-t.cancelCh:
			return
		}
	}
}

func (t *Task) isCancelled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelled
}

func (t *Task) cancel() {
	t.mu.Lock()
	if !t.cancelled {
		t.cancelled = true
		close(t.cancelCh)
		if t.cancelFn != nil {
			t.cancelFn()
		}
	}
	if t.paused {
		t.paused = false
		close(t.resumeCh)
	}
	t.mu.Unlock()
	t.log("已取消")
}

func (t *Task) finishDone() {
	t.doneOnce.Do(func() { close(t.doneCh) })
}

func (t *Task) waitDone() {
	t.mu.Lock()
	started, ch := t.started, t.doneCh
	t.mu.Unlock()
	if started && ch != nil {
		<-ch
	}
}

func (t *Task) markStarted() {
	t.mu.Lock()
	t.started = true
	t.mu.Unlock()
}

// resetAfterClear 清空后重置任务壳：新 context/channel/generation，旧 worker 已等待退出。
func (t *Task) resetAfterClear() {
	ctx, cancelFn := context.WithCancel(context.Background())
	jar, _ := cookiejar.New(nil)
	t.mu.Lock()
	t.status = "cleared"
	t.paused, t.cancelled = false, false
	t.total, t.done, t.collectFound = 0, 0, 0
	t.ok, t.skipped, t.failed, t.uploaded = 0, 0, 0, 0
	t.uploadTotal, t.uploadDone, t.uploadFailed, t.uploadSkipped = 0, 0, 0, 0
	t.deduped, t.deleted, t.retrying = 0, 0, 0
	t.nsfwDeleted, t.ocrDeleted, t.watermarkCropped, t.categoryCounts = 0, 0, 0, nil
	t.logs, t.urls, t.files, t.current = nil, nil, nil, ""
	t.pendingItems, t.pendingOrder, t.pendingGen = nil, nil, nil
	t.collected, t.collectedSeen = nil, nil
	t.urlsDone, t.sourcesDone = nil, nil
	t.resumeItems, t.resumeCollected = nil, nil
	t.resumeURLsDone, t.resumeSourcesDone = nil, nil
	t.restored = false
	t.manualFiles = nil
	t.collecting = false
	t.waiters = map[int]*waitInfo{}
	t.resumeCh = make(chan struct{})
	t.cancelCh = make(chan struct{})
	t.ctx, t.cancelFn, t.jar = ctx, cancelFn, jar
	t.doneCh = make(chan struct{})
	t.doneOnce = sync.Once{}
	t.started = false
	t.generation++
	t.mu.Unlock()
	t.addSourceMu.Lock()
	t.addSource = nil
	t.pendingSources = nil
	t.addSourceMu.Unlock()
	t.pipeMu.Lock()
	t.pipeFn = nil
	t.pipeMu.Unlock()
	t.adding.Store(0)
}

// waitRequestSlot 采集间隔+频率限制：每次实际请求前预约时隙，重试也过 limiter。
func (t *Task) waitRequestSlot() bool {
	if t == nil {
		return true
	}
	o := t.getOpts()
	if o == nil {
		return !t.isCancelled()
	}
	if o.Interval > 0 {
		interval := time.Duration(o.Interval * float64(time.Second))
		t.throttleMu.Lock()
		now := time.Now()
		slot := now
		if next := t.throttleLast.Add(interval); next.After(now) {
			slot = next
		}
		t.throttleLast = slot
		t.throttleMu.Unlock()
		if wait := time.Until(slot); wait > 0 {
			if !sleepCancellable(t, wait, "采集间隔") {
				return false
			}
		}
	}
	if o.FreqWindow > 0 && o.FreqLimit > 0 {
		window := time.Duration(o.FreqWindow * float64(time.Second))
		for {
			t.freqMu.Lock()
			now := time.Now()
			cut := now.Add(-window)
			kept := t.freqTimes[:0]
			for _, tm := range t.freqTimes {
				if tm.After(cut) {
					kept = append(kept, tm)
				}
			}
			t.freqTimes = kept
			if len(t.freqTimes) < o.FreqLimit {
				t.freqTimes = append(t.freqTimes, now)
				t.freqMu.Unlock()
				break
			}
			wait := time.Until(t.freqTimes[0].Add(window))
			t.freqMu.Unlock()
			if wait <= 0 {
				continue
			}
			if wait > 5*time.Second {
				wait = 5 * time.Second
			}
			if !sleepCancellable(t, wait, "频率限制") {
				return false
			}
		}
	}
	return !t.isCancelled()
}

// getProxy/setProxy：代理按任务隔离，继续任务改代理立即生效
func (t *Task) getProxy() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.proxy
}

func (t *Task) setProxy(p string) {
	t.mu.Lock()
	t.proxy = p
	t.mu.Unlock()
}

func taskProxy(t *Task) string {
	if t == nil {
		return ""
	}
	return t.getProxy()
}

func httpCodeOf(err error) int {
	var se *httpStatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

func isBanErr(err error) bool {
	if code := httpCodeOf(err); code != 0 {
		return code == 403 || code == 429
	}
	return err != nil && (strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "429"))
}

// isPermanentErr 404/410 等永久错误不重试
func isPermanentErr(err error) bool {
	code := httpCodeOf(err)
	return code == 400 || code == 404 || code == 410 || code == 451
}

func banWaitFor(t *Task) time.Duration {
	if t != nil {
		if o := t.getOpts(); o != nil {
			return time.Duration(o.BanWait * float64(time.Second)) // BanWait=0 不等
		}
	}
	return 30 * time.Second
}

func retryBackoff(streak int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < streak && d < 60*time.Second; i++ {
		d *= 2
	}
	if d > 60*time.Second {
		d = 60 * time.Second
	}
	return d
}

// sleepCancellable 分片睡眠：取消立即打断（返回 false），暂停时冻结倒计时。
// label 非空时登记等待，toDict 暴露剩余秒数供 UI 倒计时（多等待取最晚）。
func sleepCancellable(t *Task, d time.Duration, label string) bool {
	if d <= 0 {
		return t == nil || !t.isCancelled()
	}
	if t == nil {
		time.Sleep(d)
		return true
	}
	id := 0
	if label != "" {
		t.mu.Lock()
		t.waitSeq++
		id = t.waitSeq
		t.waiters[id] = &waitInfo{until: time.Now().Add(d), label: label}
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			delete(t.waiters, id)
			t.mu.Unlock()
		}()
	}
	deadline := time.Now().Add(d)
	for {
		if t.isCancelled() {
			return false
		}
		t.mu.Lock()
		paused := t.paused
		t.mu.Unlock()
		if paused {
			// 暂停冻结：截止时间顺延，倒计时不变
			deadline = deadline.Add(200 * time.Millisecond)
			if id != 0 {
				t.mu.Lock()
				if w, ok := t.waiters[id]; ok {
					w.until = deadline
				}
				t.mu.Unlock()
			}
			select {
			case <-t.cancelCh:
				return false
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return true
		}
		step := remain
		if step > 200*time.Millisecond {
			step = 200 * time.Millisecond
		}
		select {
		case <-t.cancelCh:
			return false
		case <-time.After(step):
		}
	}
}

func (t *Task) addRetrying() { t.mu.Lock(); t.retrying++; t.mu.Unlock() }

// doneRetrying 与 addRetrying 配对，retrying 表示当前正在等待重试数
func (t *Task) doneRetrying() {
	t.mu.Lock()
	if t.retrying > 0 {
		t.retrying--
	}
	t.mu.Unlock()
}

func (t *Task) toDict() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	status := t.status
	if t.cancelled {
		status = "cancelled"
	} else if (status == "running" || status == "queued") && t.paused {
		status = "paused"
	}
	logs := t.logs
	if len(logs) > 100 {
		logs = logs[len(logs)-100:]
	}
	urls := make([]map[string]string, len(t.urls))
	for i, u := range t.urls {
		m := make(map[string]string, len(u))
		for k, v := range u {
			m[k] = v
		}
		urls[i] = m
	}
	body := deepCopyMap(t.Body)
	if body == nil {
		body = map[string]any{}
	}
	waitRemain, waitLabel := 0, ""
	for _, w := range t.waiters {
		if r := int((time.Until(w.until) + 999*time.Millisecond) / time.Second); r > waitRemain {
			waitRemain, waitLabel = r, w.label
		}
	}
	files := append([]string{}, t.files...)
	catCounts := map[string]int{}
	for k, v := range t.categoryCounts {
		catCounts[k] = v
	}
	collectTarget := 0
	if o := t.Opts; o != nil {
		if o.Count > 0 {
			n := len(o.Categories)
			if o.Keyword != "" {
				n = 1
			}
			collectTarget = o.Count * n
		}
		if o.URLCount > 0 {
			collectTarget += o.URLCount
		}
	}
	phase := status
	if status == "running" || status == "paused" {
		if t.collecting || t.total == 0 {
			phase = "collecting"
		} else if t.done < t.total {
			phase = "downloading"
		} else if t.uploadTotal > t.uploadDone {
			phase = "uploading"
		}
	}
	return map[string]any{
		"collect_found": t.collectFound, "collect_target": collectTarget, "phase": phase,
		"id": t.ID, "title": truncateTitle(t.Title), "status": status,
		"total": t.total, "done": t.done, "ok": t.ok, "skipped": t.skipped,
		"failed": t.failed, "uploaded": t.uploaded, "upload_total": t.uploadTotal, "upload_delay_min": t.uploadDelayMin,
		"upload_done": t.uploadDone, "upload_failed": t.uploadFailed,
		"upload_skipped": t.uploadSkipped, "deduped": t.deduped,
		"deleted": t.deleted, "nsfw_deleted": t.nsfwDeleted, "ocr_deleted": t.ocrDeleted, "watermark_cropped": t.watermarkCropped,
		"category_counts": catCounts, "body": body, "retrying": t.retrying,
		"logs": append([]string{}, logs...), "urls": urls,
		"current": t.current, "created_at": t.CreatedAt,
		"wait_remaining_sec": waitRemain, "wait_label": waitLabel,
		"files": files,
	}
}

// ---------------------------------------------------------------- 采集任务

// forcedURLSub 取选中一级标签的强制子目录；无 selected_tags 时返回 nil（旧行为）
func forcedURLSub(opts *crawlOpts, pageURL string) *string {
	if opts == nil {
		return nil
	}
	if sub, ok := opts.URLTagSubs[pageURL]; ok {
		return &sub
	}
	return nil
}

// applyForcedURLSub 特殊采集通道（konachan/veil/通用 API）同样归入选中标签文件夹
func applyForcedURLSub(found []imgItem, forcedSub *string) []imgItem {
	if forcedSub == nil {
		return found
	}
	for i := range found {
		found[i].Sub, found[i].HasSub = *forcedSub, true
	}
	return found
}

// classifyPathForItem 补传/已知图分类路径：与新下载一致（标签/预设/自定义关键词），不调 AI。
func classifyPathForItem(item imgItem, sub string, hasSub bool, opts *crawlOpts) (string, string) {
	tag := tagForItem(item, sub, hasSub)
	if opts != nil && opts.ClassifyMode == "tag" {
		return tagModeCategoryTag(item, sub, hasSub)
	}
	if hasSub && sub != "" {
		for _, preset := range allCategories() {
			if sub == cleanTagRe.ReplaceAllString(preset.Name, "_") {
				return preset.Key, preset.Name
			}
		}
		if opts != nil && opts.Keyword != "" && (sub == cleanTagRe.ReplaceAllString(opts.Keyword, "_") || strings.HasPrefix(sub, "custom_")) {
			cat := sanitizePathComponent(opts.Keyword)
			if cat == "" {
				cat = "keyword"
			}
			if u, err := url.Parse(item.URL); err == nil && u.Host != "" {
				tag = displayHostMain(u.Host)
			}
			return cat, tag
		}
		if strings.HasPrefix(sub, "custom_") {
			return "keyword", tag
		}
	}
	return "other", tag
}

func runCrawlTask(task *Task, opts *crawlOpts) {
	task.setOpts(opts)
	task.setProxy(opts.Proxy)
	defer task.finishDone()
	defer func() {
		saveTasks()
		clearPendingForID(task.ID, task.Title)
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
			go tgNotify(fmt.Sprintf("❌ %s 任务失败：%s\n成功 %d，跳过 %d，失败 %d，已上传 %d", siteName(), task.Title, ok, skipped, failed, uploaded), true)
		}
	}()
	cfgMu.RLock()
	saveRoot := cfg.SaveDir
	subdirByCat := cfg.SubdirByCategory
	dedupe := cfg.Dedupe
	concurrency := cfg.Concurrency
	olCfg := make(map[string]any, len(cfg.OpenList))
	for k, v := range cfg.OpenList {
		olCfg[k] = v
	}
	filterCfg := parseFilterSettings(cfg.Filter)
	cfgMu.RUnlock()
	if opts.SaveDir != "" {
		saveRoot = opts.SaveDir
	}
	saveRoot = canonicalSaveRoot(saveRoot)
	task.mu.Lock()
	task.saveRoot = saveRoot
	task.mu.Unlock()
	saveDir := saveRoot
	if subdirByCat && opts.Subdir != "" {
		saveDir = itemSaveDir(saveRoot, opts.Subdir, true, "", true)
	}
	_ = os.MkdirAll(saveDir, 0o755)

	var images []imgItem                  // 分类/关键词图
	var urlImages []imgItem               // 网址图（分别限额）
	resuming := len(task.resumeItems) > 0 // 下载阶段断点：直接续下载队列
	if task.restored {
		task.mu.Lock()
		// 已入队未完成的上传重启后会重新入队计数，total 先回落到 done 防重复
		task.uploadTotal = task.uploadDone
		task.mu.Unlock()
	}
	if resuming {
		images = append(images, task.resumeItems...)
		task.log(fmt.Sprintf("断点续采：直接续下载队列 %d 张（已完成 %d/%d），免重新采集来源",
			len(images), task.done, task.total))
	}
	seenURLs := map[string]bool{}
	var seenMu sync.Mutex
	// 同任务跨网址共享已采页面集：同站多网址（选中标签）整站采集时
	// 同一页面只抓一次，不再 216 份重复爬同一站。
	sharedPages := newSharedVisitedPages()
	if !resuming && len(task.resumeCollected) > 0 {
		// 采集阶段断点：已发现图片带回，已采网址/来源跳过，只采剩余部分
		for _, ci := range task.resumeCollected {
			if seenURLs[ci.URL] {
				continue
			}
			seenURLs[ci.URL] = true
			if ci.isURL {
				urlImages = append(urlImages, ci.imgItem)
			} else {
				images = append(images, ci.imgItem)
			}
		}
		task.mu.Lock()
		task.collected = nil
		task.collectedSeen = map[string]bool{}
		for _, ci := range task.resumeCollected {
			if !task.collectedSeen[ci.URL] {
				task.collectedSeen[ci.URL] = true
				task.collected = append(task.collected, ci)
			}
		}
		task.collectFound = len(seenURLs) + task.done
		task.mu.Unlock()
		task.log(fmt.Sprintf("断点续采：已发现 %d 张带回，跳过已采网址 %d 个/来源 %d 个，继续采集剩余",
			len(seenURLs), len(task.resumeURLsDone), len(task.resumeSourcesDone)))
	} else if task.restored && !resuming {
		task.mu.Lock()
		task.collectFound = 0 // 无清单退回重新采集, 计数重新累计不双计
		task.mu.Unlock()
	}
	addFound := func(found []imgItem, sub string, hasSub bool) {
		seenMu.Lock()
		var fresh []imgItem
		for _, it := range found {
			if !it.HasSub && hasSub {
				it.Sub, it.HasSub = sub, true
			}
			if !seenURLs[it.URL] {
				seenURLs[it.URL] = true
				images = append(images, it)
				fresh = append(fresh, it)
			}
		}
		seenMu.Unlock()
		if len(fresh) > 0 {
			task.noteFound(fresh, false) // 实时已登记的返回 0，不双计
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
	var index *hashIndex
	if dedupe {
		index = getHashIndex(saveRoot, task.log)
		indexMu.Lock()
		n := len(index.Hashes)
		indexMu.Unlock()
		task.log(fmt.Sprintf("去重索引已有 %d 张，已下载的会自动跳过", n))
	}
	seenHashes := map[string]bool{}
	usedNames := map[string]bool{} // key=目录+文件名，按目录隔离
	var stateMu sync.Mutex
	var savedFiles []string
	var savedSinceFlush int
	// readyAt 为延迟上传到期时间（入队时按 upload_delay_min 打点），到期前本地保留、图库可见
	type uploadItem struct {
		path, url, remoteDir string // url 用于上传完成后清 pending；remoteDir 非空为自动分类目录
		readyAt              time.Time
		gen                  int64
	}
	uploadQueue := make(chan uploadItem, 1024)
	// 延迟上传入队时实时读配置：任务运行中改设置也对新采到的图生效，
	// 不用等任务重启（启动时快照会让中途改的延迟一直不生效）
	currentUploadDelay := func() time.Duration {
		cfgMu.RLock()
		m := uploadDelayMinOf(cfg.OpenList)
		cfgMu.RUnlock()
		task.mu.Lock()
		task.uploadDelayMin = m
		task.mu.Unlock()
		return time.Duration(m) * time.Minute
	}
	uploadEnabled := opts.Upload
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

	// downloadOne 返回日志与是否已入上传队列（入队时 pending 由上传工人完成后清，
	// 断点清单因此包含已采未下+已下未传）
	downloadOne := func(item imgItem) (string, bool) {
		opts := task.getOpts()
		sub, hasSub := opts.Subdir, opts.Subdir != ""
		if item.HasSub {
			sub, hasSub = item.Sub, true
		}
		itemDir := itemSaveDir(saveRoot, sub, hasSub, item.Album, subdirByCat)
		_ = os.MkdirAll(itemDir, 0o755)
		task.waitIfPaused()
		bump := func(fn func()) { task.mu.Lock(); fn(); task.mu.Unlock() }
		if opts.TestOnly {
			bump(func() { task.ok++ })
			return "测试采集", false
		}
		task.mu.Lock()
		cancelled := task.cancelled
		task.mu.Unlock()
		if cancelled {
			return "已取消", false
		}
		skip := func(reason string, dedup bool) string {
			bump(func() {
				task.skipped++
				if dedup {
					task.deduped++
				}
			})
			return reason
		}
		if dedupe && index != nil {
			indexMu.Lock()
			digest, known := index.URLs[item.URL]
			var info *hashInfo
			if known {
				info = index.Hashes[digest]
			}
			indexMu.Unlock()
			if known {
				// 索引失效（条目缺失/文件被外部删除且未上传）：清映射重新下载，不永久跳过
				invalid := info == nil
				var path string
				if info != nil {
					if pth, ok := safeJoinWithin(saveRoot, info.Rel); ok {
						path = pth
						if _, err := os.Stat(path); err != nil && !info.Uploaded {
							invalid = true
						}
					} else if !info.Uploaded {
						invalid = true
					}
				}
				if invalid {
					indexMu.Lock()
					if index.URLs[item.URL] == digest {
						delete(index.URLs, item.URL)
					}
					indexMu.Unlock()
				} else {
					queued := false
					if uploadEnabled && info != nil && !info.Uploaded && path != "" {
						if _, err := os.Stat(path); err == nil {
							remoteDir := ""
							if filterCfg.ClassifyEnabled {
								remoteBase, _ := olCfg["remote_dir"].(string)
								if remoteBase == "" {
									remoteBase = "/images"
								}
								cat, tag := classifyPathForItem(item, sub, hasSub, opts)
								host := ""
								if u, err := url.Parse(item.URL); err == nil {
									host = displayHostMain(u.Host)
								}
								remoteDir = classifyRemoteDir(filterCfg, remoteBase, cat, tag, host)
							}
							task.mu.Lock()
							task.uploadTotal++
							task.mu.Unlock()
							select {
							case uploadQueue <- uploadItem{path: path, url: item.URL, remoteDir: remoteDir, readyAt: time.Now().Add(currentUploadDelay()), gen: task.pendingGenOf(item.URL)}:
								queued = true
							case <-task.cancelCh:
								task.mu.Lock()
								task.uploadDone++
								task.mu.Unlock()
							}
						}
					}
					return skip("跳过（已下载过）"+item.URL, true), queued
				}
			}
		}
		urlName := ""
		if u, err := url.Parse(item.URL); err == nil {
			urlName = filepath.Base(u.Path)
		}
		// 不再按文件名单独去重（不同站 1.jpg 会互相误杀），只靠 URL+内容哈希
		if len(opts.AllowedExts) > 0 && urlName != "" {
			ext0 := strings.ToLower(filepath.Ext(urlName))
			if imageExts[ext0] && !opts.AllowedExts[ext0] {
				return skip("跳过（格式不符）"+urlName, false), false
			}
		}
		// 间隔/频率由 taskFetch 的 limiter 在每次实际请求（含重试）前生效
		var data []byte
		var ctype string
		maxBytes := int64(imageMaxBytes)
		if opts.MaxSizeKB > 0 && int64(opts.MaxSizeKB)*1024 < maxBytes {
			maxBytes = int64(opts.MaxSizeKB) * 1024
		}
		for attempt := 0; ; attempt++ {
			var err error
			data, ctype, _, err = taskFetchFn(task, item.URL, item.Referer, 30*time.Second, maxBytes)
			if err == nil {
				break
			}
			if errors.Is(err, errTooLarge) {
				if opts.MaxSizeKB > 0 {
					return skip(fmt.Sprintf("跳过（太大，超过 %dKB）%s", opts.MaxSizeKB, item.URL), false), false
				}
				bump(func() { task.failed++ })
				return fmt.Sprintf("失败 %s (%v)", item.URL, err), false
			}
			if task.isCancelled() {
				return "已取消", false
			}
			if isPermanentErr(err) {
				bump(func() { task.failed++ })
				return fmt.Sprintf("失败 %s (%v，永久错误不重试)", item.URL, err), false
			}
			if attempt >= opts.RetryCount {
				bump(func() { task.failed++ })
				return fmt.Sprintf("失败 %s (%v)", item.URL, err), false
			}
			wait := retryBackoff(attempt + 1) // 5xx/网络错误指数退避
			label := "重试等待"
			if isBanErr(err) {
				wait = banWaitFor(task)
				label = "封禁等待"
			}
			task.log(fmt.Sprintf("重试 %d/%d %s（%d 秒后）", attempt+1, opts.RetryCount, item.URL, int(wait.Seconds())))
			task.addRetrying()
			ok := sleepCancellable(task, wait, label)
			task.doneRetrying()
			if !ok {
				return "已取消", false
			}
		}
		ext := ""
		if u, err := url.Parse(item.URL); err == nil {
			ext = strings.ToLower(filepath.Ext(u.Path))
		}
		if ctype != "" && !strings.HasPrefix(ctype, "image/") && !imageExts[ext] {
			return skip("跳过（不是图片）"+item.URL, false), false
		}
		if !isImageData(data) {
			// HTML 错误页等伪装图片不落盘、不进索引
			return skip("跳过（内容不是图片）"+item.URL, false), false
		}
		if int64(len(data)) < int64(opts.MinSizeKB)*1024 {
			return skip(fmt.Sprintf("跳过（太小 %dKB）%s", len(data)/1024, item.URL), false), false
		}
		if opts.MaxSizeKB > 0 && int64(len(data)) > int64(opts.MaxSizeKB)*1024 {
			return skip(fmt.Sprintf("跳过（太大 %dKB）%s", len(data)/1024, item.URL), false), false
		}
		if len(opts.Tiers) > 0 || len(opts.Orientations) > 0 {
			w, h, known := imageDimensions(data)
			if !known {
				// 选了清晰度/方向档时未知尺寸（SVG/ICO/AVIF 等）不放行
				return skip("跳过（尺寸未知，不满足选中档位）"+item.URL, false), false
			}
			if len(opts.Tiers) > 0 && !resolutionOK(w, h, true, opts.Tiers) {
				return skip(fmt.Sprintf("跳过（画质 %dx%d 不在选中档位）%s", w, h, item.URL), false), false
			}
			if len(opts.Orientations) > 0 {
				orient, label := "square", "方图"
				if w > h {
					orient, label = "landscape", "横屏"
				} else if h > w {
					orient, label = "portrait", "竖屏"
				}
				if !opts.Orientations[orient] {
					return skip(fmt.Sprintf("跳过（方向 %s %dx%d 不在选中）%s", label, w, h, item.URL), false), false
				}
			}
		}
		if filterCfg.NSFWEnabled && filterCfg.NSFWAPIURL != "" {
			scores, err := checkNSFW(task.ctx, filterCfg.NSFWAPIURL, data, safeFilename(item.URL, ctype))
			if err != nil {
				if task.isCancelled() || errors.Is(err, context.Canceled) {
					return "已取消", false // 在途取消不落盘
				}
				// 鉴黄服务超时/失败放行，不卡任务
				task.log(fmt.Sprintf("鉴黄检查失败，放行 %s (%v)", item.URL, err))
			} else if nsfwBlocked(scores, filterCfg.NSFWThreshold) {
				bump(func() { task.nsfwDeleted++ })
				return fmt.Sprintf("鉴黄删除（porn %.2f + hentai %.2f >= %.2f）%s",
					scores["porn"], scores["hentai"], filterCfg.NSFWThreshold, item.URL), false
			}
		}
		cropped := false
		if filterCfg.OCREnabled {
			// 先鉴黄后 OCR：露点图已删就不花算力识别文字
			words, ow, oh, err := ocrRecognize(task.ctx, data)
			if err != nil {
				if task.isCancelled() || errors.Is(err, context.Canceled) {
					return "已取消", false
				}
				// 无 tesseract/超时/失败放行，不卡任务
				task.log(fmt.Sprintf("OCR 检查失败，放行 %s (%v)", item.URL, err))
			} else if count := ocrWordsCharCount(words); ocrBlocked(count, filterCfg.OCRMinChars) {
				// 边缘水印自动裁剪：文字全在边缘带就裁掉边缘保留图片（裁剪后内容走去重/保存）
				handled := false // 裁剪成功或低于下限原图保留，都不走带字删除
				if filterCfg.WatermarkCrop {
					rect, decision := watermarkCropRect(words, ow, oh, filterCfg.OCRMinChars,
						filterCfg.WatermarkCropMinPercent, filterCfg.WatermarkCropMaxPercent)
					switch decision {
					case watermarkCropKeep:
						// 裁剪比例低于下限：水印太小，原图保留，不删不裁
						handled = true
						task.log(fmt.Sprintf("边缘水印比例低于下限 %d%%，原图保留 %s",
							filterCfg.WatermarkCropMinPercent, item.URL))
					case watermarkCropDo:
						if out, ok := cropWatermarkImage(data, rect); ok {
							data = out
							cropped = true
							handled = true
							bump(func() { task.watermarkCropped++ })
							task.log(fmt.Sprintf("水印裁剪（边缘文字 %d 字，裁剪后 %dx%d %dKB）%s",
								count, rect.Dx(), rect.Dy(), len(data)/1024, item.URL))
						}
					}
				}
				if !handled {
					bump(func() { task.ocrDeleted++ })
					return fmt.Sprintf("带字删除（OCR 识别 %d 字 >= %d）%s",
						count, filterCfg.OCRMinChars, item.URL), false
				}
			}
		}
		if task.isCancelled() {
			return "已取消", false
		}
		if cropped {
			// 裁剪后复检大小/清晰度/方向/格式
			if int64(len(data)) < int64(opts.MinSizeKB)*1024 {
				return skip(fmt.Sprintf("跳过（裁剪后太小 %dKB）%s", len(data)/1024, item.URL), false), false
			}
			if opts.MaxSizeKB > 0 && int64(len(data)) > int64(opts.MaxSizeKB)*1024 {
				return skip(fmt.Sprintf("跳过（裁剪后太大 %dKB）%s", len(data)/1024, item.URL), false), false
			}
			if len(opts.Tiers) > 0 || len(opts.Orientations) > 0 {
				w, h, known := imageDimensions(data)
				if !known || (len(opts.Tiers) > 0 && !resolutionOK(w, h, true, opts.Tiers)) {
					return skip("跳过（裁剪后画质不在选中档位）"+item.URL, false), false
				}
				if len(opts.Orientations) > 0 {
					orient := "square"
					if w > h {
						orient = "landscape"
					} else if h > w {
						orient = "portrait"
					}
					if !opts.Orientations[orient] {
						return skip("跳过（裁剪后方向不在选中）"+item.URL, false), false
					}
				}
			}
		}
		sum := md5.Sum(data)
		digest := hex.EncodeToString(sum[:])
		name := safeFilename(item.URL, ctype)
		if len(opts.AllowedExts) > 0 && !opts.AllowedExts[strings.ToLower(filepath.Ext(name))] {
			return skip("跳过（格式不符）"+name, false), false
		}
		// 内容去重原子预留：同任务 seenHashes + 全局索引 Reserved，写盘失败释放
		stateMu.Lock()
		if seenHashes[digest] {
			stateMu.Unlock()
			return skip("跳过（内容重复）"+name, true), false
		}
		if dedupe && index != nil {
			indexMu.Lock()
			if index.Reserved == nil {
				index.Reserved = map[string]bool{}
			}
			_, exists := index.Hashes[digest]
			reserved := index.Reserved[digest]
			if exists {
				index.URLs[item.URL] = digest
			} else if !reserved {
				index.Reserved[digest] = true
			}
			indexMu.Unlock()
			if exists || reserved {
				stateMu.Unlock()
				return skip("跳过（已下载过，内容相同）"+name, true), false
			}
		}
		seenHashes[digest] = true
		stateMu.Unlock()
		releaseHash := func() {
			stateMu.Lock()
			delete(seenHashes, digest)
			stateMu.Unlock()
			if dedupe && index != nil {
				indexMu.Lock()
				delete(index.Reserved, digest)
				indexMu.Unlock()
			}
		}
		// O_EXCL 循环改名防覆盖：原名 -> name_<digest8> -> name_<digest8>-2 ...
		path := ""
		e := filepath.Ext(name)
		rootName := strings.TrimSuffix(name, e)
		for attempt := 0; attempt < 100; attempt++ {
			candidate := name
			if filterCfg.RandomIDEnabled {
				// 6 位随机 ID + 原扩展名，冲突换一个重试（usedNames/O_EXCL 判定）
				candidate = randomIDGen() + e
			} else if attempt == 1 {
				candidate = rootName + "_" + digest[:8] + e
			} else if attempt > 1 {
				candidate = fmt.Sprintf("%s_%s-%d%s", rootName, digest[:8], attempt, e)
			}
			key := itemDir + "\x00" + candidate
			stateMu.Lock()
			used := usedNames[key]
			if !used {
				usedNames[key] = true
			}
			stateMu.Unlock()
			if used {
				continue
			}
			f, err := os.OpenFile(filepath.Join(itemDir, candidate), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				if os.IsExist(err) {
					continue
				}
				releaseHash()
				bump(func() { task.failed++ })
				return fmt.Sprintf("失败（写入）%s (%v)", candidate, err), false
			}
			if _, err := f.Write(data); err != nil {
				f.Close()
				_ = os.Remove(filepath.Join(itemDir, candidate))
				releaseHash()
				bump(func() { task.failed++ })
				return fmt.Sprintf("失败（写入）%s (%v)", candidate, err), false
			}
			if err := f.Close(); err != nil {
				releaseHash()
				bump(func() { task.failed++ })
				return fmt.Sprintf("失败（写入）%s (%v)", candidate, err), false
			}
			name = candidate
			path = filepath.Join(itemDir, candidate)
			break
		}
		if path == "" {
			releaseHash()
			bump(func() { task.failed++ })
			return fmt.Sprintf("失败（写入）%s (同名文件过多)", name), false
		}
		bump(func() { task.ok++ })
		rel, _ := filepath.Rel(saveRoot, path)
		rel = filepath.ToSlash(rel)
		task.mu.Lock()
		task.files = append(task.files, rel)
		task.mu.Unlock()
		stateMu.Lock()
		savedFiles = append(savedFiles, path)
		savedSinceFlush++
		flush := dedupe && index != nil && savedSinceFlush >= 50
		if flush {
			savedSinceFlush = 0
		}
		stateMu.Unlock()
		if dedupe && index != nil {
			indexMu.Lock()
			hi := &hashInfo{Rel: rel, Size: int64(len(data)), Source: itemSourceHost(item, sub)}
			if st, err := os.Stat(path); err == nil {
				hi.ModTime = st.ModTime().Unix()
			}
			index.Hashes[digest] = hi
			index.URLs[item.URL] = digest
			delete(index.Cleared, digest)
			delete(index.Reserved, digest)
			indexMu.Unlock()
			if flush {
				saveHashIndex(saveRoot, index)
			}
		}
		remoteDirOverride := ""
		if filterCfg.ClassifyEnabled {
			w, h, known := imageDimensions(data)
			category, source := "", ""
			tag := tagForItem(item, sub, hasSub)
			if opts.ClassifyMode == "tag" {
				// 按标签分类：category=标签、tag=来源站，不调 AI
				category, tag = tagModeCategoryTag(item, sub, hasSub)
				source = "tag"
			}
			// 按关键词分类：预设关键词用其 Key 作分类、中文名作标签；自由关键词用关键词作分类
			if category == "" && hasSub && sub != "" {
				for _, preset := range allCategories() {
					if sub == cleanTagRe.ReplaceAllString(preset.Name, "_") {
						category, source, tag = preset.Key, "keyword", preset.Name
						break
					}
				}
				if category == "" && opts.Keyword != "" && (sub == cleanTagRe.ReplaceAllString(opts.Keyword, "_") || strings.HasPrefix(sub, "custom_")) {
					// 自定义关键词用关键词文本作分类，不用 custom_<hash> 内部路径
					category, source = sanitizePathComponent(opts.Keyword), "keyword"
					if category == "" {
						category = "keyword"
					}
					if u, err := url.Parse(item.URL); err == nil && u.Host != "" {
						tag = displayHostMain(u.Host)
					}
				}
			}
			if category == "" {
				category, source = classifyImage(task.ctx, filterCfg, data, w, h, known, task.log)
			}
			task.mu.Lock()
			if task.categoryCounts == nil {
				task.categoryCounts = map[string]int{}
			}
			task.categoryCounts[category]++
			task.mu.Unlock()
			task.log(fmt.Sprintf("自动分类 %s -> %s/%s（%s）", name, category, tag, source))
			if uploadEnabled {
				remoteBase, _ := olCfg["remote_dir"].(string)
				if remoteBase == "" {
					remoteBase = "/images"
				}
				host := ""
				if u, err := url.Parse(item.URL); err == nil {
					host = displayHostMain(u.Host)
				}
				remoteDirOverride = classifyRemoteDir(filterCfg, remoteBase, category, tag, host)
			}
		}
		if task.isCancelled() {
			return fmt.Sprintf("完成 %s (%dKB)", name, len(data)/1024), false
		}
		queued := false
		if uploadEnabled {
			// uploadTotal 按实际入队数统计，不含跳过/失败的下载
			task.mu.Lock()
			task.uploadTotal++
			task.mu.Unlock()
			select {
			case uploadQueue <- uploadItem{path: path, url: item.URL, remoteDir: remoteDirOverride, readyAt: time.Now().Add(currentUploadDelay()), gen: task.pendingGenOf(item.URL)}:
				queued = true
			case <-task.cancelCh:
				task.mu.Lock()
				task.uploadDone++
				task.mu.Unlock()
			}
		}
		return fmt.Sprintf("完成 %s (%dKB)", name, len(data)/1024), queued
	}

	if opts.Interval > 0 {
		task.log(fmt.Sprintf("采集间隔 %v 秒", opts.Interval))
	}
	workers := clampConcurrency(concurrency)
	task.log(fmt.Sprintf("下载并发数 %d（全局上限，多任务共享）", workers))

	var uploaderDone chan struct{}
	if uploadEnabled {
		remoteBase, _ := olCfg["remote_dir"].(string)
		if remoteBase == "" {
			remoteBase = "/images"
		}
		remoteBase = strings.TrimSuffix(remoteBase, "/")
		deleteAfter, _ := olCfg["delete_after_upload"].(bool)
		if d := currentUploadDelay(); d > 0 {
			task.log(fmt.Sprintf("延迟上传 %d 分钟：图片先留本地，到期再上传（运行中改设置对新图生效）", int(d/time.Minute)))
		}
		uploaderDone = make(chan struct{})
		readyQueue := make(chan uploadItem, 1024)
		// 延迟调度：立即排空 uploadQueue，每项独立 timer 到期转发，
		// 不占上传 worker、不反压下载；取消时丢弃并计数。
		go func() {
			var timers sync.WaitGroup
			for up := range uploadQueue {
				up := up
				timers.Add(1)
				go func() {
					defer timers.Done()
					if wait := time.Until(up.readyAt); wait > 0 {
						timer := time.NewTimer(wait)
						select {
						case <-timer.C:
						case <-task.cancelCh:
							timer.Stop()
							task.mu.Lock()
							task.uploadDone++
							task.mu.Unlock()
							task.completePendingGen(up.url, up.gen)
							return
						}
					}
					select {
					case readyQueue <- up:
					case <-task.cancelCh:
						task.mu.Lock()
						task.uploadDone++
						task.mu.Unlock()
						task.completePendingGen(up.url, up.gen)
					}
				}()
			}
			timers.Wait()
			close(readyQueue)
		}()
		go func() {
			defer close(uploaderDone)
			baseClient := &openListClient{base: strings.TrimSuffix(olURL, "/"), username: olUser, password: olPass, ctx: task.ctx}
			if err := baseClient.login(); err != nil {
				task.log(fmt.Sprintf("OpenList 连接失败 (%v)", err))
				for up := range readyQueue {
					task.mu.Lock()
					task.uploadFailed++
					task.uploadDone++
					task.mu.Unlock()
					task.completePendingGen(up.url, up.gen)
				}
				return
			}
			// 上传小并发 3：每 worker 独立 client；ensureDir 由 client 内部加锁、
			// 成功后才缓存，失败下次重试
			var upWG sync.WaitGroup
			for w := 0; w < 3; w++ {
				upWG.Add(1)
				go func() {
					defer upWG.Done()
					client := &openListClient{base: baseClient.base, username: olUser, password: olPass, token: baseClient.token, ctx: task.ctx}
					for up := range readyQueue {
						path := up.path
						func() {
							defer task.completePendingGen(up.url, up.gen) // 上传结束才清 pending
							task.waitIfPaused()
							if task.isCancelled() {
								task.mu.Lock()
								task.uploadDone++
								task.mu.Unlock()
								return
							}
							relDir, _ := filepath.Rel(saveRoot, filepath.Dir(path))
							remoteDir := remoteBase
							if relDir != "." {
								remoteDir += "/" + filepath.ToSlash(relDir)
							}
							if up.remoteDir != "" {
								remoteDir = up.remoteDir // 自动分类：remote_dir/{category}/{tag}
							}
							if err := client.ensureDir(remoteDir); err != nil {
								task.log(fmt.Sprintf("创建远程目录失败 %s (%v)，继续尝试上传", remoteDir, err))
							}
							if err := retryUpload(client, path, remoteDir, opts.RetryCount, task.log, task); err != nil {
								task.mu.Lock()
								task.uploadFailed++
								task.uploadDone++
								task.mu.Unlock()
								task.log(fmt.Sprintf("上传失败 %s (%v)", filepath.Base(path), err))
								return
							}
							task.mu.Lock()
							task.uploaded++
							task.uploadDone++
							task.mu.Unlock()
							// 上传成功即标记 Uploaded（与删本地分离），保留本地不重复上传
							if dedupe && index != nil {
								rel, _ := filepath.Rel(saveRoot, path)
								markUploaded(saveRoot, filepath.ToSlash(rel))
							}
							task.log("已上传 " + filepath.Base(path))
							if deleteAfter {
								if err := os.Remove(path); err != nil {
									task.log(fmt.Sprintf("删除本地失败 %s (%v)，已标记已上传", filepath.Base(path), err))
									return
								}
								task.mu.Lock()
								task.deleted++
								task.mu.Unlock()
								task.log("已删除本地 " + filepath.Base(path))
							}
						}()
					}
				}()
			}
			upWG.Wait()
		}()
	}

	downloadQueue := make(chan imgItem, 1024)
	var queueMu sync.Mutex
	queueClosed := false
	senders := 1 // 主采集发送者，采集结束时减一
	var remaining atomic.Int64
	var dlWG sync.WaitGroup
	for i := 0; i < workers; i++ {
		dlWG.Add(1)
		go func() {
			defer dlWG.Done()
			for it := range downloadQueue {
				func() {
					uploadQueued := false
					defer func() {
						if r := recover(); r != nil {
							task.mu.Lock()
							task.failed++
							task.mu.Unlock()
							task.log(fmt.Sprintf("失败 %s (%v)", it.URL, r))
						}
						if !uploadQueued {
							task.completePending(it.URL)
						}
						task.mu.Lock()
						task.done++
						doneNow := task.done
						task.mu.Unlock()
						remaining.Add(-1)
						if doneNow%10 == 0 {
							requestSaveTasks() // 每 10 张请求落盘（合并防抖，不排队全量写）
						}
					}()
					msg, queued := downloadOne(it)
					uploadQueued = queued
					task.log(msg)
				}()
			}
		}()
	}
	// 每 30 秒落盘进度（计数+待下载清单），kill/更新后断点续采
	stopSaver := make(chan struct{})
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopSaver:
				return
			case <-ticker.C:
				saveTasks()
			}
		}
	}()
	defer close(stopSaver)

	// 流水线入队：采集回调/合并把新图立即送入下载队列，total 动态增长；
	// 限额在此生效（全部模式不兜底，仅显式 url_count 限网址图），截断只记一次日志。
	var pipeCapMu sync.Mutex
	pipeEnqueued := task.done
	pipeURLEnqueued := 0
	pipeTruncLogged := false
	enqueuePipeline := func(items []imgItem, isURL bool, countTotal bool) int {
		if len(items) == 0 || task.isCancelled() {
			return 0
		}
		pipeCapMu.Lock()
		if countTotal {
			room, limited := pipeRoom(opts.CrawlAll, opts.Depth, pipeEnqueued, pipeURLEnqueued, opts.URLCount, isURL)
			if limited && len(items) > room {
				if !pipeTruncLogged {
					pipeTruncLogged = true
					task.log(fmt.Sprintf("采集图片超过显式网址上限，多余 %d 张不入下载队列", len(items)-room))
				}
				items = items[:room]
			}
		}
		pipeEnqueued += len(items)
		if isURL {
			pipeURLEnqueued += len(items)
		}
		pipeCapMu.Unlock()
		if len(items) == 0 {
			return 0
		}
		if countTotal {
			task.mu.Lock()
			task.total += len(items)
			task.mu.Unlock()
		}
		remaining.Add(int64(len(items)))
		task.setPending(items)
		for _, it := range items {
			downloadQueue <- it // 工人边采边下；取消时工人快速排空返回已取消
		}
		return len(items)
	}
	task.pipeMu.Lock()
	task.pipeFn = func(items []imgItem, isURL bool) { enqueuePipeline(items, isURL, true) }
	task.pipeMu.Unlock()

	srcCats := map[string]bool{}
	for _, k := range opts.Categories {
		srcCats[k] = true
	}
	srcURLs := map[string]bool{}
	for _, u := range opts.URLs {
		srcURLs[canonicalPageURL(u)] = true
	}
	srcKeyword := opts.Keyword
	var srcMu sync.Mutex
	addSourceFn := func(body map[string]any) {
		queueMu.Lock()
		if queueClosed {
			queueMu.Unlock()
			task.log("任务下载已结束，追加采集忽略")
			return
		}
		senders++
		queueMu.Unlock()
		defer func() {
			queueMu.Lock()
			senders--
			queueMu.Unlock()
		}()
		newOpts, _, errStr := buildCrawlOpts(body)
		if errStr != "" {
			task.log("追加/修改参数无效，忽略本次修改: " + errStr)
			return
		}
		task.setOpts(newOpts) // 参数修改（间隔/大小/模式等）立即对后续生效
		newCount := newOpts.Count
		if newCount == 0 {
			newCount = 1000000000
		}
		forceRecollect := newCount != count || newOpts.Depth != opts.Depth
		count = newCount
		opts = newOpts
		var added []imgItem
		srcMu.Lock()
		defer srcMu.Unlock()
		task.mu.Lock()
		task.collecting = true
		totalBefore := task.total
		task.mu.Unlock()
		defer func() {
			task.mu.Lock()
			task.collecting = false
			task.collectFound = task.total
			task.mu.Unlock()
		}()
		for _, preset := range allCategories() {
			wanted := false
			for _, k := range newOpts.Categories {
				if k == preset.Key {
					wanted = true
				}
			}
			if !wanted || (srcCats[preset.Key] && !forceRecollect) {
				continue
			}
			srcCats[preset.Key] = true
			setCurrent(fmt.Sprintf("分类「%s」正在采集中", preset.Name))
			task.log(fmt.Sprintf("新增分类「%s」搜索中…", preset.Name))
			p := preset
			sub := cleanTagRe.ReplaceAllString(preset.Name, "_")
			for _, it := range collectFromCategory(task, &p, "", newOpts.Sorting, newCount, newOpts.MinSizeKB, newOpts.Depth, task.log, newOpts.Tiers, task.foundCallback(false, nil, sub), newOpts.Sources) {
				seenMu.Lock()
				if !seenURLs[it.URL] {
					seenURLs[it.URL] = true
					it.Sub, it.HasSub = sub, true
					added = append(added, it)
				}
				seenMu.Unlock()
			}
		}
		if newOpts.Keyword != "" && (newOpts.Keyword != srcKeyword || forceRecollect) {
			srcKeyword = newOpts.Keyword
			setCurrent(fmt.Sprintf("关键词「%s」正在采集中", newOpts.Keyword))
			task.log(fmt.Sprintf("新增关键词「%s」搜索中…", newOpts.Keyword))
			kwSub := cleanTagRe.ReplaceAllString(newOpts.Keyword, "_")
			for _, it := range collectFromCategory(task, nil, newOpts.Keyword, newOpts.Sorting, newCount, newOpts.MinSizeKB, newOpts.Depth, task.log, newOpts.Tiers, task.foundCallback(false, nil, kwSub), newOpts.Sources) {
				seenMu.Lock()
				if !seenURLs[it.URL] {
					seenURLs[it.URL] = true
					it.Sub, it.HasSub = kwSub, true
					added = append(added, it)
				}
				seenMu.Unlock()
			}
		}
		for _, pageURL := range newOpts.URLs {
			if srcURLs[canonicalPageURL(pageURL)] && !forceRecollect {
				continue
			}
			srcURLs[canonicalPageURL(pageURL)] = true
			task.mu.Lock()
			task.urls = append(task.urls, map[string]string{"url": pageURL, "state": "active"})
			task.current = pageURL + " 正在采集中"
			task.mu.Unlock()
			task.log("新增网址采集 " + pageURL)
			host := ""
			if u, err := url.Parse(pageURL); err == nil {
				host = u.Host
			}
			forcedSub := forcedURLSub(newOpts, pageURL)
			onFound := task.foundCallback(true, forcedSub, host)
			var found []imgItem
			if newOpts.Depth == depthSelected {
				found = collectFromURL(pageURL, depthSelected, 0, task.log, task, forcedSub, onFound, sharedPages)
			} else if strings.Contains(host, "konachan.net") {
				found = collectKonachan(pageURL, newOpts.Count, task.log, task, onFound, newOpts.Depth)
			} else if strings.Contains(host, "veil.ortlinde.com") {
				found = collectVeilAPI(pageURL, newOpts.Count, task.log, task, onFound, newOpts.Depth)
			} else {
				// 页数不兜底（0=不限）；depth 原样传入，区分当前页面+子链(-1)与所有页面(-3)
				found = collectFromURL(pageURL, newOpts.Depth, 0, task.log, task, forcedSub, onFound, sharedPages)
			}
			found = applyForcedURLSub(found, forcedSub)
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
			// 追加图片已在采集回调中实时入下载队列（限额/total 由流水线统一处理），
			// 这里只补登记未实时入队的并按 total 增量报数，不重复入队
			task.noteFound(added, true)
			task.mu.Lock()
			addedN := task.total - totalBefore
			task.mu.Unlock()
			requestSaveTasks()
			task.log(fmt.Sprintf("已追加 %d 张到下载队列（边采边下）", addedN))
		}
		setCurrent("正在下载图片")
	}
	task.addSourceMu.Lock()
	task.addSource = addSourceFn
	pending := task.pendingSources
	if task.restored {
		task.adding.Add(int64(len(pending))) // 恢复的排队来源补计数
	}
	task.pendingSources = nil
	task.addSourceMu.Unlock()
	for _, b := range pending {
		task.log("执行采集阶段排队的新增来源")
		b := b
		go func() {
			defer task.adding.Add(-1) // queueAddSource 时已计数
			defer func() {
				if r := recover(); r != nil {
					task.log(fmt.Sprintf("追加采集出错: %v", r))
				}
			}()
			addSourceFn(b)
		}()
	}

	// 流水线启动：恢复清单先入队下载，主采集随后边采边下
	if resuming {
		enqueuePipeline(images, true, false)
	} else {
		enqueuePipeline(images, false, true)
		enqueuePipeline(urlImages, true, true)
	}
	task.mu.Lock()
	task.collecting = !resuming
	task.mu.Unlock()
	saveTasks()

	if !resuming && opts.Keyword != "" && !task.isCancelled() && !task.resumeSourcesDone["keyword"] {
		setCurrent(fmt.Sprintf("关键词「%s」正在采集中", opts.Keyword))
		task.log(fmt.Sprintf("关键词「%s」搜索中…", opts.Keyword))
		var first *Category
		if len(presets) > 0 {
			first = &presets[0]
		}
		kwSub := cleanTagRe.ReplaceAllString(opts.Keyword, "_")
		addFound(collectFromCategory(task, first, opts.Keyword, opts.Sorting, count, opts.MinSizeKB, opts.Depth, task.log, opts.Tiers, task.foundCallback(false, nil, kwSub), opts.Sources), kwSub, true)
		if !task.isCancelled() {
			task.markSourceDone("keyword")
			saveTasks()
		}
	}
	if !resuming && opts.Keyword != "" && len(presets) > 0 {
		task.log("关键词模式：所选分类仅作搜索上下文，不再逐类重复采集")
	}
	if !resuming && opts.Keyword == "" {
		for i := range presets {
			if task.isCancelled() {
				break
			}
			preset := presets[i]
			if task.resumeSourcesDone["cat:"+preset.Key] {
				task.markSourceDone("cat:" + preset.Key)
				continue // 重启前已采完的分类跳过, 图片已在清单带回
			}
			task.waitIfPaused()
			setCurrent(fmt.Sprintf("分类「%s」正在采集中", preset.Name))
			task.log(fmt.Sprintf("分类「%s」搜索中…", preset.Name))
			addFound(collectFromCategory(task, &preset, "", opts.Sorting, count, opts.MinSizeKB, opts.Depth, task.log, opts.Tiers, task.foundCallback(false, nil, cleanTagRe.ReplaceAllString(preset.Name, "_")), opts.Sources), cleanTagRe.ReplaceAllString(preset.Name, "_"), true)
			if !task.isCancelled() {
				task.markSourceDone("cat:" + preset.Key)
				saveTasks()
			}
		}
	}

	pageURLs := opts.URLs
	if resuming {
		pageURLs = nil
	}
	task.mu.Lock()
	task.urls = nil
	for _, u := range pageURLs {
		state := "pending"
		if task.resumeURLsDone[u] {
			state = "done"
			if task.urlsDone == nil {
				task.urlsDone = map[string]bool{}
			}
			task.urlsDone[u] = true
		}
		task.urls = append(task.urls, map[string]string{"url": u, "state": state})
	}
	task.mu.Unlock()

	// 自适应 API 探测同站只做一次：216 个标签网址不再各自探测
	// /post.json 等候选（无 API 的站每网址白发 4 个请求），
	// 有 API 时也只由首个网址采一遍，后续网址直接采子链接。
	var genericMu sync.Mutex
	genericOnce := map[string]*sync.Once{}
	collectGenericOnce := func(pageURL, host string, onFound foundFunc) []imgItem {
		key := host
		if u, err := url.Parse(pageURL); err == nil {
			if strings.Contains(u.Path, "/api/") || strings.HasSuffix(u.Path, ".json") {
				key += u.Path
			}
			if u.RawQuery != "" {
				key += "?" + u.RawQuery
			}
		}
		genericMu.Lock()
		once, ok := genericOnce[key]
		if !ok {
			once = &sync.Once{}
			genericOnce[key] = once
		}
		genericMu.Unlock()
		var found []imgItem
		once.Do(func() {
			found = collectGenericAPI(pageURL, opts.Count, task.log, task, onFound, opts.Depth)
		})
		return found
	}

	crawlOneURL := func(idx int, pageURL string) {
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
		forcedSub := forcedURLSub(opts, pageURL)
		onFound := task.foundCallback(true, forcedSub, host)
		var found []imgItem
		if opts.Depth == depthSelected {
			// 选中页面（标签树勾选）：只采勾选页面本身+同图集分页，
			// 不走整站/API 外扩，推荐/兄弟不采。
			task.log(fmt.Sprintf("选中页面采集 %s（只采勾选页面及同图集分页）", pageURL))
			found = collectFromURL(pageURL, depthSelected, 0, task.log, task, forcedSub, onFound, sharedPages)
		} else if strings.Contains(host, "konachan.net") {
			task.log("konachan API 采集（post.json 分页）")
			found = collectKonachan(pageURL, opts.Count, task.log, task, onFound, opts.Depth)
		} else if strings.Contains(host, "veil.ortlinde.com") {
			n := opts.Count
			if n == 0 {
				task.log(fmt.Sprintf("veil API 采集 %s（不限制，抽到重复为止）", pageURL))
			} else {
				task.log(fmt.Sprintf("veil API 采集 %s（抽 %d 套）", pageURL, n))
			}
			found = collectVeilAPI(pageURL, n, task.log, task, onFound, opts.Depth)
		} else if depthFollowsLinks(opts.Depth) {
			if opts.Depth == depthAll {
				task.log(fmt.Sprintf("所有页面采集 %s（保留输入页，并从站点首页整站递归同域名页面，详情页优先，页数不限、总量不兜底）", pageURL))
			} else {
				task.log(fmt.Sprintf("当前页面+子链采集 %s（从输入页不限深度递归同域名子链，详情页优先，页数不限、总量不兜底）", pageURL))
			}
			found = collectGenericOnce(pageURL, host, onFound)
			// 递归模式必须采页面子链接：自适应 API 有结果也不能短路
			// （详情页整套图只在子链接里）；同站共享去重保证页面只抓一遍。
			found = append(found, collectFromURL(pageURL, opts.Depth, 0, task.log, task, forcedSub, onFound, sharedPages)...)
		} else {
			task.log("采集 " + pageURL)
			found = collectFromURL(pageURL, opts.Depth, 0, task.log, task, forcedSub, onFound, sharedPages) // 页数不兜底
		}
		found = applyForcedURLSub(found, forcedSub)
		// 每个网址采完立即合并计数并落盘断点（已采网址+已发现清单），
		// 容器更新/重启后跳过该网址继续，不再整批采完才计数归零
		seenMu.Lock()
		var fresh []imgItem
		for _, it := range found {
			if !it.HasSub {
				it.Sub, it.HasSub = host, true
			}
			if !seenURLs[it.URL] {
				seenURLs[it.URL] = true
				urlImages = append(urlImages, it)
				fresh = append(fresh, it)
			}
		}
		seenMu.Unlock()
		if len(fresh) > 0 {
			task.noteFound(fresh, true) // 逐页实时已登记的返回 0，不双计
		}
		task.mu.Lock()
		if idx < len(task.urls) {
			task.urls[idx]["state"] = "done"
		}
		task.mu.Unlock()
		if !task.isCancelled() {
			task.markURLDone(pageURL)
			task.checkpointSave()
		}
	}
	if opts.URLParallel && len(pageURLs) > 1 {
		task.log(fmt.Sprintf("%d 个网址同时采集", len(pageURLs)))
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for i, u := range pageURLs {
			if task.resumeURLsDone[u] {
				continue
			}
			wg.Add(1)
			go func(i int, u string) {
				defer wg.Done()
				sem <- struct{}{}
				crawlOneURL(i, u)
				<-sem
			}(i, u)
		}
		wg.Wait()
	} else {
		for i, u := range pageURLs {
			if task.isCancelled() {
				break
			}
			if task.resumeURLsDone[u] {
				continue
			}
			crawlOneURL(i, u)
		}
	}

	// 主采集结束：采集进度满格校准，完成判定等下载队列清空（senders 归零）
	task.mu.Lock()
	task.collecting = false
	task.collectFound = task.total
	totalNow := task.total
	task.current = "正在下载图片"
	task.mu.Unlock()
	queueMu.Lock()
	senders--
	queueMu.Unlock()
	saveTasks()
	task.log(fmt.Sprintf("采集完成共 %d 张，边采边下保存到 %s", totalNow, saveDir))
	if totalNow == 0 && !task.isCancelled() && !opts.TestOnly {
		task.log("采集失败：没有采到任何图片")
	}

	// 完成判定：remaining 归零且无追加发送者（clear 清计数不影响）
	for {
		queueMu.Lock()
		s := senders
		queueMu.Unlock()
		if remaining.Load() == 0 && task.adding.Load() == 0 && s == 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	queueMu.Lock()
	queueClosed = true
	queueMu.Unlock()
	close(downloadQueue)
	dlWG.Wait()
	task.pipeMu.Lock()
	task.pipeFn = nil
	task.pipeMu.Unlock()
	if dedupe && index != nil {
		saveHashIndex(saveRoot, index)
	}
	close(uploadQueue)
	if uploaderDone != nil {
		<-uploaderDone
	} else {
		task.mu.Lock()
		task.uploadSkipped += len(savedFiles)
		if !task.restored {
			task.uploadDone = len(savedFiles)
		} // 断点续采保留恢复的 upload_done，不清零
		task.mu.Unlock()
	}
	task.mu.Lock()
	if task.cancelled {
		task.status = "cancelled"
	} else if !opts.TestOnly && (task.total == 0 || (task.ok == 0 && task.failed > 0) ||
		(task.uploadTotal > 0 && task.uploaded == 0 && task.uploadFailed > 0)) {
		task.status = "failed" // 下载全失败或上传全失败
	} else {
		task.status = "done"
	}
	ok, skipped, failed, uploaded := task.ok, task.skipped, task.failed, task.uploaded
	cancelled := task.cancelled
	finalStatus := task.status
	task.mu.Unlock()
	if dedupe && index != nil {
		saveHashIndex(saveRoot, index)
	}
	saveTasks()
	verb := "完成"
	if cancelled {
		verb = "已取消"
	} else if finalStatus == "failed" {
		verb = "失败"
	}
	task.log(fmt.Sprintf("任务%s：成功 %d，跳过 %d，失败 %d，已上传 %d", verb, ok, skipped, failed, uploaded))
}

// trimTasksLocked 列表上限 20，但未结束任务不挤出（调用方持有 tasksMu）
func trimTasksLocked() {
	if len(tasks) <= 20 {
		return
	}
	var kept []*Task
	finished := 0
	for _, t := range tasks {
		t.mu.Lock()
		st := t.status
		t.mu.Unlock()
		if st == "running" || st == "queued" {
			kept = append(kept, t)
		} else if finished < 20 {
			kept = append(kept, t)
			finished++
		}
	}
	// 仍超限时从最旧的已结束任务开始丢
	for len(kept) > 20 {
		dropped := false
		for i := len(kept) - 1; i >= 0; i-- {
			kept[i].mu.Lock()
			st := kept[i].status
			kept[i].mu.Unlock()
			if st != "running" && st != "queued" {
				kept = append(kept[:i], kept[i+1:]...)
				dropped = true
				break
			}
		}
		if !dropped {
			break
		}
	}
	tasks = kept
}

func startTask(title string, opts *crawlOpts, body map[string]any) *Task {
	return startTaskMode(title, opts, body, false, nil)
}

// clearTestTasks 添加真实任务后清空采集测试任务（卡片/日志/计数一并消失），
// 运行中的测试先取消；表单参数与新任务不受影响。返回清除个数。
func clearTestTasks() int {
	tasksMu.Lock()
	var kept []*Task
	var removed []*Task
	for _, t := range tasks {
		isTest := false
		if o := t.getOpts(); o != nil && o.TestOnly {
			isTest = true
		}
		if b, ok := t.Body["test_only"].(bool); ok && b {
			isTest = true
		}
		if isTest {
			removed = append(removed, t)
		} else {
			kept = append(kept, t)
		}
	}
	tasks = kept
	tasksMu.Unlock()
	for _, t := range removed {
		t.cancel()
	}
	if len(removed) > 0 {
		saveTasks()
	}
	return len(removed)
}

// runTaskFn 任务执行入口（测试可替换为阻塞假任务验证并行启动）
var runTaskFn = runCrawlTask

// applyRestoreEntry 把持久化的计数/files/待下载清单带回任务（启动前调用）
func applyRestoreEntry(task *Task, entry map[string]any) {
	task.mu.Lock()
	task.total = int(num(entry["total"]))
	task.done = int(num(entry["done"]))
	task.ok = int(num(entry["ok"]))
	task.skipped = int(num(entry["skipped"]))
	task.failed = int(num(entry["failed"]))
	task.uploaded = int(num(entry["uploaded"]))
	task.uploadTotal = int(num(entry["upload_total"]))
	task.uploadDone = int(num(entry["upload_done"]))
	task.uploadFailed = int(num(entry["upload_failed"]))
	task.uploadSkipped = int(num(entry["upload_skipped"]))
	task.deduped = int(num(entry["deduped"]))
	task.deleted = int(num(entry["deleted"]))
	task.nsfwDeleted = int(num(entry["nsfw_deleted"]))
	task.ocrDeleted = int(num(entry["ocr_deleted"]))
	task.watermarkCropped = int(num(entry["watermark_cropped"]))
	if raw, ok := entry["category_counts"].(map[string]any); ok {
		task.categoryCounts = map[string]int{}
		for k, v := range raw {
			task.categoryCounts[k] = int(num(v))
		}
	}
	task.collectFound = int(num(entry["collect_found"]))
	if sr := str(entry["save_root"]); sr != "" {
		task.saveRoot = canonicalSaveRoot(sr)
	}
	task.manualRetry = boundedInt(num(entry["manual_retry"]), 50)
	for _, rel := range manualFilesOf(entry) {
		if clean, ok := safeRelPath(rel); ok {
			task.manualFiles = append(task.manualFiles, clean)
		}
	}
	if raw, ok := entry["pending_sources"].([]any); ok {
		for _, v := range raw {
			if m, ok := v.(map[string]any); ok {
				task.pendingSources = append(task.pendingSources, deepCopyMap(m))
			}
		}
	}
	if ca := str(entry["created_at"]); ca != "" {
		task.CreatedAt = ca
	}
	if raw, ok := entry["files"].([]any); ok {
		for _, f := range raw {
			if rel, ok := safeRelPath(str(f)); ok {
				task.files = append(task.files, rel)
			}
		}
	}
	task.paused = boolOf(entry["paused"]) || str(entry["status"]) == "paused"
	task.mu.Unlock()
	if raw, ok := entry["pending_items"].([]any); ok {
		for _, r := range raw {
			m, _ := r.(map[string]any)
			if m == nil || str(m["url"]) == "" {
				continue
			}
			task.resumeItems = append(task.resumeItems, imgItem{
				URL: str(m["url"]), Referer: str(m["referer"]),
				Sub: sanitizeRelDir(str(m["sub"])), HasSub: boolOf(m["has_sub"]), Album: sanitizePathComponent(str(m["album"])),
			})
		}
	}
	pipelineResume := boolOf(entry["collecting"]) && len(task.resumeItems) > 0
	if pipelineResume {
		// 流水线采集中断：pending 是已采未下+已下未传，转入已发现清单重新入队，
		// 同时带回已采网址/来源继续采剩余，不误入纯下载续采丢掉未采部分。
		// done 保留（已下载计数），total 以 done 为基数随入队动态增长。
		for _, it := range task.resumeItems {
			task.resumeCollected = append(task.resumeCollected, collectedItem{it, true})
		}
		task.resumeItems = nil
		task.mu.Lock()
		task.total = task.done
		task.mu.Unlock()
	}
	if len(task.resumeItems) == 0 {
		// 采集阶段中断：带回已发现清单+已采网址/来源，跳过已采继续剩余；
		// 清单过大未持久化(collected_truncated)时不跳过，重新采集+去重防丢图。
		// 非流水线恢复（无 pending 清单）退回重新采集：done/total 清零，
		// ok 等已完成计数保留，靠去重防重复下载
		if !pipelineResume {
			task.mu.Lock()
			task.done = 0
			task.total = 0
			task.mu.Unlock()
		}
		if !boolOf(entry["collected_truncated"]) {
			if raw, ok := entry["collected_items"].([]any); ok {
				for _, r := range raw {
					m, _ := r.(map[string]any)
					if m == nil || str(m["url"]) == "" {
						continue
					}
					task.resumeCollected = append(task.resumeCollected, collectedItem{
						imgItem: imgItem{URL: str(m["url"]), Referer: str(m["referer"]),
							Sub: str(m["sub"]), HasSub: boolOf(m["has_sub"]), Album: str(m["album"])},
						isURL: boolOf(m["is_url"]),
					})
				}
			}
			task.resumeURLsDone = map[string]bool{}
			if raw, ok := entry["urls_done"].([]any); ok {
				for _, v := range raw {
					if u := str(v); u != "" {
						task.resumeURLsDone[u] = true
					}
				}
			}
			task.resumeSourcesDone = map[string]bool{}
			if raw, ok := entry["sources_done"].([]any); ok {
				for _, v := range raw {
					if k := str(v); k != "" {
						task.resumeSourcesDone[k] = true
					}
				}
			}
			if len(task.resumeCollected) > 0 {
				task.mu.Lock()
				task.collectFound = len(task.resumeCollected) + task.done
				task.mu.Unlock()
			}
		}
	}
	task.restored = true
}

// startTaskMode restore=true 时不写 pending/LastCrawl、不发 TG（重启恢复用）。
// 任务立即并行开始，不再串行排队；仅用户真暂停的任务等继续后再跑，
// 期间 status=queued（UI 按 paused 显示已暂停），不占其他任务名额。
func startTaskMode(title string, opts *crawlOpts, body map[string]any, restore bool, entry map[string]any) *Task {
	task := newTask(title)
	if entry != nil {
		if id, _ := entry["id"].(string); len(id) == 6 {
			task.ID = id
		}
		applyRestoreEntry(task, entry) // 启动前带回计数/清单，进度从中断点继续
	}
	task.setOpts(opts)
	task.Body = deepCopyMap(body)
	if task.Body == nil {
		task.Body = map[string]any{}
	}
	if task.saveRoot == "" && opts != nil && opts.SaveDir != "" {
		task.saveRoot = canonicalSaveRoot(opts.SaveDir)
	}
	task.mu.Lock()
	paused := task.paused
	if paused {
		task.status = "queued"
	}
	task.mu.Unlock()
	tasksMu.Lock()
	tasks = append([]*Task{task}, tasks...)
	trimTasksLocked()
	tasksMu.Unlock()
	saveTasks()
	if body != nil && !restore {
		savePendingFor(task.ID, title, body)
		cfgMu.Lock()
		prevLast := cfg.LastCrawl
		cfg.LastCrawl = deepCopyMap(body)
		cfgMu.Unlock()
		if err := saveConfig(); err != nil {
			cfgMu.Lock()
			cfg.LastCrawl = prevLast
			cfgMu.Unlock()
			task.log(fmt.Sprintf("保存最近采集参数失败: %v", err))
		}
		go tgNotify(fmt.Sprintf("▶️ %s 开始采集：%s", siteName(), title), true)
	}
	task.markStarted()
	run := func() {
		if len(task.manualFiles) > 0 {
			cfgMu.RLock()
			ol := deepCopyMap(cfg.OpenList)
			saveDir := cfg.SaveDir
			cfgMu.RUnlock()
			if task.saveRoot != "" {
				saveDir = task.saveRoot
			}
			var files []map[string]any
			for _, rel := range task.manualFiles {
				files = append(files, map[string]any{"rel": rel})
			}
			runManualUpload(task, files, ol, saveDir, task.manualRetry)
			return
		}
		runTaskFn(task, task.getOpts())
	}
	if paused {
		task.log("任务已暂停，点继续后开始采集")
		go func() {
			task.waitIfPaused()
			if task.isCancelled() {
				task.mu.Lock()
				task.status = "cancelled"
				task.mu.Unlock()
				saveTasks()
				task.finishDone()
				return
			}
			task.mu.Lock()
			task.status = "running"
			task.mu.Unlock()
			saveTasks()
			run()
		}()
	} else {
		go run()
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
		if info.IsDir() {
			if strings.HasPrefix(info.Name(), ".") && rel != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(info.Name(), ".") || !imageExts[strings.ToLower(filepath.Ext(path))] {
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
	for _, it := range items {
		out = append(out, it.m)
	}
	return out
}

// listAllLocalFiles 完整枚举（上传全部用）：不限深度/数量。
func listAllLocalFiles(saveRoot string) []map[string]any {
	return listLocalFiles(saveRoot)
}
