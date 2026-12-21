package main

// 网址标签提取：按采集模式抓页面，提取同站子链接（链接文字作标签名），供前端勾选后添加任务。
// 当前页面只抓本页；当前页面+子链不限深度递归跟进同域名子链（去重防环），
// 各页标签合并去重返回。未选中的标签不进任务 urls，采集时不访问。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	htmlpkg "html"
	"log"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type urlTag struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Count int    `json:"count"` // 同一链接在页面出现次数（合并计数）
	// DeclaredImageCount 名称/锚文本自带张数（如「65张」「[70P]」），0=无。
	// 图集详情页不在提取深度内时靠它显示数量，优先于详情页实际计数。
	DeclaredImageCount int `json:"declared_image_count,omitempty"`
	// NavTop/NavParent 顶导航结构（Lang 层级：顶导航行=1 级，
	// 点击下拉=2 级）：NavTop=顶导航行链接，NavParent=下拉链接
	// 所属顶导航项 URL。真实首页下拉面板（着装/风格/地域/机构
	// 筛选分类）链接与顶导航同在首页 HTML 里，不区分会把下拉
	// 分类全平铺成 1 级（线上实测 209 标签平铺）。
	NavTop    bool   `json:"-"`
	NavParent string `json:"-"`
	// Chrome 链接只出现在全站共用区（推荐/相关/侧栏/页脚/导航）：
	// 这类图集不是当前分类的内容，记发现关系会让每个分类右侧
	// 都挂同一批推荐图集（线上各地域同 62 个）。
	Chrome bool `json:"-"`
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
	// DeclaredImageCount 名称/锚文本自带张数（65张/[70P]），图集数量优先取它；
	// 详情页标题回填覆盖名称后仍保留，故不只靠最终 Name 解析。
	// 随 JSON 返回：前端图集标签数量显示兜底（image_count 未知时用它），
	// 此前不导出，图集标签数量不显示。
	DeclaredImageCount int `json:"declared_image_count,omitempty"`
	declaredImageCount int
}

// discoveryParent 节点的一次发现关系：父节点 + 发现时抓取层级。
// 图集重挂时层级深的分类优先（台湾分类页发现的图集挂台湾，
// 不被首页推荐/浅层分类抢走）。
type discoveryParent struct {
	node  *urlTagNode
	level int
}

const (
	urlTagsMaxTags     = 0                // 返回标签数上限：0=不限（Lang 不限原则，大站提取不截断）
	urlTagsPageTimeout = 20 * time.Second // 单页抓取超时
)

// 提取串行逐个（Lang：记录网址逐个调用提取再记录，不要并发整批）：
// 并发整批抓子页会触发站点风控，子页全回首页内容
// （线上 same_content_as_home=208）。抓一页、记录其网址、再抓下一页。
// 检出回首页后降速：后续每页间隔 urlTagsSlowDelay，换方式重试前
// 等 urlTagsBypassDelay。var 便于测试置 0。
var (
	urlTagsSlowDelay   = 600 * time.Millisecond
	urlTagsBypassDelay = 500 * time.Millisecond
)

// urlTagsTimeout 单个网址提取总超时：0=不限（异步提取无代理超时，大站不要过早停；
// 实测 120 秒总超时导致只提取到约 200 个标签就截断）。var 便于测试注入短超时。
var urlTagsTimeout time.Duration

// urlTagsFetchFn 可替换的页面抓取入口（测试注入假站点，避免真实网络）；
// variant 为请求指纹变体（回首页绕过重试用）
var urlTagsFetchFn = fetchCtxVariant

// fetchStrategy 一次提取当前生效的抓取方式：代理（空=直连）+ 指纹变体。
// 子页回首页时逐个换方式试，成功的方式后续全程沿用，不每页重演。
type fetchStrategy struct {
	proxy   string
	variant fetchVariant
	label   string
}

// rateLimitPhrases 站点限流页文案（HTTP 200 回脚本提示也算，
// 线上实测「您的请求过于频繁」被当标签提取出来）。
var rateLimitPhrases = []string{
	"请求过于频繁", "访问过于频繁", "操作过于频繁", "访问太频繁",
	"too many requests", "rate limit", "rate-limit",
}

// pageRateLimited 本页是否被站点限流：403/429/503 状态码或限流文案。
func pageRateLimited(pg probeFetchedPage) bool {
	if se, ok := pg.err.(*httpStatusError); ok &&
		(se.Code == 403 || se.Code == 429 || se.Code == 503) {
		return true
	}
	lower := strings.ToLower(pg.htmlText)
	for _, phrase := range rateLimitPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

var (
	anchorOpenRe  = regexp.MustCompile(`(?is)<a\b((?:[^>"']|"[^"]*"|'[^']*')*?)>`)
	anchorCloseRe = regexp.MustCompile(`(?is)</a\s*>`)
	imgTagRe      = regexp.MustCompile(`(?is)<img\b([^>]*)>`)
	stripTagRe    = regexp.MustCompile(`(?is)<[^>]*>`)
	pageNumRe     = regexp.MustCompile(`(?i)^(\d+|第\s*\d+\s*页|page\s*\d+|[<>\x{00ab}\x{00bb}\x{2039}\x{203a}\x{2190}\x{2192}]+)$`)
	// declaredCountRe 名称自带张数：「65张」「共57张」「65幅」「[70P]」「(70P)」。
	// 只认带量词/括号 P 的数字，避免误取 NO.10986、日期、BOL.102 等编号。
	declaredCountRe = regexp.MustCompile(`(?i)(?:共\s*)?(\d{1,5})\s*(?:张|幅)|[\[\(（]\s*(\d{1,5})\s*p\s*[\]\)）]`)
)

// declaredAlbumImageCount 从图集名称/锚文本解析自带张数，0=无。
func declaredAlbumImageCount(name string) int {
	m := declaredCountRe.FindStringSubmatch(htmlpkg.UnescapeString(name))
	if m == nil {
		return 0
	}
	for _, g := range m[1:] {
		if g != "" {
			if n, err := strconv.Atoi(g); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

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

// sameSiteHost 同站判定：www 与裸域算同一站（采集侧 registrableDomain 同口径，
// 提取侧此前精确匹配 host，分类页里裸域图集链接会被整批过滤）。
// 只放宽 www/裸域，其它子域仍算跨站不跟。
func sameSiteHost(a, b string) bool {
	norm := func(h string) string {
		return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(h)), "www.")
	}
	return norm(a) == norm(b)
}

// isDetailPageURL 详情页判定：末段为数字 ID（可带 .html 等扩展名）。
// 图集 /album/23861 与文章 /news/51441 都是详情页；linkPriority 把 news
// 整段降为低价值，文章此前被排除在标签树外（Lang 截图：美女图片子链接没拉到）。
func isDetailPageURL(rawURL string) bool {
	segs := urlPathSegs(rawURL)
	if len(segs) == 0 {
		return false
	}
	last := segs[len(segs)-1]
	if ext := path.Ext(last); ext != "" {
		last = strings.TrimSuffix(last, ext)
	}
	if len(segs) >= 2 {
		switch segs[len(segs)-2] {
		case "page", "p", "pg": // /page/2 分页不是详情页
			return false
		}
		if isListPaginationSegs(segs) { // /album/hd/102/ 列表分页不是图集详情
			return false
		}
	}
	if len(last) < 2 { // 单数字末段多为分类编号（/cat/1），不算详情
		return false
	}
	for _, c := range last {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// isDetailLikeURL 深度外一层不抓的详情页：数字 ID 详情，或
// /album/1 这类单数字 ID 但父段明确是图集/文章的详情。
func isDetailLikeURL(rawURL string) bool {
	if isDetailPageURL(rawURL) {
		return true
	}
	segs := urlPathSegs(rawURL)
	if len(segs) < 2 {
		return false
	}
	switch segs[len(segs)-2] {
	case "album", "news", "article", "post", "detail", "gallery", "photo":
	default:
		return false
	}
	last := segs[len(segs)-1]
	if ext := path.Ext(last); ext != "" {
		last = strings.TrimSuffix(last, ext)
	}
	if last == "" {
		return false
	}
	for _, c := range last {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// isListPaginationSegs 列表分页路径：/album/hd/102/、/album/t165/2/、
// /album/new/3/（父段是列表/筛选分类，末段纯数字页码）。
// 与图集详情 /album/23861（父段 album）区分。
func isListPaginationSegs(segs []string) bool {
	if len(segs) < 3 {
		return false
	}
	parent := segs[len(segs)-2]
	if parent != "hd" && parent != "new" && parent != "hot" && parent != "list" {
		// 筛选分类 t165 形态：t+数字
		if len(parent) < 2 || parent[0] != 't' {
			return false
		}
		for _, c := range parent[1:] {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	last := segs[len(segs)-1]
	if ext := path.Ext(last); ext != "" {
		last = strings.TrimSuffix(last, ext)
	}
	if last == "" {
		return false
	}
	for _, c := range last {
		if c < '0' || c > '9' {
			return false
		}
	}
	// 分类路径下的大数字末段是图集 ID（/album/t165/58672），不是
	// 分页页码（/album/t165/2/）：旧逻辑一律当分页，canonical 剥
	// 末段把不同图集归一到分类页、extract 整批过滤，线上每页
	// 只剩导航已知链接（209 标签、台湾下 0、分页跳过 2457）。
	if n, err := strconv.Atoi(last); err == nil && n >= 10000 {
		return false
	}
	return true
}

// isListPaginationURL 列表分页链接（?p=2 / ?page=2 / /page/2 / /album/hd/102/）。
// 标签提取不跟分页：分类第一页图集已代表该分类，勾选分类采集时
// 程序会跟全部分页；提取跟分页等于把全站每个分类的几十页全抓一遍，
// 首页子链2 实测因此爆炸/被站点限流，结果只剩首页约 220 个标签。
func isListPaginationURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if isDetailPageURL(rawURL) {
		return false // 图集详情分页 /album/23861?p=2 不是列表分页
	}
	for k, vs := range u.Query() {
		switch strings.ToLower(k) {
		case "p", "page", "pageno", "page_no":
			for _, v := range vs {
				if v != "" {
					return true
				}
			}
		}
	}
	segs := urlPathSegs(rawURL)
	if len(segs) >= 2 {
		switch segs[len(segs)-2] {
		case "page", "p", "pg":
			return true
		}
	}
	return isListPaginationSegs(segs)
}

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

// canonicalTagURLKey 相同网址对比去重键（Lang：遇到相同的网址就对比去重）：
// http/https、www/裸域、尾斜杠、fragment、query 顺序、列表分页
// query（?p=2）归一到同一键，只记录/抓取一次；路径末段不剥，
// 分类下的不同图集 ID 键互不相同；
// 图集详情分页 ?p=2 图片不同，保留页码不归一。
func canonicalTagURLKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.TrimSuffix(strings.TrimSpace(raw), "/")
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	// 不剥路径末段：/album/t165/58672 与 /album/t165/58673 是不同
	// 图集，剥成 /album/t165 会让 visited 把后续图集全判已访跳过。
	// 列表分页（/album/t165/2/）与分类页键不同也无妨：分页链接在
	// extract/follow 环节按锚文本过滤，不靠 canonical 归一去重。
	path := strings.TrimSuffix(u.Path, "/")
	q := u.Query()
	if !isDetailPageURL(raw) {
		for _, k := range []string{"p", "page", "pageno", "page_no"} {
			q.Del(k)
		}
	}
	key := host + path
	if enc := q.Encode(); enc != "" {
		key += "?" + enc
	}
	return key
}

// extractURLTags 从单页 HTML 提取标签：同站子链接、去重合并、过滤导航、同名加路径区分。
// 返回标签列表(上限1000)、有效标签总数、是否因超过上限被截断。
func extractURLTags(htmlText, pageURL string) ([]urlTag, int, bool) {
	tags, total, truncated := extractURLTagsRaw(htmlText, pageURL)
	disambiguateTagNames(tags)
	return tags, total, truncated
}

type navAnchorInfo struct {
	top    bool
	parent string // 下拉链接所属顶导航项 URL（归一后）
}

var (
	navTagTokenRe  = regexp.MustCompile(`(?is)<(/?)([a-zA-Z][\w-]*)((?:[^>"']|"[^"]*"|'[^']*')*?)(/?)>`)
	navClassHintRe = regexp.MustCompile(`(?i)(^|[-_\s])(nav|menu|navbar|topbar|header)([-_\s]|$)`)
	navVoidTags    = map[string]bool{
		"img": true, "br": true, "hr": true, "input": true, "meta": true,
		"link": true, "source": true, "wbr": true, "col": true, "area": true,
	}
)

// parseNavAnchors 识别顶导航结构：返回 URL -> 顶导航行/下拉归属。
// 顶导航容器（nav/header 标签或 class/id 含 nav/menu/header）内，
// 每个顶层 li 里最浅的链接是顶导航行（1 级），同 li 内更深的
// 链接是点击下拉（2 级，父级=该 li 的顶导航项）。同一 URL 既在
// 下拉又在顶行（如岛国美女 /album/t108/）按顶行算。
// 无导航容器时返回空（调用方回退旧规则）。
func parseNavAnchors(htmlText, pageURL string) map[string]navAnchorInfo {
	type elem struct {
		id     int
		tag    string
		navish bool
	}
	type anchorEv struct {
		url   string
		stack []elem
	}
	var anchors []anchorEv
	var stack []elem
	nextID := 0
	for _, m := range navTagTokenRe.FindAllStringSubmatch(htmlText, -1) {
		closing, tag, attrsRaw, selfClose := m[1] == "/", strings.ToLower(m[2]), m[3], m[4] == "/"
		if closing {
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i].tag == tag {
					stack = stack[:i]
					break
				}
			}
			continue
		}
		if tag == "a" {
			href := strings.TrimSpace(parseAttrs(attrsRaw)["href"])
			if href != "" && !strings.HasPrefix(href, "#") &&
				!strings.HasPrefix(strings.ToLower(href), "javascript:") {
				if u, err := url.Parse(resolveURL(pageURL, href)); err == nil &&
					(u.Scheme == "http" || u.Scheme == "https") {
					if page, err := url.Parse(pageURL); err == nil && sameSiteHost(u.Host, page.Host) {
						u.Host = page.Host
						u.Fragment = ""
						cp := make([]elem, len(stack))
						copy(cp, stack)
						anchors = append(anchors, anchorEv{url: u.String(), stack: cp})
					}
				}
			}
		}
		if selfClose || navVoidTags[tag] {
			continue
		}
		attrs := parseAttrs(attrsRaw)
		navish := tag == "nav" || tag == "header" ||
			navClassHintRe.MatchString(attrs["class"]) || navClassHintRe.MatchString(attrs["id"])
		nextID++
		stack = append(stack, elem{id: nextID, tag: tag, navish: navish})
	}
	if len(anchors) == 0 {
		return nil
	}
	// 选导航容器：含链接最多的 navish 元素，同数取最深（div.nav 优先于外层 div.header）。
	// 但外层 div.header 可能包住整页（导航+图集列表），链接数最多却不是导航：
	// 含图集/文章详情链接的容器是页面外壳，优先选不含详情链接的内层导航，
	// 否则图集卡片 li 被误判导航顶行、发现父级记成根，rebuild 按
	// 「只被首页链到」把分类下图集整批剔除（线上台湾下 0 图集）。
	type cand struct {
		id, depth, count, detailCount int
	}
	cands := map[int]*cand{}
	for _, a := range anchors {
		seen := map[int]bool{}
		for depth, e := range a.stack {
			if e.navish && !seen[e.id] {
				seen[e.id] = true
				c := cands[e.id]
				if c == nil {
					c = &cand{id: e.id, depth: depth}
					cands[e.id] = c
				}
				c.count++
				if isDetailPageURL(a.url) {
					c.detailCount++
				}
			}
		}
	}
	var best *cand
	for _, c := range cands {
		if c.count < 3 {
			continue
		}
		if best == nil ||
			(best.detailCount > 0 && c.detailCount == 0) ||
			((best.detailCount > 0) == (c.detailCount > 0) &&
				(c.count > best.count || (c.count == best.count && c.depth > best.depth))) {
			best = c
		}
	}
	if best == nil {
		return nil
	}
	// 容器内链接：按顶层 li 分组（li 祖先链中无其它 li 者为顶层）
	type navLink struct {
		url     string
		depth   int // 容器内元素深度
		groupID int // 顶层 li id，0=无 li
	}
	var links []navLink
	for _, a := range anchors {
		if isDetailPageURL(a.url) {
			continue // 图集/文章/模特详情链接永不是导航项
		}
		ci := -1
		for i, e := range a.stack {
			if e.id == best.id {
				ci = i
				break
			}
		}
		if ci < 0 {
			continue
		}
		groupID := 0
		for _, e := range a.stack[ci+1:] {
			if e.tag == "li" {
				groupID = e.id
				break
			}
		}
		links = append(links, navLink{url: a.url, depth: len(a.stack) - ci, groupID: groupID})
	}
	if len(links) < 3 {
		return nil
	}
	out := map[string]navAnchorInfo{}
	set := func(u string, info navAnchorInfo) {
		if old, ok := out[u]; ok && old.top && !info.top {
			return // 顶行优先于下拉（同一 URL 两处出现）
		}
		out[u] = info
	}
	groups := map[int][]navLink{}
	var groupOrder []int
	for _, l := range links {
		if _, ok := groups[l.groupID]; !ok {
			groupOrder = append(groupOrder, l.groupID)
		}
		groups[l.groupID] = append(groups[l.groupID], l)
	}
	for _, gid := range groupOrder {
		g := groups[gid]
		if gid == 0 {
			// 无 li 结构：最浅一层为顶行，更深的挂最近的顶行项
			minDepth := g[0].depth
			for _, l := range g {
				if l.depth < minDepth {
					minDepth = l.depth
				}
			}
			lastTop := ""
			for _, l := range g {
				if l.depth <= minDepth {
					set(l.url, navAnchorInfo{top: true})
					lastTop = l.url
				} else {
					set(l.url, navAnchorInfo{parent: lastTop})
				}
			}
			continue
		}
		minDepth := g[0].depth
		for _, l := range g {
			if l.depth < minDepth {
				minDepth = l.depth
			}
		}
		topURL := ""
		for _, l := range g {
			if l.depth <= minDepth {
				set(l.url, navAnchorInfo{top: true})
				if topURL == "" {
					topURL = l.url
				}
			}
		}
		for _, l := range g {
			if l.depth > minDepth {
				set(l.url, navAnchorInfo{parent: topURL})
			}
		}
	}
	return out
}

// chromeClassHintRe 推荐区 class/id 提示：只认明确的推荐/相关/侧栏。
// widget/rank/guess/rec 等太宽，真实站主列表容器常用这些词，
// 整批主列表图集被误滤（线上台湾/香港/内地右侧全 0）。
var chromeClassHintRe = regexp.MustCompile(`(?i)(^|[-_\s])(recommend\w*|related|sidebar|side-bar)([-_\s]|$)`)

// mainClassHintRe 主列表容器 class/id 提示：进入后重置 chrome 继承，
// 分类页主列表图集保留，只有其内明确推荐区才过滤。
var mainClassHintRe = regexp.MustCompile(`(?i)(^|[-_\s])(main|content|list|gallery|albums?|grid|posts?|items?)([-_\s]|$)`)

// parseChromeAnchors 返回只在推荐区（aside/footer 或 class/id 含
// recommend/related/sidebar）出现的链接 URL 集合。header/nav 不算：
// 导航里没有图集，且真实站 header/nav 常不闭合，栈不弹出会把
// 后面整页主列表全判 chrome。同一 URL 在主列表也出现时不算 chrome。
func parseChromeAnchors(htmlText, pageURL string) map[string]bool {
	page, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	chromeOnly := map[string]bool{}
	seenMain := map[string]bool{}
	var stack []int // 每层：1=推荐区，-1=主列表（重置继承），0=中性
	var tags []string
	for _, m := range navTagTokenRe.FindAllStringSubmatch(htmlText, -1) {
		closing, tag, attrsRaw, selfClose := m[1] == "/", strings.ToLower(m[2]), m[3], m[4] == "/"
		if closing {
			for i := len(tags) - 1; i >= 0; i-- {
				if tags[i] == tag {
					tags, stack = tags[:i], stack[:i]
					break
				}
			}
			continue
		}
		if tag == "a" {
			href := strings.TrimSpace(parseAttrs(attrsRaw)["href"])
			if href != "" && !strings.HasPrefix(href, "#") &&
				!strings.HasPrefix(strings.ToLower(href), "javascript:") {
				if u, err := url.Parse(resolveURL(pageURL, href)); err == nil &&
					(u.Scheme == "http" || u.Scheme == "https") && sameSiteHost(u.Host, page.Host) {
					u.Host = page.Host
					u.Fragment = ""
					key := canonicalTagURLKey(u.String())
					inChrome := false
					for i := len(stack) - 1; i >= 0; i-- {
						if stack[i] != 0 {
							inChrome = stack[i] > 0
							break
						}
					}
					if inChrome {
						if !seenMain[key] {
							chromeOnly[key] = true
						}
					} else {
						seenMain[key] = true
						delete(chromeOnly, key)
					}
				}
			}
		}
		if selfClose || navVoidTags[tag] {
			continue
		}
		attrs := parseAttrs(attrsRaw)
		state := 0
		switch {
		case tag == "aside" || tag == "footer" ||
			chromeClassHintRe.MatchString(attrs["class"]) || chromeClassHintRe.MatchString(attrs["id"]):
			state = 1
		case tag == "main" || tag == "article" ||
			mainClassHintRe.MatchString(attrs["class"]) || mainClassHintRe.MatchString(attrs["id"]):
			state = -1
		}
		tags = append(tags, tag)
		stack = append(stack, state)
	}
	return chromeOnly
}

// scanAnchors 逐个扫描锚点：返回 [属性串, 内文] 列表。
// 内文到下一个 <a 开标签或 </a> 为止——真实站下拉 dd/列表锚点可能
// 省略 </a>，旧非贪婪正则 <a>(.*?)</a> 会把后续同级锚点的开标签
// 吞进第一个锚点内文，2 级内只提第一个网址、其余同级整批丢失
// （Lang 实测美女大全只提内地，香港/台湾没提）。
func scanAnchors(htmlText string) [][3]string {
	locs := anchorOpenRe.FindAllStringSubmatchIndex(htmlText, -1)
	var out [][3]string
	for i, loc := range locs {
		innerStart := loc[1]
		innerEnd := len(htmlText)
		nextStart := len(htmlText)
		if i+1 < len(locs) {
			innerEnd = locs[i+1][0]
			nextStart = locs[i+1][0]
		}
		after := ""
		if c := anchorCloseRe.FindStringIndex(htmlText[innerStart:innerEnd]); c != nil {
			// 锚外卡片文本（封面锚后紧跟的图集名/张数 div）：封面锚
			// title 常是站名、alt 为空，名字数量只在这里，不取就
			// 整批无名字无数量（线上 47 个）。只取到下一个锚点前。
			afterEnd := nextStart
			if afterEnd > innerStart+c[1]+600 {
				afterEnd = innerStart + c[1] + 600
			}
			after = strings.Join(strings.Fields(
				htmlpkg.UnescapeString(stripTagRe.ReplaceAllString(
					htmlText[innerStart+c[1]:afterEnd], " "))), " ")
			if r := []rune(after); len(r) > 200 {
				after = string(r[:200])
			}
			innerEnd = innerStart + c[0]
		}
		out = append(out, [3]string{htmlText[loc[2]:loc[3]], htmlText[innerStart:innerEnd], after})
	}
	return out
}

var (
	genericTagRe = regexp.MustCompile(`(?is)<([a-z][\w-]*)\b((?:[^>"']|"[^"]*"|'[^']*')*?)>`)
	onclickURLRe = regexp.MustCompile(`(?is)(?:location\.href|window\.open|location\.assign|location\.replace)\s*(?:=|\()\s*['"]([^'"]+)['"]`)
)

// isAccountPath 账号/功能页路径：提取照样记录为标签，但不入队抓取
// （登录/注册页没有图集子链接，抓了只会带来导航重复链接）。
func isAccountPath(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	lpath := strings.ToLower(u.Path)
	for _, hint := range navPathHints {
		if strings.Contains(lpath, hint) {
			return true
		}
	}
	return false
}

// pageLinkCandidates 页面全部链接候选：<a href> 之外，真实站图集卡片
// 常用 div/span 的 data-href/data-url 或 onclick 跳转，<area href> 也是链接。
// 只扫 <a> 会把这类图集整批丢掉（子页真实 HTML 却无新标签）。
// 返回 [href, 属性串, 内文片段, 锚外卡片文本]。
func pageLinkCandidates(htmlText string) [][4]string {
	var out [][4]string
	for _, m := range scanAnchors(htmlText) {
		href := strings.TrimSpace(parseAttrs(m[0])["href"])
		out = append(out, [4]string{href, m[0], m[1], m[2]})
	}
	locs := genericTagRe.FindAllStringSubmatchIndex(htmlText, -1)
	for i, loc := range locs {
		tag := strings.ToLower(htmlText[loc[2]:loc[3]])
		if tag == "a" || tag == "img" || tag == "source" || tag == "link" ||
			tag == "meta" || tag == "script" || tag == "style" {
			continue
		}
		attrsRaw := htmlText[loc[4]:loc[5]]
		attrs := parseAttrs(attrsRaw)
		href := ""
		for _, k := range []string{"data-href", "data-url", "data-link", "data-target-url"} {
			if attrs[k] != "" {
				href = attrs[k]
				break
			}
		}
		if href == "" && tag == "area" {
			href = attrs["href"]
		}
		if href == "" && attrs["onclick"] != "" {
			if m := onclickURLRe.FindStringSubmatch(attrs["onclick"]); m != nil {
				href = m[1]
			}
		}
		if strings.TrimSpace(href) == "" {
			continue
		}
		innerEnd := len(htmlText)
		// 内文片段到本元素闭合标签或下一个链接候选前，避免串到
		// 后面卡片的名称/张数（串到「1张」会把本卡片误杀）。
		if ci := strings.Index(strings.ToLower(htmlText[loc[1]:]), "</"+tag+">"); ci >= 0 {
			innerEnd = loc[1] + ci
		}
		for j := i + 1; j < len(locs); j++ {
			ntag := strings.ToLower(htmlText[locs[j][2]:locs[j][3]])
			na := parseAttrs(htmlText[locs[j][4]:locs[j][5]])
			if ntag == "a" || na["data-href"] != "" || na["data-url"] != "" ||
				na["data-link"] != "" || na["onclick"] != "" {
				if locs[j][0] < innerEnd {
					innerEnd = locs[j][0]
				}
				break
			}
		}
		if innerEnd > loc[1]+2000 {
			innerEnd = loc[1] + 2000
		}
		out = append(out, [4]string{href, attrsRaw, htmlText[loc[1]:innerEnd], ""})
	}
	// iframe 内嵌列表页也是子链入口。
	for _, m := range iframeSrcRe.FindAllStringSubmatch(htmlText, -1) {
		if href := strings.TrimSpace(parseAttrs(m[1])["src"]); href != "" {
			out = append(out, [4]string{href, m[1], "", ""})
		}
	}
	// JS 渲染/接口型站点：图集链接不在 <a> 里，而在 <script> 的
	// JSON 状态（__NEXT_DATA__/INITIAL_STATE/接口返回内嵌）中，
	// 形态为 "/album/123" 或转义 "\/album\/123"，旁带 title/name。
	// 只扫 <a>/data-* 时子页真实 HTML（63KB、标题为站名壳）却
	// 无新标签，样本链接全是导航已访——这类链接必须一并记录再调用。
	out = append(out, scriptLinkCandidates(htmlText)...)
	return out
}

var (
	iframeSrcRe    = regexp.MustCompile(`(?is)<iframe\b([^>]*)>`)
	scriptBlockRe  = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script>`)
	scriptURLRe    = regexp.MustCompile(`["']((?:https?:)?//[^"'\s<>]+|/[^"'\s<>]+)["']`)
	scriptNameRe   = regexp.MustCompile(`(?i)"(?:title|name|alt)"\s*:\s*"([^"]{1,120})"`)
	scriptAssetExt = map[string]bool{".js": true, ".css": true, ".json": true, ".map": true, ".ico": true, ".xml": true, ".txt": true, ".woff": true, ".woff2": true, ".ttf": true}
)

// scriptLinkCandidates 扫描 script 内嵌 JSON/状态里的站内链接，
// 名称取链接附近的 title/name/alt 字段。接口/静态资源/模板占位不记录。
func scriptLinkCandidates(htmlText string) [][4]string {
	var out [][4]string
	seen := map[string]bool{}
	for _, blk := range scriptBlockRe.FindAllStringSubmatch(htmlText, -1) {
		body := strings.ReplaceAll(blk[1], `\/`, "/")
		for _, loc := range scriptURLRe.FindAllStringSubmatchIndex(body, -1) {
			href := strings.TrimSpace(body[loc[2]:loc[3]])
			if href == "" || href == "/" || len(href) > 300 ||
				strings.ContainsAny(href, "${}*") {
				continue
			}
			u, err := url.Parse(href)
			if err != nil {
				continue
			}
			lpath := strings.ToLower(u.Path)
			if lpath == "" || lpath == "/" || strings.Contains(lpath, "/api/") ||
				scriptAssetExt[strings.ToLower(filepath.Ext(lpath))] ||
				imageExts[strings.ToLower(filepath.Ext(lpath))] {
				continue
			}
			if seen[href] {
				continue
			}
			seen[href] = true
			// 名称：链接前后 300 字内最近的 title/name/alt JSON 字段
			lo, hi := loc[0]-300, loc[1]+300
			if lo < 0 {
				lo = 0
			}
			if hi > len(body) {
				hi = len(body)
			}
			// JSON 对象里 title 在 url 前：取链接前最近的，防串到
			// 下一个对象的标题（图集甲串成图集乙）；前无才取后。
			name := ""
			for _, nm := range scriptNameRe.FindAllStringSubmatchIndex(body[lo:hi], -1) {
				if lo+nm[1] <= loc[0] {
					name = body[lo+nm[2] : lo+nm[3]]
				} else if name == "" {
					name = body[lo+nm[2] : lo+nm[3]]
					break
				} else {
					break
				}
			}
			name = strings.ReplaceAll(name, `"`, "")
			out = append(out, [4]string{href, `title="` + name + `"`, name, ""})
		}
	}
	return out
}

// extractURLTagsRaw 同 extractURLTags 但不做同名区分（多页合并后统一区分，避免跨页同名冲突）。
func extractURLTagsRaw(htmlText, pageURL string) ([]urlTag, int, bool) {
	page, err := url.Parse(pageURL)
	if err != nil || page.Host == "" {
		return nil, 0, false
	}
	navInfo := map[string]navAnchorInfo{}
	for u, info := range parseNavAnchors(htmlText, pageURL) {
		navInfo[canonicalTagURLKey(u)] = info
	}
	chromeOnly := parseChromeAnchors(htmlText, pageURL)
	var tags []urlTag
	indexByURL := map[string]int{}
	seenValid := map[string]bool{}
	total := 0
	truncated := false
	for _, m := range pageLinkCandidates(htmlText) {
		attrs := parseAttrs(m[1])
		href := strings.TrimSpace(m[0])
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
		if !sameSiteHost(u.Host, page.Host) {
			continue // 只取同站一级链接（www/裸域同站）
		}
		u.Host = page.Host // 裸域/www 链接归一到本页 host，避免同一图集建两个节点
		if imageExts[strings.ToLower(filepath.Ext(u.Path))] {
			continue
		}
		u.Fragment = ""
		clean := u.String()
		if samePageURL(clean, pageURL) {
			continue
		}
		// 名称候选：锚文本、a title、封面 img alt/title、aria-label。
		// 张数从全部候选里取（名称选了无张数的那个时，张数可能在 title/alt 里），
		// 且在 normalizeTagName 截断 60 字之前解析，长标题末尾的「65张」不丢。
		var imgAlt, imgTitle string
		if im := imgTagRe.FindStringSubmatch(m[2]); im != nil {
			ia := parseAttrs(im[1])
			imgAlt, imgTitle = ia["alt"], ia["title"]
		}
		candidates := []string{
			stripTagRe.ReplaceAllString(m[2], ""),
			attrs["title"], attrs["data-title"], imgAlt, imgTitle, attrs["aria-label"],
		}
		declared := 0
		for _, c := range []string{attrs["title"], attrs["data-title"], imgAlt, imgTitle, attrs["aria-label"], candidates[0]} {
			if declared = declaredAlbumImageCount(c); declared > 0 {
				break
			}
		}
		// 锚外卡片文本里的张数（封面锚无张数、卡片 div 写「65张」）
		contextDeclared := declaredAlbumImageCount(m[3])
		if declared == 0 {
			declared = contextDeclared
		}
		// 名称取第一个非导航词候选；全是导航词时用路径名，
		// 但链接本身照样记录（锚文本「更多/下一页」的图集不能丢）。
		name := ""
		for _, c := range candidates {
			if n := normalizeTagName(c); n != "" && !isNavTagName(n) {
				name = n
				break
			}
		}
		if name == "" {
			name = tagNameFromPath(u)
		}
		if name == "" {
			for _, c := range candidates {
				if name = normalizeTagName(c); name != "" {
					break
				}
			}
		}
		if name == "" {
			name = u.Host
		}
		// 封面锚（锚文本空、title 是站名）名字取锚外卡片文本：
		// 去掉张数后即图集名；锚文本本身有名字时不覆盖。
		if strings.TrimSpace(candidates[0]) == "" && m[3] != "" {
			ctxName := normalizeTagName(declaredCountRe.ReplaceAllString(m[3], " "))
			if ctxName != "" && !isNavTagName(ctxName) && !pageNumRe.MatchString(ctxName) {
				name = ctxName
			}
		}
		// 详情页（图集）链接不按导航词过滤：封面链接名回退为数字 ID 时
		// 会被分页数字规则误杀，图集节点根本不建；先以 ID 占位，
		// 抓到详情页后用 h1/title 图集名回填。
		// 列表分页 vs 分类下图集靠锚文本区分：分页锚文本是页码/
		// 上一页/下一页，图集锚带图集名/张数/封面图。旧逻辑只看
		// URL 形态，/album/t165/58672 这类图集被当分页整批过滤，
		// 分类页只剩导航已知链接（线上 209 标签、台湾下 0）。
		// 记录所有同域名链接为标签（Lang）：不再按导航词/分页形态/
		// 账号路径过滤——真实图集链接形态多样，过滤规则把图集整批
		// 丢掉（子页真实 HTML 63817B 却无新标签、总数停在 220）。
		// 分页/账号页只在入队抓取环节跳过，不在这里丢记录。
		// 图片少于2张不列标签：名称自带张数为 1 的不记录。
		if declared > 0 && declared < 2 {
			continue
		}
		if i, ok := indexByURL[canonicalTagURLKey(clean)]; ok {
			tags[i].Count++
			if tags[i].DeclaredImageCount == 0 {
				tags[i].DeclaredImageCount = declared
			}
			// 重复链接（封面+标题）用更好的名称升级数字 ID/纯张数占位名
			// （真实站封面锚文本只有「65 张」，标题锚才是图集名）
			countOnly := regexp.MustCompile(`^\d+\s*(张|幅)$`).MatchString(tags[i].Name)
			if (pageNumRe.MatchString(tags[i].Name) || countOnly || tags[i].Name == u.Host) &&
				!pageNumRe.MatchString(name) && declaredAlbumImageCount(name) == 0 {
				tags[i].Name = name
			}
			// 同一 URL 下拉+顶行都出现：顶行身份与名称优先（岛国美女 vs 日本）
			if ni, ok := navInfo[canonicalTagURLKey(clean)]; ok {
				if ni.top && !tags[i].NavTop {
					tags[i].NavTop = true
					tags[i].NavParent = ""
					if !pageNumRe.MatchString(name) {
						tags[i].Name = name
					}
				} else if !tags[i].NavTop && tags[i].NavParent == "" {
					tags[i].NavParent = ni.parent
				}
			}
			continue
		}
		if seenValid[canonicalTagURLKey(clean)] {
			continue // 超上限未收录的重复链接不重复计数
		}
		seenValid[canonicalTagURLKey(clean)] = true
		total++
		if urlTagsMaxTags > 0 && len(tags) >= urlTagsMaxTags {
			truncated = true
			continue
		}
		indexByURL[canonicalTagURLKey(clean)] = len(tags)
		tg := urlTag{Name: name, URL: clean, Count: 1, DeclaredImageCount: declared,
			Chrome: chromeOnly[canonicalTagURLKey(clean)]}
		if ni, ok := navInfo[canonicalTagURLKey(clean)]; ok {
			tg.NavTop = ni.top
			if !ni.top {
				tg.NavParent = ni.parent
			}
		}
		tags = append(tags, tg)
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
	reqURL        string
	finalURL      string
	htmlText      string
	htmlBytes     int    // 原始响应字节数：子页空壳时明显小于真实分类页
	title         string // 页面 <title>：空壳/挑战页标题与真实分类页不同
	imageCount    int    // 本页图片数（去重）：子页与首页对比判空壳/JS 壳
	linkCount     int    // 本页链接候选数（含 script 内嵌）
	scriptCount   int    // 本页 <script> 数：JS 渲染壳脚本多、图集链接在接口里
	embeddedLinks int    // script 内嵌链接数
	contentHash   string // HTML 指纹：子页与首页完全相同=被回首页内容
	isImage       bool
	jsonImgs      int // >=0 表示 JSON API 页的图片数，-1 表示普通 HTML 页
	err           error
}

var pageTitleRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// probePageTitle 取页面标题（诊断用，截断防日志/响应膨胀）
func probePageTitle(htmlText string) string {
	m := pageTitleRe.FindStringSubmatch(htmlText)
	if m == nil {
		return ""
	}
	title := normalizeTagName(stripTagRe.ReplaceAllString(m[1], ""))
	if r := []rune(title); len(r) > 80 {
		title = string(r[:80])
	}
	return title
}

// fetchProbePage 抓一页（走现有 fetch 通道：SSRF 校验、代理、重定向逐跳校验都不绕过，
// 并受全局抓取信号量限制）。ctx 为提取总超时，单页再封顶 urlTagsPageTimeout。
func fetchProbePage(ctx context.Context, strat fetchStrategy, rawURL, referer string) probeFetchedPage {
	pg := probeFetchedPage{reqURL: rawURL, jsonImgs: -1}
	release, semErr := globalFetchSem.acquire(ctx)
	if semErr != nil {
		pg.err = semErr
		return pg
	}
	data, ctype, finalURL, err := urlTagsFetchFn(ctx, strat.proxy, rawURL, referer, urlTagsPageTimeout, 0, strat.variant)
	release()
	if finalURL == "" {
		finalURL = rawURL
	}
	pg.finalURL = finalURL
	pg.htmlBytes = len(data)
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
	pg.htmlBytes = len(data)
	pg.title = probePageTitle(pg.htmlText)
	sum := sha256.Sum256([]byte(pg.htmlText))
	pg.contentHash = hex.EncodeToString(sum[:8])
	pg.scriptCount = len(scriptBlockRe.FindAllString(pg.htmlText, -1))
	pg.embeddedLinks = len(scriptLinkCandidates(pg.htmlText))
	pg.linkCount = len(pageLinkCandidates(pg.htmlText))
	imgs, _ := parsePageImages(pg.htmlText)
	seenImg := map[string]bool{}
	for _, raw := range imgs {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "blob:") {
			continue
		}
		if abs := resolveURL(pg.finalURL, raw); !seenImg[abs] {
			seenImg[abs] = true
			pg.imageCount++
		}
	}
	return pg
}

// safeURLForLog 日志用 URL：去掉 userinfo/query/fragment，
// 避免把链接或代理地址里的凭据/token 写进日志。
func safeURLForLog(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(invalid-url)"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

var probeErrUserinfoRe = regexp.MustCompile(`(://)[^/@\s]+@`)

// safeProbeErrForLog 失败原因脱敏：错误串里可能嵌带凭据的
// 代理/目标 URL（scheme://user:pass@host），只保留 scheme 与 host 后部分。
func safeProbeErrForLog(err error) string {
	if err == nil {
		return ""
	}
	return probeErrUserinfoRe.ReplaceAllString(err.Error(), "$1")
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
		if !sameSiteHost(u.Host, startHost) {
			continue // 跨域不跟（www/裸域同站）
		}
		u.Host = startHost // 归一 host，与标签节点 URL 对齐去重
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

// probeURLTagsDepth 按采集模式提取标签：depth=0 只当前页，
// depth=-1 当前页面+子链不限深度递归同域名子链到叶子（visited 去重防环）；
// 旧 depth=1/2/3 与选中页面(-2)提取都映射为子链不限深度建树。
// 各页标签按 URL 合并去重（同 URL 计数累加），同名不同 URL 统一加路径区分；
// 返回上限 urlTagsMaxTags，超限或总超时都置 truncated（超时另置 timeout），
// 返回已提取部分，不静默。image_count 只数起始页（与旧口径一致）。
func probeURLTagsDepth(proxyStr, rawURL string, depth int) map[string]any {
	return probeURLTagsDepthProgress(proxyStr, rawURL, depth, nil)
}

// probeURLTagsDepthProgress 同 probeURLTagsDepth，progress 非空时每处理完一页
// 回报累计已采页数/标签总数（异步提取任务的进度显示用）。
func probeURLTagsDepthProgress(proxyStr, rawURL string, depth int, progress func(round, pagesFetched, tagTotal, enqueued int, currentURL string)) map[string]any {
	return probeURLTagsDepthProgressGate(proxyStr, rawURL, depth, progress, nil)
}

// probeURLTagsDepthProgressGate 同上，gate 非空时每抓下一页前等暂停解除
// （Lang：提取可暂停/继续；正在抓的一页抓完才停，不中断在途请求）。
func probeURLTagsDepthProgressGate(proxyStr, rawURL string, depth int, progress func(round, pagesFetched, tagTotal, enqueued int, currentURL string), gate *urlTagsPauseGate) map[string]any {
	depth = normalizeDepthValue(depth)
	if depth == depthSelected {
		depth = depthSublink // 选中页面提取：不限深度建树供勾选
	}
	out := map[string]any{
		"url": rawURL, "final_url": "", "image_count": 0,
		"tags": []urlTag{}, "tree": []*urlTagNode{}, "tag_total": 0, "truncated": false, "timeout": false,
		"pages_fetched": 0, "page_errors": 0, "rounds": 0, "depth": depth, "error": "",
	}
	u := strings.TrimSpace(rawURL)
	if parsed, err := url.Parse(u); err != nil || parsed.Scheme == "" {
		u = "https://" + u
	} else if parsed.Scheme != "http" && parsed.Scheme != "https" {
		out["error"] = "网址只支持 http/https"
		return out
	}
	ctx := context.Background()
	if urlTagsTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, urlTagsTimeout)
		defer cancel()
	}

	var merged []urlTag
	indexByURL := map[string]int{}
	seenTagURL := map[string]bool{} // 含超上限未收录的，保证 tag_total 按唯一 URL 计
	tagTotal := 0
	truncated := false
	mergeTags := func(pageTags []urlTag, pageTotal int, pageTruncated bool) int {
		newUnique := 0
		if pageTruncated {
			truncated = true
		}
		// pageTotal 含本页超上限部分；唯一计数以 seenTagURL 为准，
		// 本页被截掉的 URL 无法逐个登记，用差额补进总数（可能与其它页重复，属上限估计）
		if extra := pageTotal - len(pageTags); extra > 0 {
			tagTotal += extra
		}
		for _, tg := range pageTags {
			if i, ok := indexByURL[canonicalTagURLKey(tg.URL)]; ok {
				merged[i].Count += tg.Count
				if merged[i].DeclaredImageCount == 0 {
					merged[i].DeclaredImageCount = tg.DeclaredImageCount
				}
				continue
			}
			if seenTagURL[canonicalTagURLKey(tg.URL)] {
				continue
			}
			seenTagURL[canonicalTagURLKey(tg.URL)] = true
			tagTotal++
			newUnique++
			if urlTagsMaxTags > 0 && len(merged) >= urlTagsMaxTags {
				truncated = true
				continue
			}
			indexByURL[canonicalTagURLKey(tg.URL)] = len(merged)
			merged = append(merged, tg)
		}
		return newUnique
	}

	// 标签树：任意深度递归，节点按 URL 全树唯一。父级不按首次发现定：
	// 真实站点首页导航/页脚直链深层页（/album/t108/、图集、文章），
	// 首次发现父级全是根会把整棵树平铺。抓取时记录每个节点的全部发现父级，
	// 抓完后按 URL 路径层级重挂（rebuildTagTree）：B 级挂 A 级、图集挂最深发现分类。
	// 分页等非标签页不建节点，其子标签挂到最近的祖先节点下。
	type probeQueueItem struct {
		url     string
		referer string      // 发现本页的父页面 URL：抓取带 Referer，像浏览器逐级点进去
		node    *urlTagNode // 本页对应节点（nil=分页等非标签页/起始页未建）
		attach  *urlTagNode // 本页子标签挂载的父节点
		depth   int         // 节点在树中的层级（根=0）
		level   int         // BFS 距离（起始页=0，每顺一层网址 +1）
	}
	// 诊断计数（Lang：提取只剩 209 标签，要看清队列在哪一步停）：
	// 入队/各原因跳过/重定向/无新标签页，随结果返回并记服务端日志。
	diag := map[string]int{"enqueued": 1} // 起始页计 1
	var diagRounds []map[string]int
	// 无新标签子页样本（URL/HTML 长度/标题，最多 5 个）：区分
	// 导航空壳（短 HTML、站名标题）与真实页无新链接。
	var diagSamples []map[string]any
	var roots []*urlTagNode
	nodeByURL := map[string]*urlTagNode{}
	var nodeOrder []*urlTagNode // 创建顺序（重挂时子节点顺序稳定）
	discoveryParents := map[*urlTagNode][]discoveryParent{}
	topNavNodes := map[*urlTagNode]bool{} // 顶导航行节点（1 级）
	hasNavInfo := false                   // 任一页识别出顶导航结构
	nodeCount := 0
	newNode := func(name, nodeURL, kind string, count int) *urlTagNode {
		if urlTagsMaxTags > 0 && nodeCount >= urlTagsMaxTags {
			truncated = true
			return nil
		}
		n := &urlTagNode{Name: name, URL: nodeURL, Kind: kind, Count: count, ImageCount: -1, Children: []*urlTagNode{}}
		if kind == "album" {
			n.declaredImageCount = declaredAlbumImageCount(name)
		}
		nodeByURL[canonicalTagURLKey(nodeURL)] = n
		nodeOrder = append(nodeOrder, n)
		nodeCount++
		return n
	}
	recordDiscovery := func(child, parent *urlTagNode, level int) {
		if child == nil || parent == nil || child == parent {
			return
		}
		for i, p := range discoveryParents[child] {
			if p.node == parent {
				if level > p.level {
					discoveryParents[child][i].level = level
				}
				return
			}
		}
		discoveryParents[child] = append(discoveryParents[child], discoveryParent{node: parent, level: level})
	}
	kindOf := func(nodeURL string, nodeDepth int) string {
		if isDetailPageURL(nodeURL) {
			return "album" // 详情页（末段数字 ID，含文章页）：图集名节点
		}
		if nodeDepth <= 1 {
			return "category"
		}
		return "tag"
	}
	// 分类路径下数字 ID 图集（/album/t165/9001）URL 形态像分页，
	// 靠名称自带张数识别为图集叶子，右侧图集标签才显示。
	tagKindOf := func(tg urlTag, nodeDepth int) string {
		if tg.DeclaredImageCount > 0 {
			segs := urlPathSegs(tg.URL)
			if len(segs) > 0 {
				last := segs[len(segs)-1]
				if ext := path.Ext(last); ext != "" {
					last = strings.TrimSuffix(last, ext)
				}
				numeric := last != ""
				for _, c := range last {
					if c < '0' || c > '9' {
						numeric = false
						break
					}
				}
				if numeric {
					return "album"
				}
			}
		}
		return kindOf(tg.URL, nodeDepth)
	}

	siteNames := map[string]bool{} // 起始页站名候选：图集名回填时排除（详情页 h1 常是站名 logo）
	nodeSeenImgs := map[*urlTagNode]map[string]bool{}
	visitedKey := canonicalTagURLKey
	visited := map[string]bool{visitedKey(u): true}
	queue := []*probeQueueItem{{url: u}}
	// queued 待抓队列项索引：页面先被导航/分页链接入队（无节点）时，
	// 后续被标签链接发现建了节点，要回填队列项，否则抓到该页时
	// 子标签挂祖先而非本分类（台湾图集挂到女神图集的根因之一）。
	queued := map[string]*probeQueueItem{}
	// BFS 入队（Lang 逻辑）：提取到网址就记录，再顺网址往下提，
	// 不只提取填写的网址；相同网址对比去重（canonical 键），
	// 已记录/已入队/已抓的网址不重复入队，分页归一后不爆炸。
	enqueue := func(rawURL, referer string, node, attach *urlTagNode, depth, level int) bool {
		key := visitedKey(rawURL)
		if visited[key] {
			diag["visited_skip"]++
			if qi, ok := queued[key]; ok && qi.node == nil && node != nil {
				qi.node, qi.attach = node, node // 已入队待抓：回填节点
			}
			return false
		}
		visited[key] = true
		diag["enqueued"]++
		qi := &probeQueueItem{url: rawURL, referer: referer, node: node, attach: attach, depth: depth, level: level}
		queue = append(queue, qi)
		queued[key] = qi
		return true
	}
	// 首页推荐图集批次过滤时先记下：同层/后续分类页也链到它时
	// 重新入队抓详情（图集挂分类作叶子，名/数量回填）
	skippedHomeAlbums := map[string]*urlTagNode{}
	// fetchedTags 已抓页面的子标签：页面先被导航链接抓到（无节点）时，
	// 子标签挂了祖先；后来该页被标签链接发现建节点，已抓过不会重抓，
	// 要回放子标签发现关系到本节点，否则图集永远挂祖先/首页。
	type fetchedPageTags struct {
		tags  []urlTag
		level int
	}
	fetchedTags := map[string]fetchedPageTags{}
	modeDepth := depth // replay 参数 depth 是节点层级，遮蔽外层采集模式
	replayFetchedTags := func(node *urlTagNode, key string, depth int) {
		fp, ok := fetchedTags[key]
		if !ok || node == nil {
			return
		}
		for _, tg := range fp.tags {
			ck := visitedKey(tg.URL)
			child, ok := nodeByURL[ck]
			if !ok {
				child = newNode(tg.Name, tg.URL, tagKindOf(tg, depth+1), tg.Count)
				if child == nil {
					continue
				}
				node.Children = append(node.Children, child)
			}
			if child.declaredImageCount == 0 && tg.DeclaredImageCount > 0 {
				child.declaredImageCount = tg.DeclaredImageCount
			}
			if (pageNumRe.MatchString(child.Name) || siteNames[child.Name]) &&
				!pageNumRe.MatchString(tg.Name) && !siteNames[tg.Name] {
				child.Name = tg.Name // 站名/占位名被卡片名回填升级
			}
			if !(tg.Chrome && child.Kind == "album") {
				recordDiscovery(child, node, fp.level)
			}
			// 回放时图集若曾被首页推荐批次跳过抓取，分类节点已建，
			// 重新入队抓详情回填名/数量（与 exist 分支同口径）。
			if _, skipped := skippedHomeAlbums[ck]; skipped && !tg.Chrome &&
				len(roots) > 0 && node != roots[0] && modeDepth != depthCurrent {
				delete(skippedHomeAlbums, ck)
				delete(visited, ck)
				delete(queued, ck)
				enqueue(child.URL, node.URL, child, child, depth+1, fp.level+1)
			}
		}
	}
	startHost := ""
	// 首页参照（标题/内容指纹/图片数）：子页样本全是导航已访时，
	// 对比判子页是被回首页内容（软重定向/空壳，标题相同）还是
	// JS 壳（标题相同但脚本多、图片少，图集在接口里）。
	homeTitle, homeHash := "", ""
	homeImageCount := 0
	pagesFetched, pageErrors, rounds := 0, 0, 0
	lastCurrentURL := u
	// 进度回报串行化：抓取工人并发回报当前网址，回调（job 状态/测试）不需自带锁。
	// 当前网址必须在开始抓某页时就回报——旧逻辑整批并发抓完、逐页合并时才回报，
	// 抓取占绝大部分时间，轮询看到的 current_url 一直停在首页（Lang 实测）。
	var progressMu sync.Mutex
	// enqueued=已记录待采网址总数，前端百分比=已采页/已记录网址（发现新网址时分母变大）
	reportProgress := func(round, pages, tags int, current string) {
		if progress == nil || current == "" {
			return
		}
		progressMu.Lock()
		progress(round, pages, tags, diag["enqueued"], current)
		progressMu.Unlock()
	}
	timedOut := false
	// 当前抓取方式（代理+指纹）：子页回首页时换方式试，成功后沿用。
	stratLabel := func(proxy string, v fetchVariant) string {
		where := "直连"
		if proxy != "" {
			where = "代理"
		}
		switch v {
		case fetchMobileUA:
			return where + "+手机UA"
		case fetchPlainUA:
			return where + "+无指纹头"
		}
		return where + "+桌面UA"
	}
	strat := fetchStrategy{proxy: proxyStr, variant: fetchNormal, label: stratLabel(proxyStr, fetchNormal)}
	// 自动切换的代理出口只用设置里的代理（cfg.Proxy，Lang 的香港代理），
	// 不用其他代理：未开启代理入口直连（proxyStr 空），限流/回首页时切
	// cfg.Proxy；开启代理入口即 cfg.Proxy，再被限流切回直连。
	fallbackProxy := proxyStr
	if fallbackProxy == "" {
		cfgMu.RLock()
		fallbackProxy = cfg.Proxy
		cfgMu.RUnlock()
	}
	bypassFails := 0 // 连续整页换遍方式仍回首页的页数，封顶后不再逐页重试刷站
	slowed := false  // 检出回首页后降速串行
	sleepCtx := func(d time.Duration) {
		if d <= 0 {
			return
		}
		select {
		case <-time.After(d):
		case <-ctx.Done():
		}
	}
	for level := 0; len(queue) > 0; level++ {
		if depth == depthCurrent && level > 0 {
			break
		}
		if ctx.Err() != nil {
			timedOut = true
			break
		}
		batch := queue
		queue = nil
		// BFS 逐项决定抓不抓，不整批中断队列：首页推荐图集叶子不抓，
		// 不影响同层/下层分类页继续往下提；子链不限深度，顺网址
		// 逐级往下提到底（台湾在首页→女神图集→地域→台湾，台湾页
		// 本身必须抓，其图集子链接才进树）。
		{
			kept := batch[:0]
			for _, item := range batch {
				if level > 0 && len(roots) > 0 && isHomePageURL(roots[0].URL) &&
					item.node != nil && item.node.Kind == "album" {
					onlyRoot := true
					for _, p := range discoveryParents[item.node] {
						if p.node != roots[0] && p.node.Kind != "album" {
							onlyRoot = false
							break
						}
					}
					if onlyRoot {
						diag["home_album_skip"]++
						skippedHomeAlbums[visitedKey(item.url)] = item.node
						continue
					}
				}
				kept = append(kept, item)
			}
			batch = kept
		}
		if len(batch) == 0 {
			continue // 本层全被过滤（如首页推荐图集）：没实际提取，不计轮次
		}
		// 轮次按实际提取层级：本批真要抓的页面层级+1。2 级还没提
		// 就显示 2 轮是虚报（旧逻辑轮开始先报轮次、空批次也计轮）。
		round := 0
		for _, item := range batch {
			if item.level+1 > round {
				round = item.level + 1
			}
		}
		if round > rounds {
			rounds = round
		}
		roundDiag := map[string]int{"round": round, "batch": len(batch),
			"enqueued_before": diag["enqueued"], "tags_before": tagTotal, "pages_before": pagesFetched}
		diagRounds = append(diagRounds, roundDiag)
		// 同层处理顺序：浅层分类/标签页先于图集详情页。节点上限/总超时截断时，
		// 先抓分类页才能发现 B 级→图集的父级关系，图集推荐链接不抢占节点名额。
		sort.SliceStable(batch, func(i, j int) bool {
			si, sj := len(urlPathSegs(batch[i].url)), len(urlPathSegs(batch[j].url))
			if si != sj {
				return si < sj
			}
			return linkPriority(batch[i].url) > linkPriority(batch[j].url)
		})
		// 串行逐个提取（Lang 逻辑）：记录的网址逐个调用提取，
		// 抓一页就记录其网址入队，再抓下一页；不并发整批——
		// 并发整批触发风控时子页全回首页（same_content_as_home=208）。
		for _, item := range batch {
			if gate != nil && !gate.wait(ctx) {
				timedOut = true
				break
			}
			if slowed && level > 0 {
				sleepCtx(urlTagsSlowDelay) // 已检出回首页：降速串行
			}
			reportProgress(round, pagesFetched, tagTotal, item.url)
			pg := fetchProbePage(ctx, strat, item.url, item.referer)
			// 出口自动切换（Lang：默认优先直连，限流/回首页切设置代理）：
			// 子页内容与首页逐字相同=被回首页，或本页被限流（403/429/503/
			// 限流文案，含起始页），换出口逐个试：另一出口（代理↔直连）
			// 桌面/手机/无指纹头，再本出口换指纹、无 Referer。
			// 哪种拿到真实页，后续全程沿用；再被限流时反向切回。
			homeShell := level > 0 && pg.err == nil && homeHash != "" && pg.contentHash == homeHash
			rateLimited := pageRateLimited(pg)
			if homeShell || rateLimited {
				slowed = true
				if rateLimited {
					diag["rate_limited_pages"]++
				}
				if bypassFails >= 3 {
					diag["bypass_gave_up"] = 1 // 换遍出口仍不行：不再逐页重试刷站
				} else {
					type attempt struct {
						strat   fetchStrategy
						referer string
					}
					var attempts []attempt
					seenAttempt := map[string]bool{}
					addAttempt := func(proxy string, v fetchVariant, referer string) {
						if proxy == strat.proxy && v == strat.variant && referer == item.referer {
							return
						}
						key := proxy + "|" + fmt.Sprint(v) + "|" + referer
						if seenAttempt[key] {
							return
						}
						seenAttempt[key] = true
						attempts = append(attempts, attempt{
							strat:   fetchStrategy{proxy: proxy, variant: v, label: stratLabel(proxy, v)},
							referer: referer,
						})
					}
					// 另一出口：当前直连就切设置代理，当前走设置代理就切回直连
					otherExit := fallbackProxy
					if strat.proxy != "" {
						otherExit = ""
					}
					if otherExit != strat.proxy {
						addAttempt(otherExit, fetchNormal, item.referer)
						addAttempt(otherExit, fetchMobileUA, item.referer)
						addAttempt(otherExit, fetchPlainUA, item.referer)
					}
					addAttempt(strat.proxy, fetchMobileUA, item.referer)
					addAttempt(strat.proxy, fetchPlainUA, item.referer)
					addAttempt(strat.proxy, strat.variant, "") // 无 Referer 直达
					bypassed := false
					for _, att := range attempts {
						if gate != nil && !gate.wait(ctx) {
							break
						}
						if ctx.Err() != nil {
							break
						}
						sleepCtx(urlTagsBypassDelay)
						diag["bypass_attempts"]++
						if att.strat.proxy != strat.proxy {
							diag["exit_rotations"]++
						}
						alt := fetchProbePage(ctx, att.strat, item.url, att.referer)
						if alt.err == nil && !alt.isImage && alt.jsonImgs < 0 &&
							!pageRateLimited(alt) &&
							(level == 0 || homeHash == "" ||
								(alt.contentHash != "" && alt.contentHash != homeHash)) {
							pg = alt
							strat = att.strat // 成功出口后续全程沿用
							diag["bypass_success"]++
							bypassFails = 0
							bypassed = true
							log.Printf("标签提取换出口已绕过: url=%s 方式=%s",
								safeURLForLog(item.url), strat.label)
							break
						}
					}
					if !bypassed {
						bypassFails++
					}
				}
			}
			// 换遍出口仍限流：限流页不提取（文案会被当标签），跳过本页；
			// 起始页全出口限流直接报错，不返回假标签。
			if pageRateLimited(pg) {
				diag["rate_limited_skip"]++
				if level == 0 {
					out["final_url"] = pg.finalURL
					out["error"] = "站点限流，代理与直连出口均被限，请稍后再提取"
					out["diag"] = diag
					out["fetch_strategy"] = strat.label
					return out
				}
				pageErrors++
				log.Printf("标签提取子页抓取失败（限流跳过）: url=%s level=%d err=%s",
					safeURLForLog(item.url), level, safeProbeErrForLog(pg.err))
				continue
			}
			if pg.err != nil {
				if level == 0 {
					out["final_url"] = pg.finalURL
					out["error"] = pg.err.Error()
					return out
				}
				pageErrors++
				// 子页失败不能静默：记原因（状态码/代理错误等，脱敏），
				// 否则提取只剩首页标签也无从排查（线上 209 平铺教训）
				log.Printf("标签提取子页抓取失败: url=%s level=%d err=%s",
					safeURLForLog(item.url), level, safeProbeErrForLog(pg.err))
				if ctx.Err() != nil {
					timedOut = true // 子页因总超时被取消：已提取部分照常返回
				}
				continue
			}
			pagesFetched++
			lastCurrentURL = pg.finalURL
			diag["html_bytes"] += pg.htmlBytes
			if level > 0 && !samePagePath(item.url, pg.finalURL) {
				diag["redirected"]++ // 子页被重定向到别的页（常见回首页）：内容不是本页
			}
			if level == 0 {
				homeTitle, homeHash, homeImageCount = pg.title, pg.contentHash, pg.imageCount
			} else {
				if homeTitle != "" && pg.title == homeTitle {
					diag["same_title_as_home_pages"]++ // 子页标题与首页相同：软回首页/JS 壳
				}
				if homeHash != "" && pg.contentHash == homeHash {
					diag["same_content_as_home_pages"]++ // 子页内容与首页逐字相同：确被回首页
				}
			}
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
			// 本页标签先提取：slug 判定要看本页链到的图集卡片数，
			// 后面合并/建节点/入队复用同一份，不重复解析。
			pageTags, pageTotal, pageTruncated := extractURLTagsRaw(pg.htmlText, pg.finalURL)
			// 本页节点：起始页建根；图集页抓到后用标题作图集名（album_group 逻辑）
			pageNode := item.node
			// slug 型详情页识别：有 h1 且有自有图片。列表/分类页
			// （/album/new/ 最新美女图片、地域筛选页）也有 h1，封面图
			// 包在链接里不算自有图，但横幅/头像等非链接图会让自有图>0，
			// 误判为图集会被排除为父级，其图集子链接整批挂不到本分类下
			// （台湾下 0 图集）。本页链到多个图集详情卡片且自有图少于
			// 卡片数的是分类/列表页，不是图集本身。
			ownImgs := countOwnPageImages(pg.htmlText, pg.finalURL, map[string]bool{})
			detailLinks := 0
			for _, tg := range pageTags {
				if isDetailPageURL(tg.URL) && !samePagePath(tg.URL, pg.finalURL) {
					detailLinks++
				}
			}
			slugAlbum := currentPageAlbumName(pg.finalURL, pg.htmlText) != "" &&
				ownImgs > 0 && !(detailLinks >= 2 && ownImgs < detailLinks)
			if level == 0 && pageNode == nil {
				kind := kindOf(pg.finalURL, 0)
				if kind != "album" && slugAlbum {
					kind = "album"
				}
				name := extractAlbumName(pg.htmlText)
				if isHomePageURL(pg.finalURL) {
					name = "本站首页" // 顶导航 1 级项（Lang 层级定义）
				} else if name == "" {
					name = startHost
				}
				for _, c := range albumNameCandidates(pg.htmlText) {
					siteNames[c] = true
				}
				siteNames[name] = true
				pageNode = newNode(name, pg.finalURL, kind, 1)
				if pageNode != nil {
					roots = append(roots, pageNode)
				}
				item.attach = pageNode
			}
			if pageNode != nil && pageNode.Kind != "album" && level > 0 && slugAlbum {
				pageNode.Kind = "album" // slug 型详情页：抓到后按标题识别为图集
				if pageNode.declaredImageCount == 0 {
					pageNode.declaredImageCount = declaredAlbumImageCount(pageNode.Name)
				}
			}
			// 详情页被重定向到首页/其它页时，抓到的站名 title 与首页图片数
			// 不能回填到图集节点（实测 87 个图集全变站名+图125=根节点值）；
			// 保留锚文本/alt 名，数量保持未知，整页不参与提取。
			redirectedAway := pageNode != nil && pageNode.Kind == "album" && level > 0 &&
				!samePagePath(item.url, pg.finalURL)
			if redirectedAway {
				continue
			}
			if pageNode != nil && pageNode.Kind == "album" && level > 0 {
				if name := extractAlbumNameExcluding(pg.htmlText, siteNames); name != "" {
					pageNode.Name = name
					if pageNode.declaredImageCount == 0 {
						pageNode.declaredImageCount = declaredAlbumImageCount(name)
					}
				}
			}
			attach := item.attach
			if pageNode != nil {
				attach = pageNode
			}
			if attach == nil && len(roots) > 0 {
				// 非标签页（导航/分页入口）无挂载点时子标签挂根记录：
				// attach 为空会整页跳过建节点，图集链接已发现却不记录，
				// 后续只剩 visited 判定、分类下无图集。
				attach = roots[0]
			}
			// 图片数量只数节点本页+其分页的自有图片。非标签页（about/find 等）
			// 挂祖先只是为发现子标签，其模板图不能计入祖先，否则各图集
			// 数量被同一套模板图垫成相同数（实测 87 个图集全「图 54」、
			// 左侧分类全「图 125」）。
			if attach != nil && (pageNode == attach || isPaginationLink(attach.URL, pg.finalURL)) {
				seenImg := nodeSeenImgs[attach]
				if seenImg == nil {
					seenImg = map[string]bool{}
					nodeSeenImgs[attach] = seenImg
				}
				imgCount := countOwnPageImages(pg.htmlText, pg.finalURL, seenImg)
				if attach.ImageCount < 0 {
					attach.ImageCount = 0
				}
				attach.ImageCount += imgCount // 分页页图片并入所属图集/分类节点（跨页去重）
			}
			fetchedTags[visitedKey(pg.finalURL)] = fetchedPageTags{tags: pageTags, level: level}
			fetchedTags[visitedKey(item.url)] = fetchedPageTags{tags: pageTags, level: level}
			if newTags := mergeTags(pageTags, pageTotal, pageTruncated); newTags == 0 && level > 0 {
				diag["zero_new_tag_pages"]++ // 抓到了但没带来新网址：空壳/导航页/内容与已见相同
				diag["zero_new_html_bytes"] += pg.htmlBytes
				if homeTitle != "" && pg.title == homeTitle {
					diag["zero_new_same_title_pages"]++
				}
				if len(diagSamples) < 5 {
					// 前 10 个链接原文+判定：子页真实 HTML 却无新标签时，
					// 一眼看清链接形态与全被已访/分页跳过的原因，不再靠猜。
					var sampleLinks []map[string]any
					for _, cand := range pageLinkCandidates(pg.htmlText) {
						if len(sampleLinks) >= 10 {
							break
						}
						href := strings.TrimSpace(cand[0])
						if href == "" || strings.HasPrefix(href, "#") {
							continue
						}
						abs := resolveURL(pg.finalURL, href)
						reason := "new"
						switch {
						case isListPaginationURL(abs):
							reason = "pagination"
						case nodeByURL[visitedKey(abs)] != nil:
							// 已入队/已抓且已建标签节点：visited 不等于没记录，
							// 图集挂分类靠发现关系，不靠重复入队。
							reason = "recorded"
						case visited[visitedKey(abs)]:
							reason = "visited_unrecorded"
						case seenTagURL[visitedKey(abs)]:
							reason = "seen_tag"
						}
						if r := []rune(href); len(r) > 200 {
							href = string(r[:200])
						}
						sampleLinks = append(sampleLinks, map[string]any{
							"href": href, "resolved": safeURLForLog(abs), "reason": reason,
						})
					}
					diagSamples = append(diagSamples, map[string]any{
						"url": safeURLForLog(item.url), "final_url": safeURLForLog(pg.finalURL),
						"html_bytes": pg.htmlBytes, "title": pg.title,
						"home_title": homeTitle, "title_same_as_home": homeTitle != "" && pg.title == homeTitle,
						"content_same_as_home": homeHash != "" && pg.contentHash == homeHash,
						"image_count":          pg.imageCount, "home_image_count": homeImageCount,
						"link_count": pg.linkCount, "script_count": pg.scriptCount,
						"embedded_links": pg.embeddedLinks,
						"links":          sampleLinks,
					})
				}
			}
			reportProgress(round, pagesFetched, tagTotal, pg.finalURL)
			// 导航链接是全站 chrome：顶行链接父级=根，下拉链接父级=
			// 所属顶导航项，不按当前页 attach 记录（否则每页的导航
			// 都会把分类发现关系污染成当前分类，层级平铺/成环）。
			recordTagDiscovery := func(tg urlTag, node *urlTagNode) {
				// 图集/文章永远记录实际发现页：分类页链到的图集挂该分类，
				// 不能只记导航归属（误判顶行时父级=根，rebuild 会按
				// 「只被首页链到」剔除，台湾下图集整批消失）。
				if node.Kind == "album" && !tg.Chrome {
					// 推荐/侧栏/页脚里的图集不是当前分类内容，不记
					// 发现关系，否则每个分类右侧同批推荐图集。
					recordDiscovery(node, attach, level)
				}
				switch {
				case tg.NavTop:
					hasNavInfo = true
					topNavNodes[node] = true
					if len(roots) > 0 {
						recordDiscovery(node, roots[0], level)
					} else {
						recordDiscovery(node, attach, level)
					}
				case tg.NavParent != "":
					hasNavInfo = true
					if pn, ok := nodeByURL[visitedKey(tg.NavParent)]; ok && pn != node {
						recordDiscovery(node, pn, level)
					} else {
						recordDiscovery(node, attach, level)
					}
				default:
					if !(node.Kind == "album" && tg.Chrome) {
						recordDiscovery(node, attach, level)
					}
				}
			}
			// 子标签建子节点（任意深度）；已存在的节点只累加引用计数，不重复挂载
			childNodes := map[string]*urlTagNode{}
			if attach != nil {
				for _, tg := range pageTags {
					if (isListPaginationURL(tg.URL) && tg.DeclaredImageCount == 0) ||
						isPaginationLink(pg.finalURL, tg.URL) {
						continue // 分页记录为标签但不建树节点（图集分页图片并入本图集）
					}
					key := visitedKey(tg.URL)
					if exist, ok := nodeByURL[key]; ok {
						exist.Count += tg.Count
						if exist.declaredImageCount == 0 && tg.DeclaredImageCount > 0 {
							exist.declaredImageCount = tg.DeclaredImageCount
						}
						if (pageNumRe.MatchString(exist.Name) || siteNames[exist.Name]) &&
							!pageNumRe.MatchString(tg.Name) && !siteNames[tg.Name] {
							exist.Name = tg.Name // 占位名/站名被更好的锚文本/alt 名升级
						}
						if tg.NavTop && !pageNumRe.MatchString(tg.Name) && !siteNames[tg.Name] {
							exist.Name = tg.Name // 顶导航名优先于下拉名（岛国美女 vs 日本）
						}
						recordTagDiscovery(tg, exist)
						if _, skipped := skippedHomeAlbums[key]; skipped && !tg.Chrome &&
							len(roots) > 0 && attach != roots[0] && depth != depthCurrent {
							delete(skippedHomeAlbums, key)
							delete(visited, key)
							delete(queued, key)
							enqueue(exist.URL, pg.finalURL, exist, exist, item.depth+1, level+1)
						}
						childNodes[key] = exist
						if qi, ok := queued[key]; ok && qi.node == nil {
							qi.node, qi.attach = exist, exist // 已入队待抓：回填节点
						}
						continue
					}
					child := newNode(tg.Name, tg.URL, tagKindOf(tg, item.depth+1), tg.Count)
					if child == nil {
						continue
					}
					if child.declaredImageCount == 0 && tg.DeclaredImageCount > 0 {
						child.declaredImageCount = tg.DeclaredImageCount
					}
					recordTagDiscovery(tg, child)
					attach.Children = append(attach.Children, child)
					childNodes[key] = child
					if child.Kind != "album" {
						replayFetchedTags(child, key, item.depth+1)
					}
					if qi, ok := queued[key]; ok && qi.node == nil {
						qi.node, qi.attach = child, child
					}
				}
			}
			// 记录即入队：本页提取到的每个网址都顺着往下提一层
			//（分类页和图集都入队，图集抓不抓由 BFS 逐项过滤决定），
			// 不依赖 follow-link 过滤是否放行；相同网址去重不重复抓。
			// 同页入队去重：pageTags 与 followLinks 是同一批链接的两个
			// 来源，逐个都调 enqueue 会让 visited_skip 记成重复调用数
			// （线上 123362），看不出真正跳过了多少不同网址。
			enqueueAttempted := map[string]bool{}
			enqueueOnce := func(rawURL, referer string, node, attach *urlTagNode, depth, level int) {
				key := visitedKey(rawURL)
				if enqueueAttempted[key] {
					return
				}
				enqueueAttempted[key] = true
				enqueue(rawURL, referer, node, attach, depth, level)
			}
			// 分页跳过同页去重：pageTags 与 followLinks 是同一批链接，
			// 两处都计数会把 pagination_skip 记成双倍（线上 4756 无法判读）。
			// 注意不能共用 enqueueAttempted：分页 ?p=2 的 canonical 键与
			// 分类页相同，标记已尝试会把随后出现的分类页本身挡在队列外
			// （分页先出现时同级分类整批不提，线上 209 的形态之一）。
			paginationCounted := map[string]bool{}
			paginationSkipOnce := func(rawURL string) {
				if paginationCounted[rawURL] {
					return
				}
				paginationCounted[rawURL] = true
				diag["pagination_skip"]++
			}
			if depth != depthCurrent {
				for _, tg := range pageTags {
					if (isListPaginationURL(tg.URL) && tg.DeclaredImageCount == 0) || isAccountPath(tg.URL) {
						paginationSkipOnce(tg.URL)
						continue // 分页/账号页已记录为标签，不入队抓取防爆炸
					}
					// 记录到的网址每个都再提取（Lang 逻辑）：不依赖
					// attach/childNodes 是否建好，节点缺失也入队，
					// 否则记录了却不往下提，标签总数停在第一页。
					node := childNodes[visitedKey(tg.URL)]
					if node == nil {
						node = nodeByURL[visitedKey(tg.URL)]
					}
					if isPaginationLink(pg.finalURL, tg.URL) {
						// 图集分页挂本图集节点计数，不建分页节点
						enqueueOnce(tg.URL, pg.finalURL, nil, attach, item.depth, level+1)
					} else if node != nil {
						enqueueOnce(tg.URL, pg.finalURL, node, node, item.depth+1, level+1)
					} else {
						enqueueOnce(tg.URL, pg.finalURL, nil, attach, item.depth+1, level+1)
					}
				}
			}
			// 非标签链接（分页/导航等）也入队到达更深层，子标签挂祖先；
			// 当前页面 depth=0 不跟任何子链。
			if depth != depthCurrent {
				for _, link := range probeFollowLinks(pg.htmlText, pg.finalURL, startHost) {
					// 列表分页不单独抓（勾选分类采集时程序跟全部分页）；
					// 详情分页保留页码。分页链接 canonical 键与分类页相同，
					// 绝不能标 visited——分页先被遇到时会把分类页本身
					// 误判已访、永不入队（同级网址只提第一个的根因之一）。
					if isListPaginationURL(link) ||
						(isPaginationLink(pg.finalURL, link) && !isDetailPageURL(pg.finalURL)) {
						paginationSkipOnce(link)
						continue
					}
					if child, ok := childNodes[visitedKey(link)]; ok {
						enqueueOnce(link, pg.finalURL, child, child, item.depth+1, level+1)
					} else if exist, ok := nodeByURL[visitedKey(link)]; ok {
						enqueueOnce(link, pg.finalURL, exist, exist, item.depth+1, level+1)
					} else {
						enqueueOnce(link, pg.finalURL, nil, attach, item.depth, level+1)
					}
				}
			}
		}
		roundDiag["fetched"] = pagesFetched - roundDiag["pages_before"]
		roundDiag["new_tags"] = tagTotal - roundDiag["tags_before"]
		roundDiag["enqueued"] = diag["enqueued"] - roundDiag["enqueued_before"]
		delete(roundDiag, "enqueued_before")
		delete(roundDiag, "tags_before")
		delete(roundDiag, "pages_before")
		reportProgress(round, pagesFetched, tagTotal, lastCurrentURL)
		if urlTagsMaxTags > 0 && nodeCount >= urlTagsMaxTags && len(merged) >= urlTagsMaxTags && len(queue) > 0 {
			// 树节点与平铺标签都已达返回上限：再抓也只是计数，提前停并以截断明示，
			// 避免子链模式对大站白抓到总超时（结果本就是已提取部分）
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
	// 按路径层级重挂父级：首页直链深层页不再平铺在根下
	roots = rebuildTagTree(roots, nodeOrder, discoveryParents, topNavNodes, hasNavInfo)
	// 图片少于 2 张不列标签（Lang）：已知张数（名称自带或详情页实际）<2 的图集节点剔除
	removedTagURLs := map[string]bool{}
	var pruneSmallAlbums func(nodes []*urlTagNode) []*urlTagNode
	pruneSmallAlbums = func(nodes []*urlTagNode) []*urlTagNode {
		kept := nodes[:0]
		for _, n := range nodes {
			known := n.declaredImageCount
			if n.Kind == "album" && known > 0 && known < 2 {
				removedTagURLs[canonicalTagURLKey(n.URL)] = true
				continue
			}
			n.Children = pruneSmallAlbums(n.Children)
			kept = append(kept, n)
		}
		return kept
	}
	roots = pruneSmallAlbums(roots)
	{
		keptTags := merged[:0]
		for _, tg := range merged {
			if tg.DeclaredImageCount > 0 && tg.DeclaredImageCount < 2 {
				continue // 图片少于2张不列标签
			}
			if !removedTagURLs[canonicalTagURLKey(tg.URL)] {
				keptTags = append(keptTags, tg)
			}
		}
		merged = keptTags
	}
	// 图集数量：名称/锚文本自带张数优先（详情页不在提取深度内时只有它，
	// 详情页自有图计数又可能把图片全排除成 0/1）；其次详情页实际计数；
	// 两者都没有（未抓到/自有图为 0）保持未知 -1，前端不显示「图 0」。
	for _, n := range nodeOrder {
		if n.declaredImageCount == 0 {
			n.declaredImageCount = declaredAlbumImageCount(n.Name)
		}
		n.DeclaredImageCount = n.declaredImageCount
		if n.Kind != "album" {
			continue
		}
		if n.declaredImageCount > 0 {
			n.ImageCount = n.declaredImageCount
		} else if n.ImageCount == 0 {
			n.ImageCount = -1
		}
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
	out["rounds"] = rounds
	out["diag"] = diag
	out["diag_rounds"] = diagRounds
	out["diag_samples"] = diagSamples
	out["fetch_strategy"] = strat.label
	log.Printf("标签提取完成: url=%s rounds=%d pages=%d errors=%d tags=%d enqueued=%d visited_skip=%d pagination_skip=%d home_album_skip=%d redirected=%d zero_new_tag_pages=%d same_title_as_home=%d same_content_as_home=%d zero_new_same_title=%d rate_limited=%d exit_rotations=%d bypass_attempts=%d bypass_success=%d bypass_gave_up=%d strategy=%s html_bytes=%d zero_new_html_bytes=%d samples=%v",
		safeURLForLog(u), rounds, pagesFetched, pageErrors, tagTotal,
		diag["enqueued"], diag["visited_skip"], diag["pagination_skip"],
		diag["home_album_skip"], diag["redirected"], diag["zero_new_tag_pages"],
		diag["same_title_as_home_pages"], diag["same_content_as_home_pages"], diag["zero_new_same_title_pages"],
		diag["rate_limited_pages"], diag["exit_rotations"],
		diag["bypass_attempts"], diag["bypass_success"], diag["bypass_gave_up"], strat.label,
		diag["html_bytes"], diag["zero_new_html_bytes"], diagSamples)
	return out
}

// urlPathSegs URL 路径段（小写、去空段），层级判定用
func urlPathSegs(rawURL string) []string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	var segs []string
	for _, seg := range strings.Split(u.Path, "/") {
		if seg != "" {
			segs = append(segs, strings.ToLower(seg))
		}
	}
	return segs
}

// samePagePath 两 URL 路径是否同一页（忽略尾斜杠与分页 query）
func samePagePath(a, b string) bool {
	pa, ea := url.Parse(a)
	pb, eb := url.Parse(b)
	if ea != nil || eb != nil {
		return a == b
	}
	return strings.TrimSuffix(pa.Path, "/") == strings.TrimSuffix(pb.Path, "/")
}

// isThumbImageURL 封面/推荐缩略图 URL（thumb_205x308 等），不计入图集图片数
func isThumbImageURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	for _, seg := range strings.Split(strings.ToLower(u.Path), "/") {
		if strings.HasPrefix(seg, "thumb") {
			return true
		}
	}
	return false
}

// chromeImageHints 站点模板图（导航/Logo/图标等），每页都一样，不计入节点图片数
var chromeImageHints = []string{
	"nav", "logo", "icon", "sprite", "avatar", "favicon",
	"placeholder", "blank", "loading", "spacer", "pixel", "tracking",
}

func isChromeImageURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	base := strings.ToLower(path.Base(u.Path))
	for _, hint := range chromeImageHints {
		if strings.Contains(base, hint) {
			return true
		}
	}
	return false
}

var imgAnchorTokenRe = regexp.MustCompile(`(?is)<a\b([^>]*)>|</a\s*>|<img\b([^>]*)>`)

// countOwnPageImages 数本页自有图片：排除缩略图、模板图，以及包在指向
// 其它页面链接里的推荐/封面图（图集页推荐区、分类页封面都属此类，
// 每页模板相同，计入会让各节点数量全同）。包在原图链接/同页链接里的
// 图片仍算本页图。seen 跨分页去重，返回本次新增数。
func countOwnPageImages(htmlText, pageURL string, seen map[string]bool) int {
	count := 0
	var anchorStack []string
	for _, m := range imgAnchorTokenRe.FindAllStringSubmatch(htmlText, -1) {
		full := strings.ToLower(m[0])
		switch {
		case strings.HasPrefix(full, "</a"):
			if len(anchorStack) > 0 {
				anchorStack = anchorStack[:len(anchorStack)-1]
			}
		case strings.HasPrefix(full, "<a"):
			anchorStack = append(anchorStack, parseAttrs(m[1])["href"])
		default: // <img>
			a := parseAttrs(m[2])
			raw := ""
			for _, attr := range []string{"srcset", "data-srcset"} {
				if a[attr] != "" {
					if u := parseSrcset(a[attr]); u != "" {
						raw = u
						break
					}
				}
			}
			if raw == "" {
				for _, attr := range imgAttrs {
					if attr == "data-thumb" {
						continue
					}
					if a[attr] != "" {
						raw = a[attr]
						break
					}
				}
			}
			raw = strings.TrimSpace(raw)
			if raw == "" || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "blob:") {
				continue
			}
			abs := resolveURL(pageURL, raw)
			if isThumbImageURL(abs) || isChromeImageURL(abs) {
				continue
			}
			if len(anchorStack) > 0 {
				href := strings.TrimSpace(anchorStack[len(anchorStack)-1])
				if href != "" && !strings.HasPrefix(href, "#") &&
					!strings.HasPrefix(strings.ToLower(href), "javascript:") {
					target := resolveURL(pageURL, href)
					if tu, err := url.Parse(target); err == nil &&
						!imageExts[strings.ToLower(filepath.Ext(tu.Path))] &&
						!samePagePath(pageURL, target) {
						continue // 推荐/封面图：链到其它页面，不算本页自有图
					}
				}
			}
			if !seen[abs] {
				seen[abs] = true
				count++
			}
		}
	}
	return count
}

// isHomePageURL 起始页是否站点首页（路径 / 或空）
func isHomePageURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return u.Path == "" || u.Path == "/"
}

// rebuildTagTree 按 URL 路径层级重挂标签树父级，像电脑文件夹 A级→B级→xx图集。
//
// 抓取时首次发现父级不可靠：真实站点首页导航/页脚直链 B 级、图集、文章页，
// 按首次发现挂载整棵树平铺在根下，左侧无层级、图集全挂根导致右侧无图集标签。
// 重挂规则：
//   - 分类/标签节点：挂最长路径前缀祖先（/album/t108/ → /album/）；
//     无路径祖先时挂最深的发现父级（/tag/x 从 /cat/a 发现 → 挂 /cat/a）。
//   - 图集/文章节点：挂发现层级最深的分类（首页推荐+B 级都链到时挂 B 级，
//     台湾分类页发现的图集挂台湾），只被首页链到时挂路径祖先
//     （/album/23861 → /album/），都没有才挂根。
//   - 文章页（/news/51441）是分类页子链接，进树作图集 chip；
//     只有关于/帮助/账号等功能页不进树。起始页本身永不剔除。
//   - kind 按新深度重算：1 级 category、更深 tag、图集 album 不变。
func rebuildTagTree(roots, order []*urlTagNode, discovery map[*urlTagNode][]discoveryParent, topNav map[*urlTagNode]bool, hasNavInfo bool) []*urlTagNode {
	if len(roots) == 0 || len(order) == 0 {
		return roots
	}
	rootSet := map[*urlTagNode]bool{}
	for _, r := range roots {
		rootSet[r] = true
	}
	segsOf := map[*urlTagNode][]string{}
	for _, n := range order {
		segsOf[n] = urlPathSegs(n.URL)
	}
	// 功能页不进树；news 文章是分类子链接，保留（此前 linkPriority==2
	// 把 /news/51441 文章整批排除，Lang 截图美女图片子链接没拉到）。
	functionalSegs := map[string]bool{
		"about": true, "find": true, "help": true, "login": true,
		"register": true, "contact": true, "privacy": true, "terms": true,
		"signin": true, "signup": true, "logout": true, "signout": true,
	}
	excluded := map[*urlTagNode]bool{}
	for _, n := range order {
		if rootSet[n] || len(segsOf[n]) < 2 {
			continue
		}
		for _, seg := range segsOf[n] {
			if functionalSegs[seg] {
				excluded[n] = true
				break
			}
		}
	}
	// Lang 层级：1 级=顶导航（本站首页/美女大全/女神图集/岛国美女/
	// 高清套图/女神情报），下拉分类=2 级，逐级下钻，最后套图叶子。
	// 首页推荐图集（只被首页链到、无分类发现）不挂 1 级、不进树；
	// 被分类页链到的图集挂最深分类作叶子。
	for _, n := range order {
		if !rootSet[n] && n.Kind == "album" && len(discovery[n]) == 0 {
			excluded[n] = true // 只在推荐/共用区出现：不属于任何分类，不进树
		}
	}
	if len(roots) > 0 && isHomePageURL(roots[0].URL) {
		for _, n := range order {
			if rootSet[n] || n.Kind != "album" {
				continue
			}
			onlyRoot := true
			for _, p := range discovery[n] {
				if !rootSet[p.node] {
					// 被任一非首页页面链到（分类页/图集推荐）就保留：
					// 已记录的图集不能因父级 kind 判定被整批剔除，
					// 挂载时再选最深的非图集分类作父级。
					onlyRoot = false
					break
				}
			}
			if onlyRoot {
				excluded[n] = true
			}
		}
	}
	isPrefix := func(a, b []string) bool {
		if len(a) >= len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}
	// 路径祖先：非图集、未剔除、路径为真前缀的最长者（根路径为空段也算，深度 0）
	pathAncestor := func(n *urlTagNode) *urlTagNode {
		var best *urlTagNode
		for _, cand := range order {
			if cand == n || excluded[cand] || cand.Kind == "album" {
				continue
			}
			if !isPrefix(segsOf[cand], segsOf[n]) {
				continue
			}
			if best == nil || len(segsOf[cand]) > len(segsOf[best]) {
				best = cand
			}
		}
		return best
	}
	// 发现父级候选：非图集、未剔除；排序先比与本节点路径的共同前缀
	//（/album/taiwan/ 与 /album/9001 同属 album 段），再比发现层级
	//（深层分类页发现的图集挂该分类，不被首页推荐抢走），最后路径深度。
	sharedPrefix := func(a, b []string) int {
		n := 0
		for n < len(a) && n < len(b) && a[n] == b[n] {
			n++
		}
		return n
	}
	discoveryCandidates := func(n *urlTagNode) []discoveryParent {
		var cands []discoveryParent
		for _, p := range discovery[n] {
			if p.node != n && !excluded[p.node] && p.node.Kind != "album" {
				cands = append(cands, p)
			}
		}
		sort.SliceStable(cands, func(i, j int) bool {
			// 最深发现分类优先（Lang：逐级记录往下提，图集挂发现它的
			// 最深分类）。旧排序共同路径前缀优先：台湾在 /girl/t165/
			// 下、图集 /album/11983 与 /album/ 前缀相同，图集被浅层
			// /album/ 抢走，台湾下 0 图集（样本链接全 visited 的形态）。
			if cands[i].level != cands[j].level {
				return cands[i].level > cands[j].level
			}
			si := sharedPrefix(segsOf[cands[i].node], segsOf[n])
			sj := sharedPrefix(segsOf[cands[j].node], segsOf[n])
			if si != sj {
				return si > sj
			}
			return len(segsOf[cands[i].node]) > len(segsOf[cands[j].node])
		})
		return cands
	}
	parent := map[*urlTagNode]*urlTagNode{}
	for _, n := range order {
		if rootSet[n] || excluded[n] {
			continue
		}
		anc := pathAncestor(n)
		cands := discoveryCandidates(n)
		var chosen *urlTagNode
		if n.Kind == "album" {
			// 图集/文章：发现层级最深的分类优先（台湾页发现挂台湾），
			// 没有非根发现分类时挂路径祖先（只被首页链到的图集挂 A 级）
			// 主列表图集保留：同一图集出现在多个分类主列表也挂分类
			// （旧 4+ 共用兜底把主列表整批挂 /album/，各地域右侧全 0；
			// 推荐区图集已在发现记录时按 chrome 过滤，不靠这里猜）。
			for _, c := range cands {
				if !rootSet[c.node] {
					chosen = c.node
					break
				}
			}
			if chosen == nil {
				chosen = anc
			}
		} else if isHomePageURL(roots[0].URL) && func() bool {
			// Lang 层级：顶导航行才是 1 级，下拉分类是 2 级。
			// 识别到导航结构时只有顶行链接算 1 级（下拉链接同在
			// 首页 HTML 里，旧规则把它们全平铺成 1 级）；无导航
			// 结构（裸链接页）回退「首页链到的分类是 1 级」。
			if hasNavInfo {
				return topNav[n]
			}
			for _, p := range discovery[n] {
				if rootSet[p.node] {
					return true
				}
			}
			return false
		}() {
			chosen = roots[0]
		} else if anc != nil && !rootSet[anc] {
			chosen = anc // 分类/标签：路径层级优先于发现关系
		} else {
			for _, c := range cands {
				if !rootSet[c.node] {
					chosen = c.node
					break
				}
			}
			if chosen == nil {
				chosen = anc
			}
		}
		if chosen == nil {
			chosen = roots[0]
		}
		parent[n] = chosen
	}
	// 防环：沿父链上溯，成环的节点改挂根
	for _, n := range order {
		if rootSet[n] || excluded[n] {
			continue
		}
		seen := map[*urlTagNode]bool{n: true}
		for p := parent[n]; p != nil && !rootSet[p]; p = parent[p] {
			if seen[p] {
				parent[n] = roots[0]
				break
			}
			seen[p] = true
		}
	}
	for _, n := range order {
		n.Children = []*urlTagNode{}
	}
	for _, n := range order { // 创建顺序挂载，子节点顺序稳定
		if rootSet[n] || excluded[n] {
			continue
		}
		p := parent[n]
		p.Children = append(p.Children, n)
	}
	// 图集多父级挂载：同一图集同时出现在多个同层分类列表里
	// （台湾 /girl/taiwan/ 与高清套图 /album/hd/ 同层链同一批图集，
	// 首页导航直链台湾使台湾页与 /album/ 同层抓取），单父级按
	// 共同前缀排序必有一边下 0 图集（线上台湾下 0、图集全挂高清）。
	// 同层最深发现分类（路径深度>=2）各挂一份克隆，点哪级右边
	// 都显示其图集带数量；采集清单前端按 URL 去重，不重复采。
	for _, n := range order {
		if rootSet[n] || excluded[n] || n.Kind != "album" {
			continue
		}
		cands := discoveryCandidates(n)
		maxLevel := -1
		for _, c := range cands {
			if !rootSet[c.node] && c.level > maxLevel {
				maxLevel = c.level
			}
		}
		if maxLevel < 0 {
			continue
		}
		for _, c := range cands {
			if rootSet[c.node] || c.level != maxLevel || c.node == parent[n] ||
				len(segsOf[c.node]) < 2 {
				continue
			}
			clone := *n
			clone.Children = []*urlTagNode{}
			if clone.declaredImageCount > 0 {
				clone.ImageCount = clone.declaredImageCount
				clone.DeclaredImageCount = clone.declaredImageCount
			}
			c.node.Children = append(c.node.Children, &clone)
		}
	}
	// kind 按新深度重算（图集不变，根保持原 kind）
	var fixKind func(n *urlTagNode, depth int)
	fixKind = func(n *urlTagNode, depth int) {
		if depth == 1 && n.Kind != "album" {
			n.Kind = "category"
		} else if depth >= 2 && n.Kind != "album" {
			n.Kind = "tag"
		}
		for _, c := range n.Children {
			fixKind(c, depth+1)
		}
	}
	for _, r := range roots {
		fixKind(r, 0)
	}
	return roots
}

// probeURLTagsFn 可替换的抓取入口（测试注入，避免真实网络）
var probeURLTagsFn = probeURLTagsDepth

// handleURLTags POST /api/url-tags {urls:[...], depth:-2|-1|0, crawl_all:bool}
// 开启代理（proxy=__config__）提取走设置里的代理（cfg.Proxy，Lang 的
// 香港代理）；未开启默认优先直连，限流/回首页时自动切设置代理。
// 不是其他代理：前端传的其他 proxy 值一律忽略，不接受任意代理出口。
// depth 按采集模式：-1/旧 crawl_all/旧 1~3=当前页面+子链不限深度，0=当前页面；
// -2=选中页面：提取按子链不限深度建树供勾选（采集时只采勾选节点）。
// 未传 depth 且无 crawl_all 的旧前端保持只抓当前页。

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
	depth := depthCurrent
	if boolOf(body["crawl_all"]) || boolOf(body["selected_only"]) {
		depth = depthSublink
	} else if rawDepth, ok := body["depth"]; ok {
		depth = normalizeDepth(rawDepth, true)
		if depth == depthSelected {
			depth = depthSublink // 选中页面提取标签：不限深度建树供勾选
		}
	}
	proxyStr := "" // 未开启代理：优先直连；限流时 probe 内自动切 cfg.Proxy
	if str(body["proxy"]) == "__config__" {
		// 开启代理：提取起始出口就是设置代理；再被限流时 probe 内切回直连
		cfgMu.RLock()
		proxyStr = cfg.Proxy
		cfgMu.RUnlock()
	}
	if boolOf(body["async"]) {
		// 异步提取：立即返回 job_id，前端轮询 /api/url-tags/status 看进度。
		// 子链不限深度递归提取可能远超反向代理超时，同步长请求会被代理 504 掐断，
		// 超时返回已提取部分的逻辑根本没机会生效——异步后单次请求都是短请求。
		job := startURLTagsJob(proxyStr, urls, depth)
		sendJSON(w, map[string]any{"ok": true, "job_id": job.id, "status": "running"}, 200)
		return
	}
	results := runURLTags(proxyStr, urls, depth, nil, nil)
	sendJSON(w, map[string]any{
		"ok": true, "results": results, "truncated_urls": false, // 网址数不限, 字段保留兼容旧前端
	}, 200)
}

// runURLTags 串行逐个提取多个网址（不并发整批，防风控回首页）；
// progress 非空时回报全部网址合计已采页数/标签数。
func runURLTags(proxyStr string, urls []string, depth int, progress func(round, pagesFetched, tagTotal, percent int, currentURL string), gate *urlTagsPauseGate) []map[string]any {
	results := make([]map[string]any, len(urls))
	var progMu sync.Mutex
	lastPages := make([]int, len(urls))
	lastTags := make([]int, len(urls))
	lastEnqueued := make([]int, len(urls))
	totalPages, totalTags, totalEnqueued, maxRound := 0, 0, 0, 0
	report := func(i, round, pages, tags, enqueued int, current string) {
		if progress == nil {
			return
		}
		progMu.Lock()
		totalPages += pages - lastPages[i]
		totalTags += tags - lastTags[i]
		totalEnqueued += enqueued - lastEnqueued[i]
		lastPages[i], lastTags[i], lastEnqueued[i] = pages, tags, enqueued
		p, t := totalPages, totalTags
		// 百分比按已知总量算：已采页/已记录待采网址；提取中封顶 99，完成才 100
		denom := totalEnqueued
		if denom < p {
			denom = p
		}
		percent := 0
		if denom > 0 {
			percent = p * 100 / denom
		}
		if percent > 99 {
			percent = 99
		}
		if round > maxRound {
			maxRound = round
		}
		r := maxRound
		progMu.Unlock()
		progress(r, p, t, percent, current)
	}
	for i := range urls {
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
				results[i] = probeURLTagsDepthProgressGate(proxyStr, u, depth, func(rd, p, t, e int, cur string) { report(i, rd, p, t, e, cur) }, gate)
			} else {
				results[i] = probeURLTagsFn(proxyStr, u, depth)
			}
			if progress != nil {
				pages, _ := results[i]["pages_fetched"].(int)
				tags, _ := results[i]["tag_total"].(int)
				rounds, _ := results[i]["rounds"].(int)
				enqueued := pages
				if diag, ok := results[i]["diag"].(map[string]int); ok && diag["enqueued"] > enqueued {
					enqueued = diag["enqueued"]
				}
				report(i, rounds, pages, tags, enqueued, "")
			}
		}()
	}
	return results
}

// probeURLTagsFnIsDefault 判断抓取入口是否仍为默认实现（测试注入时走注入函数）
func probeURLTagsFnIsDefault() bool {
	return fmt.Sprintf("%p", probeURLTagsFn) == fmt.Sprintf("%p", probeURLTagsDepth)
}

// ---- 异步提取任务：job 注册表，完成后保留结果供轮询取走，过期清理 ----

// urlTagsPauseGate 提取暂停闸：暂停时抓取在下一页前阻塞，继续时广播唤醒。
type urlTagsPauseGate struct {
	mu      sync.Mutex
	paused  bool
	changed chan struct{}
}

func newURLTagsPauseGate() *urlTagsPauseGate {
	return &urlTagsPauseGate{changed: make(chan struct{})}
}

func (g *urlTagsPauseGate) setPaused(paused bool) {
	g.mu.Lock()
	if g.paused != paused {
		g.paused = paused
		close(g.changed)
		g.changed = make(chan struct{})
	}
	g.mu.Unlock()
}

func (g *urlTagsPauseGate) isPaused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused
}

// wait 暂停中阻塞到继续；ctx 结束返回 false。
func (g *urlTagsPauseGate) wait(ctx context.Context) bool {
	for {
		g.mu.Lock()
		if !g.paused {
			g.mu.Unlock()
			return true
		}
		ch := g.changed
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

type urlTagsJob struct {
	id           string
	mu           sync.Mutex
	done         bool
	gate         *urlTagsPauseGate
	pagesFetched int
	tagTotal     int
	round        int
	percent      int
	currentURL   string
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
	job := &urlTagsJob{id: randomIDGen() + randomIDGen(), createdAt: time.Now(), gate: newURLTagsPauseGate()}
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
		results := runURLTags(proxyStr, urls, depth, func(round, pages, tags, percent int, current string) {
			job.mu.Lock()
			job.round, job.pagesFetched, job.tagTotal, job.percent = round, pages, tags, percent
			if current != "" {
				job.currentURL = current
			}
			job.mu.Unlock()
		}, job.gate)
		job.mu.Lock()
		job.results = results
		job.percent = 100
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
		"ok": true, "job_id": job.id, "paused": job.gate.isPaused(),
		"pages_fetched": job.pagesFetched, "tag_total": job.tagTotal, "round": job.round, "percent": job.percent, "current_url": job.currentURL,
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

// handleURLTagsPause POST /api/url-tags/pause {job_id, paused:bool}
// 暂停/继续提取：暂停后正在抓的一页抓完，下一页前停住；继续从原地接着提。
func handleURLTagsPause(w http.ResponseWriter, body map[string]any) {
	id := str(body["job_id"])
	urlTagsJobsMu.Lock()
	job := urlTagsJobs[id]
	urlTagsJobsMu.Unlock()
	if job == nil {
		sendJSON(w, map[string]any{"error": "提取任务不存在或已过期，请重新提取"}, 404)
		return
	}
	job.mu.Lock()
	done := job.done
	job.mu.Unlock()
	if done {
		sendJSON(w, map[string]any{"ok": true, "job_id": job.id, "status": "done", "paused": false}, 200)
		return
	}
	paused := boolOf(body["paused"])
	job.gate.setPaused(paused)
	sendJSON(w, map[string]any{"ok": true, "job_id": job.id, "status": "running", "paused": paused}, 200)
}
