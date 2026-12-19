package main

// 网址一级标签：只抓当前页，提取同站子链接（链接文字作标签名），供前端勾选后添加任务。
// 未选中的标签不进任务 urls，采集时不访问。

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

const (
	urlTagsMaxURLs = maxTaskURLs // 与任务网址上限一致(1100), 超过才截断并提示
	urlTagsMaxTags = 1000        // 每页最多返回一级标签数(超过返回总数+截断标记, 不静默丢失信息)
	urlTagsWorkers = 8           // 提取标签并发工人数(实际抓取再受全局信号量限制)
)

var (
	anchorRe   = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a\s*>`)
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

// extractURLTags 从当前页 HTML 提取一级标签：同站子链接、去重合并、过滤导航。
// 返回标签列表(上限1000)、有效标签总数、是否因超过上限被截断。
func extractURLTags(htmlText, pageURL string) ([]urlTag, int, bool) {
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
		if i, ok := indexByURL[clean]; ok {
			tags[i].Count++
			continue
		}
		if seenValid[clean] {
			continue // 超上限未收录的重复链接不重复计数
		}
		name := normalizeTagName(stripTagRe.ReplaceAllString(m[2], ""))
		if name == "" {
			name = normalizeTagName(attrs["title"])
		}
		if name == "" {
			name = normalizeTagName(attrs["aria-label"])
		}
		if name == "" {
			name = tagNameFromPath(u)
		}
		if name == "" || isNavTagName(name) {
			continue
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
	// 同名不同 URL：名字后加路径区分，避免勾选时分不清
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
	return tags, total, truncated
}

// probeURLTags 只抓当前页：数图片 + 提取一级标签，不下载图片、不跟随子链接。
// 走现有 fetch 通道（SSRF 校验、代理、重定向逐跳校验都不绕过）。
func probeURLTags(proxyStr, rawURL string) map[string]any {
	out := map[string]any{
		"url": rawURL, "final_url": "", "image_count": 0,
		"tags": []urlTag{}, "tag_total": 0, "truncated": false, "error": "",
	}
	u := strings.TrimSpace(rawURL)
	if parsed, err := url.Parse(u); err != nil || parsed.Scheme == "" {
		u = "https://" + u
	} else if parsed.Scheme != "http" && parsed.Scheme != "https" {
		out["error"] = "网址只支持 http/https"
		return out
	}
	release, semErr := globalFetchSem.acquire(context.Background())
	if semErr != nil {
		out["error"] = semErr.Error()
		return out
	}
	data, ctype, finalURL, err := fetch(proxyStr, u, "", 20*time.Second, 0)
	release()
	if finalURL == "" {
		finalURL = u
	}
	out["final_url"] = finalURL
	if err != nil {
		out["error"] = err.Error()
		return out
	}
	if strings.HasPrefix(ctype, "image/") {
		out["image_count"] = 1
		return out
	}
	trimmed := strings.TrimSpace(string(data))
	if strings.Contains(ctype, "json") || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var payload any
		if json.Unmarshal(data, &payload) == nil {
			urls, _ := extractJSONImages(payload)
			out["image_count"] = len(urls)
			return out
		}
	}
	htmlText := decodeHTML(data, ctype)
	imgs, _ := parsePageImages(htmlText)
	seen := map[string]bool{}
	count := 0
	for _, raw := range imgs {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "blob:") {
			continue
		}
		abs := resolveURL(finalURL, raw)
		if !seen[abs] {
			seen[abs] = true
			count++
		}
	}
	out["image_count"] = count
	tags, tagTotal, truncated := extractURLTags(htmlText, finalURL)
	if tags == nil {
		tags = []urlTag{}
	}
	out["tags"] = tags
	out["tag_total"] = tagTotal
	out["truncated"] = truncated
	return out
}

// probeURLTagsFn 可替换的抓取入口（测试注入，避免真实网络）
var probeURLTagsFn = probeURLTags

// handleURLTags POST /api/url-tags {urls:[...], proxy:"__config__"|""}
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
	truncatedURLs := false
	if len(urls) > urlTagsMaxURLs {
		urls = urls[:urlTagsMaxURLs]
		truncatedURLs = true
	}
	proxyStr := str(body["proxy"])
	if proxyStr == "__config__" {
		cfgMu.RLock()
		proxyStr = cfg.Proxy
		cfgMu.RUnlock()
	}
	results := make([]map[string]any, len(urls))
	workers := urlTagsWorkers
	if len(urls) < workers {
		workers = len(urls)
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
					results[i] = probeURLTagsFn(proxyStr, u) // 单个超时/失败只记该条 error
				}()
			}
		}()
	}
	for i := range urls {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	sendJSON(w, map[string]any{
		"ok": true, "results": results, "truncated_urls": truncatedURLs,
	}, 200)
}
