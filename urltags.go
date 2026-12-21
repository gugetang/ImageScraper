package main

// 网址标签提取：按采集模式抓页面，提取同站子链接（链接文字作标签名），供前端勾选后添加任务。
// 当前页面只抓本页；子链1/2/3 跟进对应层数；所有页面递归跟进同域名子链（去重防环），
// 各页标签合并去重返回。未选中的标签不进任务 urls，采集时不访问。

import (
	"context"
	"encoding/json"
	"fmt"
	htmlpkg "html"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type urlTag struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Count int    `json:"count"` // 同一链接在页面出现次数（合并计数）
}

// urlTagNode 标签树节点：按页面层级任意深度递归建树（分类→子标签→…→图集名）。
// kind: category=分类/列表页，tag=子标签页，album=图集详情页（标题作图集名）。
// 同一 URL 全树只出现一次（首次发现的父级为准），环/重复引用只累加 Count。
type urlTagNode struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Kind  string `json:"kind"`
	Count int    `json:"count"`
	// ImageCount 本节点页面图片数（分页页图片并入所属节点）；-1=未抓到该页未知
	ImageCount int `json:"image_count"`
	// TotalImageCount 本节点+全部子节点图片合计（未知按 0 计）
	TotalImageCount int           `json:"total_image_count"`
	Children        []*urlTagNode `json:"children"`
}

const (
	urlTagsMaxTags     = 1000             // 最多返回标签数(超过返回总数+截断标记, 不静默丢失信息)
	urlTagsWorkers     = 8                // 提取标签并发工人数(实际抓取再受全局信号量限制)
	urlTagsPageTimeout = 20 * time.Second // 单页抓取超时
)

// urlTagsTimeout 单个网址提取总超时：所有页面递归可能很久，超时返回已提取部分+截断标记。
// var 便于测试注入短超时。
var urlTagsTimeout = 120 * time.Second

// urlTagsFetchFn 可替换的页面抓取入口（测试注入假站点，避免真实网络）
var urlTagsFetchFn = fetchCtx

var (
	anchorRe   = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a\s*>`)
	imgTagRe   = regexp.MustCompile(`(?is)<img\b([^>]*)>`)
	stripTagRe = regexp.MustCompile(`(?is)<[^>]*>`)
	pageNumRe  = regexp.MustCompile(`(?i)^(\d+|第\s*\d+\s*页|page\s*\d+|[<>\x{00ab}\x{00bb}\x{2039}\x{203a}\x{2190}\x{2192}]+)$`)
)

// navTagNames 导航/功能词（归一化：小写、去空白后精确匹配）
var navTagNames = map[string]bool{
	"首页": true, "主页": true, "上一页": true, "下一页": true, "上页": true, "下页": true,
	"登录": true, "登陆": true, "注册": true, "退出": true, "注销": true, "登出": true,
	"关于": true, "关于我们": true, "联系": true, "联系我们": true, "隐私": true,
	"隐私政策": true, "条款": true, "服务条款": true, "用户协议": true, "使用条款": true,
	"返回": true, "返回首页": true, "顶部": true, "回到顶部": true, "更多": true,
	"菜单": true, "搜索": true, "网站地图": true, "意见反馈": true, "帮助": true,
	"home": true, "homepage": true, "index": true, "login": true, "signin": true,
	"register": true, "signup": true, "logout": true, "signout": true,
	"next": true, "prev": true, "previous": true, "nextpage": true, "previouspage": true,
	"about": true, "aboutus": true, "contact": true, "contactus": true,
	"privacy": true, "privacypolicy": true, "terms": true, "termsofservice": true,
	"back": true, "top": true, "more": true, "menu": true, "search": true,
	"sitemap": true, "help": true, "faq": true,
}

// navPathHints 路径含这些段的链接多为账号/功能页，直接过滤
var navPathHints = []string{"/login", "/signin", "/register", "/signup", "/logout", "/signout"}

func normalizeTagName(s string) string {
	s = htmlpkg.UnescapeString(s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60])
	}
	return strings.TrimSpace(s)
}

func isNavTagName(name string) bool {
	key := strings.ToLower(strings.ReplaceAll(name, " ", ""))
	if navTagNames[key] {
		return true
	}
	if pageNumRe.MatchString(name) {
		return true
	}
	// 纯标点/符号
	onlyPunct := true
	for _, r := range name {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r > 127 {
			onlyPunct = false
			break
		}
	}
	return onlyPunct
}

// tagNameFromPath 链接无文字时用路径末段作名（去扩展名、-_ 转空格、URL 解码）
func tagNameFromPath(u *url.URL) string {
	seg := path.Base(strings.TrimSuffix(u.Path, "/"))
	if seg == "." || seg == "/" || seg == "" {
		return ""
	}
	if dec, err := url.PathUnescape(seg); err == nil {
		seg = dec
	}
	seg = strings.TrimSuffix(seg, path.Ext(seg))
	seg = strings.NewReplacer("-", " ", "_", " ").Replace(seg)
	return normalizeTagName(seg)
}

func samePageURL(a, b string) bool {
	norm := func(s string) string {
		if u, err := url.Parse(s); err == nil {
			u.Fragment = ""
			s = u.String()
		}
		return strings.TrimSuffix(s, "/")
	}
	return norm(a) == norm(b)
}

// extractURLTags 从单页 HTML 提取标签：同站子链接、去重合并、过滤导航、同名加路径区分。
// 返回标签列表(上限1000)、有效标签总数、是否因超过上限被截断。
func extractURLTags(htmlText, pageURL string) ([]urlTag, int, bool) {
	tags, total, truncated := extractURLTagsRaw(htmlText, pageURL)
	disambiguateTagNames(tags)
	return tags, total, truncated
}

// extractURLTagsRaw 同 extractURLTags 但不做同名区分（多页合并后统一区分，避免跨页同名冲突）。
func extractURLTagsRaw(htmlText, pageURL string) ([]urlTag, int, bool) {
	page, err := url.Parse(pageURL)
	if err != nil || page.Host == "" {
		return nil, 0, false
	}
	var tags []urlTag
	indexByURL := map[string]int{}
	seenValid := map[string]bool{}
	total := 0
	truncated := false
	for _, m := range anchorRe.FindAllStringSubmatch(htmlText, -1) {
		attrs := parseAttrs(m[1])
		href := strings.TrimSpace(attrs["href"])
		if href == "" || strings.HasPrefix(href, "#") {
			continue
		}
		lower := strings.ToLower(href)
		if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "mailto:") ||
			strings.HasPrefix(lower, "tel:") || strings.HasPrefix(lower, "data:") {
			continue
		}
		abs := resolveURL(pageURL, href)
		u, err := url.Parse(abs)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		if !strings.EqualFold(u.Host, page.Host) {
			continue // 只取同站一级链接
		}
		if imageExts[strings.ToLower(filepath.Ext(u.Path))] {
			continue
		}
		lpath := strings.ToLower(u.Path)
		navPath := false
		for _, hint := range navPathHints {
			if strings.Contains(lpath, hint) {
				navPath = true
				break
			}
		}
		if navPath {
			continue
		}
		u.Fragment = ""
		clean := u.String()
		if samePageURL(clean, pageURL) {
			continue
		}
		name := normalizeTagName(stripTagRe.ReplaceAllString(m[2], ""))
		if name == "" {
			name = normalizeTagName(attrs["title"])
		}
		if name == "" {
			// 封面链接锚文本为空：取内嵌 img 的 alt/title（图集名常在这里）
			if im := imgTagRe.FindStringSubmatch(m[2]); im != nil {
				ia := parseAttrs(im[1])
				name = normalizeTagName(ia["alt"])
				if name == "" {
					name = normalizeTagName(ia["title"])
				}
			}
		}
		if name == "" {
			name = normalizeTagName(attrs["aria-label"])
		}
		if name == "" {
			name = tagNameFromPath(u)
		}
		// 详情页（图集）链接不按导航词过滤：封面链接名回退为数字 ID 时
		// 会被分页数字规则误杀，图集节点根本不建；先以 ID 占位，
		// 抓到详情页后用 h1/title 图集名回填。
		isDetail := linkPriority(clean) == 0 && pageNumRe.MatchString(name) &&
			!isPaginationLink(pageURL, clean)
		if name == "" || (isNavTagName(name) && !isDetail) {
			continue
		}
		if i, ok := indexByURL[clean]; ok {
			tags[i].Count++
			// 重复链接（封面+标题）用更好的名称升级数字 ID 占位名
			if pageNumRe.MatchString(tags[i].Name) && !pageNumRe.MatchString(name) {
				tags[i].Name = name
			}
			continue
		}
		if seenValid[clean] {
			continue // 超上限未收录的重复链接不重复计数
		}
		seenValid[clean] = true
		total++
		if len(tags) >= urlTagsMaxTags {
			truncated = true
			continue
		}
		indexByURL[clean] = len(tags)
		tags = append(tags, urlTag{Name: name, URL: clean, Count: 1})
	}
	return tags, total, truncated
}

// disambiguateTagNames 同名不同 URL：名字后加路径区分，避免勾选时分不清
func disambiguateTagNames(tags []urlTag) {
	nameCount := map[string]int{}
	for _, t := range tags {
		nameCount[t.Name]++
	}
	for i := range tags {
		if nameCount[tags[i].Name] > 1 {
			if u, err := url.Parse(tags[i].URL); err == nil {
				p := u.Path
				if u.RawQuery != "" {
					p += "?" + u.RawQuery
				}
				tags[i].Name = tags[i].Name + "（" + p + "）"
			}
		}
	}
}

// probeURLTags 只抓当前页（depth=0）：数图片 + 提取本页标签，不下载图片、不跟随子链接。
func probeURLTags(proxyStr, rawURL string) map[string]any {
	return probeURLTagsDepth(proxyStr, rawURL, 0)
}

type probeFetchedPage struct {
	reqURL   string
	finalURL string
	htmlText string
	isImage  bool
	jsonImgs int // >=0 表示 JSON API 页的图片数，-1 表示普通 HTML 页
	err      error
}

// fetchProbePage 抓一页（走现有 fetch 通道：SSRF 校验、代理、重定向逐跳校验都不绕过，
// 并受全局抓取信号量限制）。ctx 为提取总超时，单页再封顶 urlTagsPageTimeout。
func fetchProbePage(ctx context.Context, proxyStr, rawURL string) probeFetchedPage {
	pg := probeFetchedPage{reqURL: rawURL, jsonImgs: -1}
	release, semErr := globalFetchSem.acquire(ctx)
	if semErr != nil {
		pg.err = semErr
		return pg
	}
	data, ctype, finalURL, err := urlTagsFetchFn(ctx, proxyStr, rawURL, "", urlTagsPageTimeout, 0)
	release()
	if finalURL == "" {
		finalURL = rawURL
	}
	pg.finalURL = finalURL
	if err != nil {
		pg.err = err
		return pg
	}
	if strings.HasPrefix(ctype, "image/") {
		pg.isImage = true
		return pg
	}
	trimmed := strings.TrimSpace(string(data))
	if strings.Contains(ctype, "json") || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var payload any
		if json.Unmarshal(data, &payload) == nil {
			urls, _ := extractJSONImages(payload)
			pg.jsonImgs = len(urls)
			return pg
		}
	}
	pg.htmlText = decodeHTML(data, ctype)
	return pg
}

// probeFollowLinks 从页面链接里挑可跟进的子链：同域名（与起始页 final host 一致）、
// http/https、非图片、非账号功能页。分页/导航链接也跟（为到达更深层页面），
// 它们本身不进标签清单（extractURLTagsRaw 已过滤导航词）。
func probeFollowLinks(htmlText, pageURL, startHost string) []string {
	_, links := parsePageImages(htmlText)
	var out []string
	for _, href := range links {
		href = strings.TrimSpace(href)
		if href == "" || strings.HasPrefix(href, "#") {
			continue
		}
		lower := strings.ToLower(href)
		if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "mailto:") ||
			strings.HasPrefix(lower, "tel:") || strings.HasPrefix(lower, "data:") {
			continue
		}
		abs := resolveURL(pageURL, href)
		u, err := url.Parse(abs)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		if !strings.EqualFold(u.Host, startHost) {
			continue // 跨域不跟
		}
		if imageExts[strings.ToLower(filepath.Ext(u.Path))] {
			continue
		}
		lpath := strings.ToLower(u.Path)
		navPath := false
		for _, hint := range navPathHints {
			if strings.Contains(lpath, hint) {
				navPath = true
				break
			}
		}
		if navPath {
			continue
		}
		u.Fragment = ""
		out = append(out, u.String())
	}
	return out
}

// probeURLTagsDepth 按采集模式提取标签：depth=0 只当前页，1/2/3 跟进对应层数子链，
// depth<0 所有页面递归跟进同域名子链到叶子（visited 去重防环）。
// 各页标签按 URL 合并去重（同 URL 计数累加），同名不同 URL 统一加路径区分；
// 返回上限 urlTagsMaxTags，超限或总超时都置 truncated（超时另置 timeout），
// 返回已提取部分，不静默。image_count 只数起始页（与旧口径一致）。
func probeURLTagsDepth(proxyStr, rawURL string, depth int) map[string]any {
	return probeURLTagsDepthProgress(proxyStr, rawURL, depth, nil)
}

// probeURLTagsDepthProgress 同 probeURLTagsDepth，progress 非空时每处理完一页
// 回报累计已采页数/标签总数（异步提取任务的进度显示用）。
func probeURLTagsDepthProgress(proxyStr, rawURL string, depth int, progress func(pagesFetched, tagTotal int)) map[string]any {
	out := map[string]any{
		"url": rawURL, "final_url": "", "image_count": 0,
		"tags": []urlTag{}, "tree": []*urlTagNode{}, "tag_total": 0, "truncated": false, "timeout": false,
		"pages_fetched": 0, "page_errors": 0, "depth": depth, "error": "",
	}
	u := strings.TrimSpace(rawURL)
	if parsed, err := url.Parse(u); err != nil || parsed.Scheme == "" {
		u = "https://" + u
	} else if parsed.Scheme != "http" && parsed.Scheme != "https" {
		out["error"] = "网址只支持 http/https"
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), urlTagsTimeout)
	defer cancel()

	var merged []urlTag
	indexByURL := map[string]int{}
	seenTagURL := map[string]bool{} // 含超上限未收录的，保证 tag_total 按唯一 URL 计
	tagTotal := 0
	truncated := false
	mergeTags := func(pageTags []urlTag, pageTotal int, pageTruncated bool) {
		if pageTruncated {
			truncated = true
		}
		// pageTotal 含本页超上限部分；唯一计数以 seenTagURL 为准，
		// 本页被截掉的 URL 无法逐个登记，用差额补进总数（可能与其它页重复，属上限估计）
		if extra := pageTotal - len(pageTags); extra > 0 {
			tagTotal += extra
		}
		for _, tg := range pageTags {
			if i, ok := indexByURL[tg.URL]; ok {
				merged[i].Count += tg.Count
				continue
			}
			if seenTagURL[tg.URL] {
				continue
			}
			seenTagURL[tg.URL] = true
			tagTotal++
			if len(merged) >= urlTagsMaxTags {
				truncated = true
				continue
			}
			indexByURL[tg.URL] = len(merged)
			merged = append(merged, tg)
		}
	}

	// 标签树：任意深度递归，节点按 URL 全树唯一（首次父级为准），
	// 分页等非标签页不建节点，其子标签挂到最近的祖先节点下。
	type probeQueueItem struct {
		url    string
		node   *urlTagNode // 本页对应节点（nil=分页等非标签页/起始页未建）
		attach *urlTagNode // 本页子标签挂载的父节点
		depth  int         // 节点在树中的层级（根=0）
	}
	var roots []*urlTagNode
	nodeByURL := map[string]*urlTagNode{}
	nodeCount := 0
	newNode := func(name, nodeURL, kind string, count int) *urlTagNode {
		if nodeCount >= urlTagsMaxTags {
			truncated = true
			return nil
		}
		n := &urlTagNode{Name: name, URL: nodeURL, Kind: kind, Count: count, ImageCount: -1, Children: []*urlTagNode{}}
		nodeByURL[strings.TrimSuffix(nodeURL, "/")] = n
		nodeCount++
		return n
	}
	kindOf := func(nodeURL string, nodeDepth int) string {
		if linkPriority(nodeURL) == 0 {
			return "album" // 详情页（末段数字 ID）：图集名节点
		}
		if nodeDepth <= 1 {
			return "category"
		}
		return "tag"
	}

	visitedKey := func(s string) string { return strings.TrimSuffix(s, "/") }
	visited := map[string]bool{visitedKey(u): true}
	queue := []probeQueueItem{{url: u}}
	startHost := ""
	pagesFetched, pageErrors := 0, 0
	timedOut := false
	for level := 0; len(queue) > 0; level++ {
		if depth >= 0 && level > depth {
			break
		}
		if ctx.Err() != nil {
			timedOut = true
			break
		}
		batch := queue
		queue = nil
		// 同层并发抓取，结果按队列顺序合并，保证标签顺序稳定
		results := make([]probeFetchedPage, len(batch))
		sem := make(chan struct{}, urlTagsWorkers)
		var wg sync.WaitGroup
		for i, item := range batch {
			wg.Add(1)
			go func(i int, pageURL string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				results[i] = fetchProbePage(ctx, proxyStr, pageURL)
			}(i, item.url)
		}
		wg.Wait()
		for bi, pg := range results {
			item := batch[bi]
			if pg.err != nil {
				if level == 0 {
					out["final_url"] = pg.finalURL
					out["error"] = pg.err.Error()
					return out
				}
				pageErrors++
				if ctx.Err() != nil {
					timedOut = true // 子页因总超时被取消：已提取部分照常返回
				}
				continue
			}
			pagesFetched++
			visited[visitedKey(pg.finalURL)] = true
			if level == 0 {
				out["final_url"] = pg.finalURL
				if pu, err := url.Parse(pg.finalURL); err == nil {
					startHost = pu.Host
				}
				if pg.isImage {
					out["image_count"] = 1
					out["pages_fetched"] = pagesFetched
					return out
				}
				if pg.jsonImgs >= 0 {
					out["image_count"] = pg.jsonImgs
					out["pages_fetched"] = pagesFetched
					return out
				}
				imgs, _ := parsePageImages(pg.htmlText)
				seen := map[string]bool{}
				count := 0
				for _, raw := range imgs {
					raw = strings.TrimSpace(raw)
					if raw == "" || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "blob:") {
						continue
					}
					abs := resolveURL(pg.finalURL, raw)
					if !seen[abs] {
						seen[abs] = true
						count++
					}
				}
				out["image_count"] = count
			}
			if pg.isImage || pg.jsonImgs >= 0 {
				continue // 子链是图片/JSON 页：无标签可提取，也不继续跟
			}
			// 本页节点：起始页建根；图集页抓到后用标题作图集名（album_group 逻辑）
			pageNode := item.node
			if level == 0 && pageNode == nil {
				kind := kindOf(pg.finalURL, 0)
				if kind != "album" && currentPageAlbumName(pg.finalURL, pg.htmlText) != "" {
					kind = "album"
				}
				name := extractAlbumName(pg.htmlText)
				if name == "" {
					name = startHost
				}
				pageNode = newNode(name, pg.finalURL, kind, 1)
				if pageNode != nil {
					roots = append(roots, pageNode)
				}
				item.attach = pageNode
			}
			if pageNode != nil && pageNode.Kind != "album" && level > 0 &&
				currentPageAlbumName(pg.finalURL, pg.htmlText) != "" {
				pageNode.Kind = "album" // slug 型详情页：抓到后按标题识别为图集
			}
			if pageNode != nil && pageNode.Kind == "album" {
				if name := extractAlbumName(pg.htmlText); name != "" {
					pageNode.Name = name
				}
			}
			attach := item.attach
			if pageNode != nil {
				attach = pageNode
			}
			if attach != nil {
				imgs, _ := parsePageImages(pg.htmlText)
				seenImg := map[string]bool{}
				imgCount := 0
				for _, raw := range imgs {
					raw = strings.TrimSpace(raw)
					if raw == "" || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "blob:") {
						continue
					}
					abs := resolveURL(pg.finalURL, raw)
					if !seenImg[abs] {
						seenImg[abs] = true
						imgCount++
					}
				}
				if attach.ImageCount < 0 {
					attach.ImageCount = 0
				}
				attach.ImageCount += imgCount // 分页页图片并入所属图集/分类节点
			}
			pageTags, pageTotal, pageTruncated := extractURLTagsRaw(pg.htmlText, pg.finalURL)
			mergeTags(pageTags, pageTotal, pageTruncated)
			if progress != nil {
				progress(pagesFetched, tagTotal)
			}
			// 子标签建子节点（任意深度）；已存在的节点只累加引用计数，不重复挂载
			childNodes := map[string]*urlTagNode{}
			if attach != nil {
				for _, tg := range pageTags {
					key := visitedKey(tg.URL)
					if exist, ok := nodeByURL[key]; ok {
						exist.Count += tg.Count
						childNodes[key] = exist
						continue
					}
					child := newNode(tg.Name, tg.URL, kindOf(tg.URL, item.depth+1), tg.Count)
					if child == nil {
						continue
					}
					attach.Children = append(attach.Children, child)
					childNodes[key] = child
				}
			}
			if depth < 0 || level < depth {
				for _, link := range probeFollowLinks(pg.htmlText, pg.finalURL, startHost) {
					if visited[visitedKey(link)] {
						continue
					}
					visited[visitedKey(link)] = true
					if child, ok := childNodes[visitedKey(link)]; ok {
						queue = append(queue, probeQueueItem{url: link, node: child, attach: child, depth: item.depth + 1})
					} else if exist, ok := nodeByURL[visitedKey(link)]; ok {
						queue = append(queue, probeQueueItem{url: link, node: exist, attach: exist, depth: item.depth + 1})
					} else {
						// 分页/导航等非标签页：不建节点，子标签挂当前祖先
						queue = append(queue, probeQueueItem{url: link, attach: attach, depth: item.depth})
					}
				}
			}
		}
		if progress != nil {
			progress(pagesFetched, tagTotal)
		}
		if nodeCount >= urlTagsMaxTags && len(merged) >= urlTagsMaxTags && len(queue) > 0 {
			// 树节点与平铺标签都已达返回上限：再抓也只是计数，提前停并以截断明示，
			// 避免所有页面模式对大站白抓到总超时（结果本就是已提取部分）
			truncated = true
			break
		}
		if ctx.Err() != nil && len(queue) > 0 {
			timedOut = true
			break
		}
	}
	if timedOut {
		truncated = true
	}
	disambiguateTagNames(merged)
	if merged == nil {
		merged = []urlTag{}
	}
	var fillTotals func(n *urlTagNode) int
	fillTotals = func(n *urlTagNode) int {
		total := 0
		if n.ImageCount > 0 {
			total = n.ImageCount
		}
		for _, c := range n.Children {
			total += fillTotals(c)
		}
		n.TotalImageCount = total
		return total
	}
	for _, r := range roots {
		fillTotals(r)
	}
	if roots == nil {
		roots = []*urlTagNode{}
	}
	out["tree"] = roots
	out["tags"] = merged
	out["tag_total"] = tagTotal
	out["truncated"] = truncated
	out["timeout"] = timedOut
	out["pages_fetched"] = pagesFetched
	out["page_errors"] = pageErrors
	return out
}

// probeURLTagsFn 可替换的抓取入口（测试注入，避免真实网络）
var probeURLTagsFn = probeURLTagsDepth

// handleURLTags POST /api/url-tags {urls:[...], proxy:"__config__"|"", depth:-2|-1|0|1|2|3, crawl_all:bool}
// depth 按采集模式：-1/ crawl_all=所有页面递归子链，0=当前页面，1~3=子链层数；
// -2=选中页面：提取按所有页面递归建树供勾选（采集时只采勾选节点）。
// 未传 depth 的旧前端保持只抓当前页。

// 鉴权/CSRF/JSON 校验由 handle/handlePOST 统一处理（与其它 api 一致）。
func handleURLTags(w http.ResponseWriter, body map[string]any) {
	var rawLines []string
	switch raw := body["urls"].(type) {
	case []any:
		for _, v := range raw {
			rawLines = append(rawLines, str(v))
		}
	case string:
		rawLines = strings.Split(raw, "\n")
	}
	seen := map[string]bool{}
	var urls []string
	for _, line := range rawLines {
		u := strings.TrimSpace(line)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		urls = append(urls, u)
	}
	if len(urls) == 0 {
		sendJSON(w, map[string]any{"error": "请先填网址"}, 400)
		return
	}
	depth := 0
	if boolOf(body["crawl_all"]) {
		depth = depthAll
	} else if rawDepth, ok := body["depth"]; ok {
		depth = normalizeDepth(rawDepth, true)
		if depth == depthSelected {
			depth = depthAll // 选中页面提取标签：递归建树供勾选
		}
	}
	proxyStr := str(body["proxy"])
	if proxyStr == "__config__" {
		cfgMu.RLock()
		proxyStr = cfg.Proxy
		cfgMu.RUnlock()
	}
	if boolOf(body["async"]) {
		// 异步提取：立即返回 job_id，前端轮询 /api/url-tags/status 看进度。
		// 所有页面递归提取可能远超反向代理超时，同步长请求会被代理 504 掐断，
		// 超时返回已提取部分的逻辑根本没机会生效——异步后单次请求都是短请求。
		job := startURLTagsJob(proxyStr, urls, depth)
		sendJSON(w, map[string]any{"ok": true, "job_id": job.id, "status": "running"}, 200)
		return
	}
	results := runURLTags(proxyStr, urls, depth, nil)
	sendJSON(w, map[string]any{
		"ok": true, "results": results, "truncated_urls": false, // 网址数不限, 字段保留兼容旧前端
	}, 200)
}

// runURLTags 并发提取多个网址；progress 非空时回报全部网址合计已采页数/标签数。
func runURLTags(proxyStr string, urls []string, depth int, progress func(pagesFetched, tagTotal int)) []map[string]any {
	results := make([]map[string]any, len(urls))
	workers := urlTagsWorkers
	if len(urls) < workers {
		workers = len(urls)
	}
	var progMu sync.Mutex
	lastPages := make([]int, len(urls))
	lastTags := make([]int, len(urls))
	totalPages, totalTags := 0, 0
	report := func(i, pages, tags int) {
		if progress == nil {
			return
		}
		progMu.Lock()
		totalPages += pages - lastPages[i]
		totalTags += tags - lastTags[i]
		lastPages[i], lastTags[i] = pages, tags
		p, t := totalPages, totalTags
		progMu.Unlock()
		progress(p, t)
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				u := urls[i]
				func() {
					defer func() {
						if rec := recover(); rec != nil {
							results[i] = map[string]any{
								"url": u, "final_url": "", "image_count": 0,
								"tags": []urlTag{}, "truncated": false,
								"error": fmt.Sprintf("抓取异常: %v", rec),
							}
						}
					}()
					// 单个超时/失败只记该条 error；probeURLTagsFn 被测试替换时无进度回调，
					// 完成时按结果补报一次进度
					if progress != nil && probeURLTagsFnIsDefault() {
						results[i] = probeURLTagsDepthProgress(proxyStr, u, depth, func(p, t int) { report(i, p, t) })
					} else {
						results[i] = probeURLTagsFn(proxyStr, u, depth)
					}
					if progress != nil {
						pages, _ := results[i]["pages_fetched"].(int)
						tags, _ := results[i]["tag_total"].(int)
						report(i, pages, tags)
					}
				}()
			}
		}()
	}
	for i := range urls {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return results
}

// probeURLTagsFnIsDefault 判断抓取入口是否仍为默认实现（测试注入时走注入函数）
func probeURLTagsFnIsDefault() bool {
	return fmt.Sprintf("%p", probeURLTagsFn) == fmt.Sprintf("%p", probeURLTagsDepth)
}

// ---- 异步提取任务：job 注册表，完成后保留结果供轮询取走，过期清理 ----

type urlTagsJob struct {
	id           string
	mu           sync.Mutex
	done         bool
	pagesFetched int
	tagTotal     int
	results      []map[string]any
	createdAt    time.Time
	doneAt       time.Time
}

var (
	urlTagsJobsMu sync.Mutex
	urlTagsJobs   = map[string]*urlTagsJob{}
)

// urlTagsJobTTL 完成任务结果保留时长（前端轮询取走后即不再需要）
var urlTagsJobTTL = 10 * time.Minute

func startURLTagsJob(proxyStr string, urls []string, depth int) *urlTagsJob {
	job := &urlTagsJob{id: randomIDGen() + randomIDGen(), createdAt: time.Now()}
	urlTagsJobsMu.Lock()
	// 清理过期完成任务，防注册表无限增长
	for id, j := range urlTagsJobs {
		j.mu.Lock()
		expired := j.done && time.Since(j.doneAt) > urlTagsJobTTL
		j.mu.Unlock()
		if expired {
			delete(urlTagsJobs, id)
		}
	}
	urlTagsJobs[job.id] = job
	urlTagsJobsMu.Unlock()
	go func() {
		results := runURLTags(proxyStr, urls, depth, func(pages, tags int) {
			job.mu.Lock()
			job.pagesFetched, job.tagTotal = pages, tags
			job.mu.Unlock()
		})
		job.mu.Lock()
		job.results = results
		job.done = true
		job.doneAt = time.Now()
		job.mu.Unlock()
	}()
	return job
}

// handleURLTagsStatus POST /api/url-tags/status {job_id}
// 返回 {ok,status:running|done,pages_fetched,tag_total[,results,truncated_urls]}
func handleURLTagsStatus(w http.ResponseWriter, body map[string]any) {
	id := str(body["job_id"])
	urlTagsJobsMu.Lock()
	job := urlTagsJobs[id]
	urlTagsJobsMu.Unlock()
	if job == nil {
		sendJSON(w, map[string]any{"error": "提取任务不存在或已过期，请重新提取"}, 404)
		return
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	out := map[string]any{
		"ok": true, "job_id": job.id,
		"pages_fetched": job.pagesFetched, "tag_total": job.tagTotal,
	}
	if job.done {
		out["status"] = "done"
		out["results"] = job.results
		out["truncated_urls"] = false
	} else {
		out["status"] = "running"
	}
	sendJSON(w, out, 200)
}
