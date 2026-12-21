// Alicloud采集工具 — Go 纯标准库实现
package main

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	htmlpkg "html"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

var imageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".bmp": true, ".svg": true, ".avif": true, ".ico": true, ".tiff": true, ".tif": true}

var contentTypeExt = map[string]string{
	"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
	"image/webp": ".webp", "image/bmp": ".bmp", "image/svg+xml": ".svg",
	"image/avif": ".avif", "image/x-icon": ".ico",
	"image/vnd.microsoft.icon": ".ico", "image/tiff": ".tiff",
}

type Category struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	Q          string `json:"q"`
	Categories string `json:"categories"`
	Query      string `json:"query"`
	Sorting    string `json:"sorting,omitempty"`
	Custom     bool   `json:"custom,omitempty"`
}

var categories = []Category{
	{"beauty", "美女", "woman", "001", "woman portrait", "", false},
	{"handsome", "帅哥", "man", "001", "man portrait", "", false},
	{"cosplay", "cosplay", "cosplay", "011", "cosplay portrait", "", false},
	{"hanfu", "汉服", "hanfu", "001", "hanfu traditional chinese clothing portrait", "", false},
	{"qipao", "旗袍", "qipao cheongsam", "001", "qipao cheongsam portrait", "", false},
	{"swimwear", "泳装", "swimsuit", "001", "swimsuit beach portrait", "", false},
	{"japanese-portrait", "日系写真", "japanese girl portrait", "001", "japanese portrait photography", "", false},
	{"korean-portrait", "韩系写真", "korean girl portrait", "001", "korean portrait photography", "", false},
	{"celebrity", "明星", "celebrity", "001", "celebrity portrait", "", false},
	{"model", "模特", "fashion model", "001", "fashion model portrait", "", false},
	{"jk-uniform", "JK制服", "jk uniform", "011", "school uniform portrait", "", false},
	{"wedding-dress", "婚纱", "wedding dress", "001", "bride wedding dress portrait", "", false},
	{"street-photography", "街拍", "street photography", "101", "street style photography", "", false},
	{"fitness", "健身", "fitness", "001", "fitness workout portrait", "", false},
	{"phone-wallpaper", "手机壁纸", "phone wallpaper", "111", "vertical phone wallpaper", "", false},
	{"pc-wallpaper", "电脑壁纸", "desktop wallpaper", "111", "desktop wallpaper landscape", "", false},
	{"top", "精选壁纸", "", "111", "landscape wallpaper", "toplist", false},
	{"scenery", "风景", "landscape nature", "100", "landscape mountains nature", "", false},
	{"sunset", "日落", "sunset", "100", "sunset sky landscape", "", false},
	{"starry-sky", "星空", "starry sky", "100", "starry sky milky way", "", false},
	{"night", "夜景", "night scenery", "100", "night city lights landscape", "", false},
	{"sakura", "樱花", "sakura cherry blossom", "100", "cherry blossom sakura", "", false},
	{"beach", "海滩", "beach", "100", "beach ocean shore", "", false},
	{"mountains", "山川", "mountains", "100", "mountain landscape", "", false},
	{"lake", "湖泊", "lake", "100", "lake reflection landscape", "", false},
	{"forest", "森林", "forest", "100", "forest trees", "", false},
	{"ocean", "海洋", "ocean sea", "100", "ocean waves sea", "", false},
	{"snow", "雪景", "snow winter", "100", "snow winter landscape", "", false},
	{"autumn-leaves", "秋叶", "autumn leaves", "100", "autumn leaves forest", "", false},
	{"aurora", "极光", "aurora", "100", "aurora northern lights", "", false},
	{"desert", "沙漠", "desert", "100", "desert dunes", "", false},
	{"rain", "雨景", "rain", "100", "rain city street", "", false},
	{"city", "城市", "city", "100", "city skyline night", "", false},
	{"architecture", "建筑", "architecture", "100", "architecture building", "", false},
	{"streetscape", "街景", "city street", "100", "city street view", "", false},
	{"countryside", "乡村", "countryside village", "100", "countryside village field", "", false},
	{"space", "太空", "space", "100", "nebula galaxy space", "", false},
	{"anime", "动漫", "anime", "010", "anime illustration", "", false},
	{"ink-painting", "水墨", "chinese ink painting", "110", "chinese ink wash painting", "", false},
	{"oil-painting", "油画", "oil painting", "110", "oil painting art", "", false},
	{"illustration", "插画", "illustration", "110", "digital illustration art", "", false},
	{"pixel-art", "像素艺术", "pixel art", "110", "pixel art", "", false},
	{"sci-fi", "科幻", "sci-fi", "110", "science fiction art", "", false},
	{"retro", "复古", "retro vintage", "110", "retro vintage style", "", false},
	{"minimal", "极简", "minimalism", "100", "minimal", "", false},
	{"render-3d", "3D渲染", "3d render", "110", "3d render art", "", false},
}

// Config 与旧 Python 版 config.json 格式兼容（未知字段保留在 Extra）
type Config struct {
	SaveDir          string                     `json:"save_dir"`
	SubdirByCategory bool                       `json:"subdir_by_category"`
	Concurrency      int                        `json:"concurrency"`
	Dedupe           bool                       `json:"dedupe"`
	CustomCategories []map[string]any           `json:"custom_categories"`
	HiddenCategories []string                   `json:"hidden_categories"`
	UIPrefs          map[string]any             `json:"ui_prefs"`
	Schedule         map[string]any             `json:"schedule"`
	SiteName         string                     `json:"site_name"`
	Proxy            string                     `json:"proxy"`
	UIUsername       string                     `json:"ui_username"`
	UIPassword       string                     `json:"ui_password"`
	OpenList         map[string]any             `json:"openlist"`
	Filter           map[string]any             `json:"filter"`
	Telegram         map[string]any             `json:"telegram"`
	LastCrawl        map[string]any             `json:"last_crawl,omitempty"`
	Extra            map[string]json.RawMessage `json:"-"`
}

var (
	configPath string
	cfgMu      sync.RWMutex
	// 默认配置兜底：main 启动时 loadConfig 覆盖；测试/子集运行未初始化时不 nil 崩
	cfg = loadDefaultsFull()
)

func defaultSaveDir() string {
	if v := os.Getenv("IMAGE_SCRAPER_SAVE_DIR"); v != "" {
		return v
	}
	exe, _ := os.Executable()
	return filepath.Join(filepath.Dir(exe), "images")
}

func loadDefaultsFull() *Config {
	return &Config{
		SaveDir: defaultSaveDir(), SubdirByCategory: true, Concurrency: 8,
		Dedupe: true, CustomCategories: []map[string]any{},
		HiddenCategories: []string{}, UIPrefs: map[string]any{},
		Schedule: map[string]any{"freq": "", "time": "08:00", "weekday": 0, "body": nil, "last_run": ""},
		SiteName: "Alicloud采集工具", UIUsername: "admin",
		OpenList: map[string]any{"enabled": true, "url": "", "username": "", "password": "", "remote_dir": "/images", "auto_upload": false, "delete_after_upload": false, "upload_delay_min": 0},
		Telegram: map[string]any{"enabled": false, "bot_token": "", "chat_id": "", "allowed_user_ids": ""},
		Filter:   defaultFilterMap(),
		Extra:    map[string]json.RawMessage{},
	}
}

func loadConfig() *Config {
	c := loadDefaultsFull()
	data, err := os.ReadFile(configPath)
	if err != nil {
		return c
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		backup := configPath + ".corrupt-" + time.Now().Format("20060102-150405")
		if werr := os.WriteFile(backup, data, 0o600); werr == nil {
			log.Printf("警告：config.json 解析失败 (%v)，损坏文件已备份到 %s，本次使用默认配置，请检查后恢复", err, backup)
		} else {
			log.Printf("警告：config.json 解析失败 (%v) 且备份失败 (%v)，本次使用默认配置", err, werr)
		}
		return c
	}
	// 先解已知字段，再保留未知字段
	if err := json.Unmarshal(data, c); err != nil {
		backup := configPath + ".corrupt-" + time.Now().Format("20060102-150405")
		if werr := os.WriteFile(backup, data, 0o600); werr == nil {
			log.Printf("警告：config.json 字段解析失败 (%v)，损坏文件已备份到 %s，本次使用默认配置，请检查后恢复", err, backup)
		} else {
			log.Printf("警告：config.json 字段解析失败 (%v) 且备份失败 (%v)，本次使用默认配置", err, werr)
		}
		return loadDefaultsFull()
	}
	known := map[string]bool{"save_dir": true, "subdir_by_category": true, "concurrency": true, "dedupe": true, "custom_categories": true, "hidden_categories": true, "ui_prefs": true, "schedule": true, "site_name": true, "ui_username": true, "ui_password": true, "openlist": true, "telegram": true, "last_crawl": true, "proxy": true, "filter": true}
	for k, v := range raw {
		if !known[k] {
			c.Extra[k] = v
		}
	}
	// 嵌套 dict 为 null 时先初始化，避免后续赋值 panic
	if c.OpenList == nil {
		c.OpenList = map[string]any{}
	}
	if c.Telegram == nil {
		c.Telegram = map[string]any{}
	}
	if c.Filter == nil {
		c.Filter = map[string]any{}
	}
	if c.Schedule == nil {
		c.Schedule = map[string]any{}
	}
	if c.LastCrawl == nil {
		c.LastCrawl = map[string]any{}
	}
	if c.Extra == nil {
		c.Extra = map[string]json.RawMessage{}
	}
	// 嵌套 dict 与默认值合并（同 Python 版）
	def := loadDefaultsOnly()
	mergeMap(c.OpenList, def.OpenList)
	mergeMap(c.Telegram, def.Telegram)
	mergeMap(c.Filter, def.Filter)
	mergeMap(c.Schedule, def.Schedule)
	if c.UIPrefs == nil {
		c.UIPrefs = map[string]any{}
	}
	if c.CustomCategories == nil {
		c.CustomCategories = []map[string]any{}
	}
	if c.HiddenCategories == nil {
		c.HiddenCategories = []string{}
	}
	return c
}

func loadDefaultsOnly() *Config {
	return &Config{
		OpenList: map[string]any{"enabled": true, "url": "", "username": "", "password": "", "remote_dir": "/images", "auto_upload": false, "delete_after_upload": false, "upload_delay_min": 0},
		Telegram: map[string]any{"enabled": false, "bot_token": "", "chat_id": "", "allowed_user_ids": ""},
		Filter:   defaultFilterMap(),
		Schedule: map[string]any{"freq": "", "time": "08:00", "weekday": 0, "body": nil, "last_run": ""},
	}
}

func mergeMap(dst, def map[string]any) {
	if dst == nil {
		return
	}
	for k, v := range def {
		if _, ok := dst[k]; !ok {
			dst[k] = v
		}
	}
}

func (c *Config) MarshalJSON() ([]byte, error) {
	type Alias Config
	b, err := json.Marshal((*Alias)(c))
	if err != nil {
		return nil, err
	}
	if len(c.Extra) == 0 {
		return b, nil
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	for k, v := range c.Extra {
		m[k] = v
	}
	return json.Marshal(m)
}

var saveConfigMu sync.Mutex

// saveConfig 原子写：临时文件 + rename，并发保存串行化，写一半被杀不损坏原配置
func saveConfig() {
	saveConfigMu.Lock()
	defer saveConfigMu.Unlock()
	cfgMu.RLock()
	data, err := json.MarshalIndent(cfg, "", "  ")
	cfgMu.RUnlock()
	if err != nil {
		log.Printf("警告：配置序列化失败，未保存: %v", err)
		return
	}
	dir := filepath.Dir(configPath)
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("警告：配置目录创建失败，未保存: %v", err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		log.Printf("警告：配置临时文件创建失败，未保存: %v", err)
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		log.Printf("警告：配置写入失败，未保存: %v", err)
		return
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Close(); err != nil {
		log.Printf("警告：配置写入失败，未保存: %v", err)
		return
	}
	if err := os.Rename(tmpName, configPath); err != nil {
		log.Printf("警告：配置保存失败: %v", err)
		return
	}
	_ = os.Chmod(configPath, 0o600)
}

func allCategories() []Category {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	hidden := map[string]bool{}
	for _, h := range cfg.HiddenCategories {
		hidden[h] = true
	}
	var out []Category
	for _, c := range categories {
		if !hidden[c.Key] {
			out = append(out, c)
		}
	}
	for _, c := range cfg.CustomCategories {
		key, _ := c["key"].(string)
		name, _ := c["name"].(string)
		if key == "" || name == "" {
			continue
		}
		q, _ := c["q"].(string)
		if q == "" {
			q = name
		}
		out = append(out, Category{Key: key, Name: name, Q: q, Categories: "111", Query: q, Custom: true})
	}
	return out
}

func siteName() string {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	if cfg.SiteName != "" {
		return cfg.SiteName
	}
	return "Alicloud采集工具"
}

// ---------------------------------------------------------------- 通用下载

// 响应大小上限：页面/API 32MB，图片默认 64MB（downloadOne 按 MaxSizeKB 传更小上限）
const (
	pageMaxBytes  = 32 << 20
	imageMaxBytes = 64 << 20
)

var errTooLarge = errors.New("响应超过大小上限")

// ---- SSRF 防护：爬取目标只允许公网地址 ----
// 直连时 Dial 层解析并校验全部 IP 后直连 IP（防 DNS rebinding TOCTOU）；
// 走代理时 DNS 在代理端，只能校验字面 IP 与 localhost 类域名。
var blockedCIDRs []*net.IPNet

func init() {
	for _, cidr := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
		"192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::1/128", "64:ff9b::/96", "100::/64", "2001:db8::/32",
		"fc00::/7", "fe80::/10", "ff00::/8",
	} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			blockedCIDRs = append(blockedCIDRs, n)
		}
	}
}

func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	for _, n := range blockedCIDRs {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

func isLocalHostname(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal")
}

// validateFetchURL scheme 只允许 http/https；字面 IP/localhost 必须公网；
// 直连（无代理）时再做 DNS 解析校验（Dial 层还会复检，防 rebinding）
func validateFetchURL(proxyStr, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("只支持 http/https 地址：%s", rawURL)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("地址缺少主机：%s", rawURL)
	}
	if isLocalHostname(host) {
		return fmt.Errorf("禁止访问内网地址：%s", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return fmt.Errorf("禁止访问内网地址：%s", host)
		}
		return nil
	}
	if proxyStr == "" {
		ips, err := net.DefaultResolver.LookupIP(context.Background(), "ip", host)
		if err != nil {
			return err
		}
		for _, ip := range ips {
			if !isPublicIP(ip) {
				return fmt.Errorf("禁止访问内网地址：%s 解析到 %s", host, ip)
			}
		}
	}
	return nil
}

// safeDialContext 直连拨号：解析后只连公网 IP
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if isLocalHostname(host) {
		return nil, fmt.Errorf("禁止访问内网地址：%s", host)
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return nil, fmt.Errorf("禁止访问内网地址：%s", host)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ip := range ips {
		if !isPublicIP(ip) {
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("禁止访问内网地址：%s 无公网解析结果", host)
}

// Transport 按 proxy 缓存复用，避免每请求新建连接池
var transportCacheMu sync.Mutex
var transportCache = map[string]*http.Transport{}

func transportForProxy(proxyStr string) (*http.Transport, error) {
	transportCacheMu.Lock()
	defer transportCacheMu.Unlock()
	if tr, ok := transportCache[proxyStr]; ok {
		return tr, nil
	}
	tr := &http.Transport{
		MaxIdleConns: 128, MaxIdleConnsPerHost: 16,
		IdleConnTimeout: 90 * time.Second,
	}
	if proxyStr == "" {
		tr.DialContext = safeDialContext
	}
	if proxyStr != "" {
		pu, err := url.Parse(proxyStr)
		if err != nil || pu.Host == "" || (pu.Scheme != "http" && pu.Scheme != "https" && pu.Scheme != "socks5" && pu.Scheme != "socks5h") {
			return nil, fmt.Errorf("代理地址无效 %q（需 http/https/socks5://主机:端口）", proxyStr)
		}
		tr.Proxy = http.ProxyURL(pu)
	}
	transportCache[proxyStr] = tr
	return tr, nil
}

// httpStatusError 带状态码的 HTTP 错误，供重试策略区分永久/封禁/服务端错误
type httpStatusError struct{ Code int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// fetch 按任务代理抓取，maxBytes<=0 时用页面上限；超限返回 errTooLarge
func fetch(proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
	return fetchCtx(context.Background(), proxyStr, rawURL, referer, timeout, maxBytes)
}

// Cookie Jar 按 proxy 缓存复用：真实站首页常下发会话 Cookie
// （Cloudflare/站点 session），此前抓取无 Jar，子页请求不带 Cookie，
// 站点只回导航空壳，提取子页全是无新标签（线上 220 标签、
// zero_new_tag_pages=218）。像浏览器一样同会话逐级点进去，
// 首页种下的 Cookie 必须带到分类页/图集页。
var jarCacheMu sync.Mutex
var jarCache = map[string]http.CookieJar{}

func jarForProxy(proxyStr string) http.CookieJar {
	jarCacheMu.Lock()
	defer jarCacheMu.Unlock()
	if jar, ok := jarCache[proxyStr]; ok {
		return jar
	}
	jar, _ := cookiejar.New(nil)
	jarCache[proxyStr] = jar
	return jar
}

// fetchVariant 请求指纹变体：子页被站点回首页内容（软封/风控）时
// 换一种请求方式重试。线上实测 same_content_as_home=208：代理出口
// 抓任何子路径都回首页逐字内容，换直连/UA/指纹头逐个试。
type fetchVariant int

const (
	fetchNormal   fetchVariant = iota // 桌面 Chrome 全套头
	fetchMobileUA                     // 手机 Chrome UA + 对应 Client-Hints
	fetchPlainUA                      // Firefox UA，不带 Sec-CH/Sec-Fetch 指纹头
)

const mobileUserAgent = "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"
const plainUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:133.0) Gecko/20100101 Firefox/133.0"

// fetchCtx 同 fetch，但 ctx 取消时立即中断正在进行的请求（任务取消用）
func fetchCtx(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
	return fetchCtxVariant(ctx, proxyStr, rawURL, referer, timeout, maxBytes, fetchNormal)
}

func fetchCtxVariant(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, variant fetchVariant) ([]byte, string, string, error) {
	return fetchCtxInternal(ctx, proxyStr, rawURL, referer, timeout, maxBytes, false, variant)
}

// fetchCtxInternal skipValidate 仅供本地 httptest 夹具（127.0.0.1 会被
// SSRF 校验拦下）；生产路径恒为 false，校验不绕过。
func fetchCtxInternal(ctx context.Context, proxyStr, rawURL, referer string, timeout time.Duration, maxBytes int64, skipValidate bool, variant fetchVariant) ([]byte, string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxBytes <= 0 {
		maxBytes = pageMaxBytes
	}
	if !skipValidate {
		if err := validateFetchURL(proxyStr, rawURL); err != nil {
			return nil, "", "", err
		}
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, "", "", err
	}
	ua := userAgent
	switch variant {
	case fetchMobileUA:
		ua = mobileUserAgent
	case fetchPlainUA:
		ua = plainUserAgent
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Accept-Encoding", "gzip")
	if variant != fetchPlainUA {
		// Sec-CH-UA 版本必须与 UA 的 Chrome/131 一致：此前写 120，
		// UA/Client-Hints 不一致是 Cloudflare 等风控的机器人信号，
		// 子页可能只回导航空壳/挑战页。
		req.Header.Set("Sec-CH-UA", `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`)
		if variant == fetchMobileUA {
			req.Header.Set("Sec-CH-UA-Mobile", "?1")
			req.Header.Set("Sec-CH-UA-Platform", `"Android"`)
		} else {
			req.Header.Set("Sec-CH-UA-Mobile", "?0")
			req.Header.Set("Sec-CH-UA-Platform", `"Windows"`)
		}
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-User", "?1")
		secFetchSite := "none"
		if referer != "" {
			secFetchSite = "same-origin" // 带 Referer 的站内跳转，与浏览器逐级点击一致
		}
		req.Header.Set("Sec-Fetch-Site", secFetchSite)
		req.Header.Set("Upgrade-Insecure-Requests", "1")
	} else {
		// 无指纹头变体：部分风控按 Sec-CH/Sec-Fetch 组合判机器人，
		// Firefox 本就不发这些头，整组去掉并强制回源不吃缓存首页。
		req.Header.Set("Cache-Control", "no-cache")
		req.Header.Set("Pragma", "no-cache")
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	tr, err := transportForProxy(proxyStr)
	if err != nil {
		return nil, "", "", err
	}
	if skipValidate && proxyStr == "" {
		tr = tr.Clone()
		tr.DialContext = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	}
	client := &http.Client{Timeout: timeout, Transport: tr, Jar: jarForProxy(proxyStr),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("重定向次数过多")
			}
			if skipValidate {
				return nil
			}
			return validateFetchURL(proxyStr, req.URL.String())
		}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()
	var reader io.Reader = resp.Body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		if gz, err := gzip.NewReader(resp.Body); err == nil {
			defer gz.Close()
			reader = gz
		}
	}
	body, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, "", "", err
	}
	if int64(len(body)) > maxBytes {
		return nil, "", resp.Request.URL.String(), fmt.Errorf("%w（上限 %dMB）", errTooLarge, maxBytes>>20)
	}
	if resp.StatusCode >= 400 {
		return body, "", resp.Request.URL.String(), &httpStatusError{Code: resp.StatusCode}
	}
	ctype := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	return body, ctype, resp.Request.URL.String(), nil
}

// taskFetch 任务内抓取：带任务 context，取消立即中断。
// 采集页面与图片下载共用全局信号量（系统设置 concurrency），
// 多任务并行时总抓取并发不超上限；重试等待不占额度（每次请求单独取）。
// taskFetchFn 可替换的任务抓取入口（测试注入假页面/图片，验证边采边下）
var taskFetchFn = taskFetch

func taskFetch(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error) {
	if task == nil {
		return fetch("", rawURL, referer, timeout, maxBytes)
	}
	release, err := acquireForTask(globalFetchSem, task)
	if err != nil {
		return nil, "", "", err
	}
	defer release()
	return fetchCtx(task.ctx, task.getProxy(), rawURL, referer, timeout, maxBytes)
}

var charsetRe = regexp.MustCompile(`(?i)charset=([\w\-]+)`)
var metaCharsetRe = regexp.MustCompile(`(?i)<meta[^>]+charset=["']?([\w\-]+)`)

func decodeHTML(data []byte, ctype string) string {
	// 纯标准库无 GBK 解码：UTF-8 直接用，非 UTF-8 按字节转 string（标签/链接多为 ASCII）
	_ = charsetRe.FindStringSubmatch(ctype)
	if utf8.Valid(data) {
		return string(data)
	}
	return strings.ToValidUTF8(string(data), "�")
}

func parseSrcset(srcset string) string {
	best, bestW := "", -1
	for _, part := range strings.Split(srcset, ",") {
		part = strings.TrimSpace(part)
		if part == "" || strings.HasPrefix(part, "data:") {
			continue
		}
		pieces := strings.Fields(part)
		width := 0
		if len(pieces) > 1 {
			desc := strings.ToLower(pieces[1])
			if strings.HasSuffix(desc, "w") {
				width, _ = strconv.Atoi(desc[:len(desc)-1])
			} else if strings.HasSuffix(desc, "x") {
				f, _ := strconv.ParseFloat(desc[:len(desc)-1], 64)
				width = int(f * 1000)
			}
		}
		if width >= bestW {
			bestW, best = width, pieces[0]
		}
	}
	return best
}

var (
	tagRe      = regexp.MustCompile(`(?is)<(img|source|a|link|meta|style)\b([^>]*)>`)
	attrRe     = regexp.MustCompile(`(?is)([\w\-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	styleURLRe = regexp.MustCompile(`url\(\s*['"]?([^'")]+)['"]?\s*\)`)
	styleBlkRe = regexp.MustCompile(`(?is)<style[^>]*>(.*?)</style>`)
	imgAttrs   = []string{"src", "data-src", "data-original", "data-lazy-src", "data-lazy", "data-url", "data-image", "data-thumb"}
)

func parseAttrs(s string) map[string]string {
	out := map[string]string{}
	for _, m := range attrRe.FindAllStringSubmatch(s, -1) {
		v := m[2]
		if v == "" {
			v = m[3]
		}
		if v == "" {
			v = m[4]
		}
		out[strings.ToLower(m[1])] = htmlpkg.UnescapeString(v)
	}
	return out
}

// parsePageImages 用正则提取图片与链接（等价 Python HTMLParser 逻辑）
func parsePageImages(html string) (images, links []string) {
	for _, m := range tagRe.FindAllStringSubmatch(html, -1) {
		tag := strings.ToLower(m[1])
		a := parseAttrs(m[2])
		switch tag {
		case "img":
			// 有 srcset 时只取最佳一张，避免缩略图与原图双下
			best := ""
			for _, attr := range []string{"srcset", "data-srcset"} {
				if a[attr] != "" {
					if u := parseSrcset(a[attr]); u != "" {
						best = u
						break
					}
				}
			}
			if best != "" {
				images = append(images, best)
			} else {
				for _, attr := range imgAttrs {
					if a[attr] != "" {
						images = append(images, a[attr])
						break
					}
				}
			}
		case "source":
			if a["srcset"] != "" {
				if u := parseSrcset(a["srcset"]); u != "" {
					images = append(images, u)
				}
			} else if a["src"] != "" {
				images = append(images, a["src"])
			}
		case "a":
			if a["href"] != "" {
				links = append(links, a["href"])
				if u, err := url.Parse(a["href"]); err == nil && imageExts[strings.ToLower(filepath.Ext(u.Path))] {
					images = append(images, a["href"])
				}
			}
		case "link":
			if strings.Contains(strings.ToLower(a["rel"]), "icon") && a["href"] != "" {
				images = append(images, a["href"])
			}
		case "meta":
			prop := strings.ToLower(a["property"])
			if prop == "" {
				prop = strings.ToLower(a["name"])
			}
			if (prop == "og:image" || prop == "og:image:url" || prop == "twitter:image") && a["content"] != "" {
				images = append(images, a["content"])
			}
		}
		if strings.Contains(a["style"], "url(") {
			for _, sm := range styleURLRe.FindAllStringSubmatch(a["style"], -1) {
				images = append(images, htmlpkg.UnescapeString(sm[1]))
			}
		}
	}
	for _, m := range styleBlkRe.FindAllStringSubmatch(html, -1) {
		for _, sm := range styleURLRe.FindAllStringSubmatch(m[1], -1) {
			images = append(images, htmlpkg.UnescapeString(sm[1]))
		}
	}
	return
}

func imageDimensions(data []byte) (int, int, bool) {
	if len(data) >= 24 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return int(binary.BigEndian.Uint32(data[16:20])), int(binary.BigEndian.Uint32(data[20:24])), true
	}
	if len(data) >= 10 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return int(binary.LittleEndian.Uint16(data[6:8])), int(binary.LittleEndian.Uint16(data[8:10])), true
	}
	if len(data) >= 26 && string(data[:2]) == "BM" {
		w := int(int32(binary.LittleEndian.Uint32(data[18:22])))
		h := int(int32(binary.LittleEndian.Uint32(data[22:26])))
		if w < 0 {
			w = -w
		}
		if h < 0 {
			h = -h
		}
		return w, h, true
	}
	if len(data) >= 30 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		switch string(data[12:16]) {
		case "VP8X":
			return int(data[24]) | int(data[25])<<8 | int(data[26])<<16 + 1, int(data[27]) | int(data[28])<<8 | int(data[29])<<16 + 1, true
		case "VP8 ":
			return int(binary.LittleEndian.Uint16(data[26:28]) & 0x3FFF), int(binary.LittleEndian.Uint16(data[28:30]) & 0x3FFF), true
		case "VP8L":
			bits := binary.LittleEndian.Uint32(data[21:25])
			return int(bits&0x3FFF) + 1, int((bits>>14)&0x3FFF) + 1, true
		}
		return 0, 0, false
	}
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xD8 {
		i := 2
		for i+9 < len(data) {
			if data[i] != 0xFF {
				i++
				continue
			}
			marker := data[i+1]
			if marker == 0xC0 || marker == 0xC1 || marker == 0xC2 {
				return int(binary.BigEndian.Uint16(data[i+7 : i+9])), int(binary.BigEndian.Uint16(data[i+5 : i+7])), true
			}
			if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
				i += 2
				continue
			}
			i += 2 + int(binary.BigEndian.Uint16(data[i+2:i+4]))
		}
	}
	return 0, 0, false
}

var resolutionTiers = [][2]int{{1280, 720}, {1920, 1080}, {2560, 1440}, {3840, 2160}}

func resolutionTier(w, h int) int {
	long, short := w, h
	if h > w {
		long, short = h, w
	}
	tier := -1
	for i, t := range resolutionTiers {
		if long >= t[0] && short >= t[1] {
			tier = i
		}
	}
	return tier
}

func resolutionOK(w, h int, known bool, tiers map[int]bool) bool {
	if len(tiers) == 0 {
		return true
	}
	if !known || w == 0 || h == 0 {
		return false // 选了档位时未知尺寸不放行
	}
	return tiers[resolutionTier(w, h)]
}

// isImageData 图片魔数校验，挡 HTML 错误页伪装 .jpg 落盘
func isImageData(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	switch {
	case data[0] == 0xFF && data[1] == 0xD8: // JPEG
		return true
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return true
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return true
	case string(data[:2]) == "BM": // BMP
		return true
	case len(data) >= 12 && string(data[4:8]) == "ftyp" &&
		(strings.Contains(string(data[8:12]), "avif") || strings.Contains(string(data[8:12]), "avis")):
		return true
	case data[0] == 0 && data[1] == 0 && data[2] == 1 && data[3] == 0: // ICO
		return true
	case string(data[:4]) == "II*\x00" || string(data[:4]) == "MM\x00*": // TIFF
		return true
	}
	// SVG 是文本：跳过 BOM/空白/XML 声明后找 <svg
	head := strings.TrimSpace(strings.TrimPrefix(string(data[:min(len(data), 1024)]), "\ufeff"))
	return strings.HasPrefix(head, "<svg") ||
		(strings.HasPrefix(head, "<?xml") && strings.Contains(head, "<svg"))
}

var cleanTagRe = regexp.MustCompile(`[\\/:*?"<>|\s]+`)

func cleanTag(tag string) string {
	s := cleanTagRe.ReplaceAllString(strings.TrimSpace(tag), "_")
	if len([]rune(s)) > 60 {
		s = string([]rune(s)[:60])
	}
	// 纯点串（. / ..）不能作路径分量；首尾点/下划线一并去掉
	s = strings.Trim(s, "_.")
	if strings.Trim(s, ".") == "" {
		return ""
	}
	return s
}

var (
	metaTagRe = regexp.MustCompile(`(?i)<meta[^>]+(?:property|name)=["'](?:article:tag|keywords)["'][^>]+content=["']([^"']+)["']`)
	aTagRe    = regexp.MustCompile(`(?i)<a[^>]+(?:rel=["'][^"']*\btag\b[^"']*["']|class=["'][^"']*\btags?\b[^"']*["'])[^>]*>([^<]{1,60})</a>`)
)

func extractPageTags(html string) []string {
	var tags []string
	for _, m := range metaTagRe.FindAllStringSubmatch(html, -1) {
		for _, t := range strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || r == '，' }) {
			if t = strings.TrimSpace(t); t != "" {
				tags = append(tags, t)
			}
		}
	}
	for _, m := range aTagRe.FindAllStringSubmatch(html, -1) {
		t := strings.TrimPrefix(strings.TrimSpace(m[1]), "#")
		if t != "" {
			tags = append(tags, t)
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, t := range tags {
		if c := cleanTag(t); c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

var (
	h1Re              = regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`)
	titleRe           = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	innerTagRe        = regexp.MustCompile(`(?s)<[^>]+>`)
	albumIllegalRe    = regexp.MustCompile("[\\\\/:*?\"<>|\\x00-\\x1f]+")
	albumPageSuffixRe = regexp.MustCompile(`(?i)[\s_\-|–—]*(第\s*\d+\s*页|page\s*\d+|\(\d+\))\s*$`)
)

// cleanAlbumName 清洗图集名为可作目录名的形式：非法字符换空格、空白合并、
// 去首尾点/空格、限 80 字；清洗后为空返回 ""（回退标签目录）。
func cleanAlbumName(name string) string {
	s := albumIllegalRe.ReplaceAllString(name, " ")
	s = strings.Join(strings.Fields(s), " ")
	s = albumPageSuffixRe.ReplaceAllString(s, "")
	s = strings.Trim(s, " .")
	if r := []rune(s); len(r) > 80 {
		s = strings.Trim(string(r[:80]), " .")
	}
	if strings.Trim(s, ".") == "" {
		return ""
	}
	return s
}

// extractAlbumName 取图集名：h1 优先，其次 title 去站名后缀
// （_ / | / " - " 分隔的末段较短时视为站名去掉，如「图集名_秀色女神」；
// 图集名自身含连字符如「王雨纯- [BoLoli]…」不误截，只去最后一小段）。
func extractAlbumName(html string) string {
	cands := albumNameCandidates(html)
	if len(cands) == 0 {
		return ""
	}
	return cands[0]
}

// albumNameCandidates 图集名候选（优先序）：全部 h1、title 去站名后缀、title 全文。
// 真实站点详情页第一个 h1 常是站名 logo（如「性感美女图片_宅男女神写真」），
// 图集名只在 title 里（「图集名_站名」）；只取第一个 h1 会把所有图集都命名成站名。
func albumNameCandidates(html string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, m := range h1Re.FindAllStringSubmatch(html, -1) {
		add(cleanAlbumName(htmlpkg.UnescapeString(innerTagRe.ReplaceAllString(m[1], " "))))
	}
	m := titleRe.FindStringSubmatch(html)
	if m == nil {
		return out
	}
	t := strings.Join(strings.Fields(htmlpkg.UnescapeString(innerTagRe.ReplaceAllString(m[1], " "))), " ")
	stripped := t
	for _, sep := range []string{"_", "|", " - ", " – ", " — "} {
		if i := strings.LastIndex(t, sep); i > 0 {
			if tail := strings.TrimSpace(t[i+len(sep):]); len([]rune(tail)) <= 20 {
				stripped = strings.TrimSpace(t[:i])
			}
			break
		}
	}
	add(cleanAlbumName(stripped))
	add(cleanAlbumName(t))
	return out
}

// extractAlbumNameExcluding 取图集名并排除站名候选：h1 是站名 logo 时
// 跳过它改取 title 去后缀的图集名；全部候选都是站名时返回 ""（保留锚文本/alt 名）。
func extractAlbumNameExcluding(html string, siteNames map[string]bool) string {
	for _, c := range albumNameCandidates(html) {
		if !siteNames[c] {
			return c
		}
	}
	return ""
}

// currentPageAlbumName 当前页面模式（depth=0）用户直达页的标题分组：
// 优先识别标题名称——页面有明确 h1 且 URL 不是列表/标签/首页形态时，
// 视为详情页按标题（h1 优先，其次 title 去站名后缀）建图集子目录，
// 覆盖 slug 型详情页（末段非数字 ID，linkPriority 判不出的情况）；
// 列表页（/album/、/album/t108/、分类/标签/搜索等）不建，封面归标签目录。
func currentPageAlbumName(rawURL, html string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	segs := []string{}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg != "" {
			segs = append(segs, strings.ToLower(seg))
		}
	}
	if len(segs) == 0 {
		return "" // 首页不建图集层
	}
	last := segs[len(segs)-1]
	if ext := filepath.Ext(last); ext != "" {
		last = strings.TrimSuffix(last, ext)
	}
	listSegs := map[string]bool{"album": true, "girl": true, "category": true,
		"categories": true, "tag": true, "tags": true, "list": true,
		"index": true, "home": true, "search": true, "find": true,
		"news": true, "about": true, "new": true, "hot": true,
		"latest": true, "top": true, "rank": true, "region": true}
	if listSegs[last] {
		return ""
	}
	// 标签页形态 t+数字（如 /album/t108/、/girl/t58/）是列表不建
	if len(last) >= 2 && last[0] == 't' {
		numeric := true
		for _, c := range last[1:] {
			if c < '0' || c > '9' {
				numeric = false
				break
			}
		}
		if numeric {
			return ""
		}
	}
	// 必须有明确 h1 才按标题分组，避免列表页 title 误建目录
	m := h1Re.FindStringSubmatch(html)
	if m == nil || cleanAlbumName(htmlpkg.UnescapeString(innerTagRe.ReplaceAllString(m[1], " "))) == "" {
		return ""
	}
	return extractAlbumName(html)
}

type imgItem struct {
	URL, Referer, Sub string
	HasSub            bool
	Album             string // 图集名（详情页标题清洗后）；本地/上传目录在标签目录下再分一层，空=不分
}

// foundFunc 采集途中每页/每批发现新图片时的实时进度回调，
// 返回全局去重后的新增数；nil 时按本批张数计（日志口径一致）。
type foundFunc func(items []imgItem) int

func notifyFound(onFound foundFunc, items []imgItem) int {
	if len(items) == 0 {
		return 0
	}
	if onFound == nil {
		return len(items)
	}
	return onFound(items)
}

func collectVeilAPI(pageURL string, count int, log func(string), task *Task, onFound foundFunc) []imgItem {
	base := "https://veil.ortlinde.com"
	api := base + "/v1/gallery/random"
	if strings.Contains(pageURL, "/v1/gallery/random") {
		api = pageURL
	} else if i := strings.Index(pageURL, "?"); i >= 0 {
		api += pageURL[i:]
	}
	var out []imgItem
	seen := map[string]bool{}
	dupStreak := 0
	failStreak := 0
	// count 按成功套数计数：重复/失败不消耗名额，单独用 streak 限次
	for success := 0; count <= 0 || success < count; {
		if count <= 0 && dupStreak >= 100 {
			log("veil 不限制模式：连续 100 次重复/失败，判定已抽完")
			break
		}
		if task != nil && task.isCancelled() {
			break
		}
		if task != nil {
			task.waitIfPaused()
		}
		data, _, _, err := taskFetchFn(task, api, "https://veil.ortlinde.com/", 30*time.Second, 0)
		if err != nil {
			failStreak++
			if failStreak >= 10 {
				log(fmt.Sprintf("veil API 连续失败 %d 次，放弃采集 (%v)", failStreak, err))
				break
			}
			wait := retryBackoff(failStreak)
			if isBanErr(err) {
				wait = banWaitFor(task)
			}
			log(fmt.Sprintf("veil API 请求失败 (%v)，%d 秒后重试（连续失败 %d/10）", err, int(wait.Seconds()), failStreak))
			if !sleepCancellable(task, wait, "封禁等待") {
				break
			}
			continue
		}
		if !sleepCancellable(task, 300*time.Millisecond, "") {
			break
		}
		var payload map[string]any
		if json.Unmarshal(data, &payload) != nil {
			failStreak++
			if failStreak >= 10 {
				log("veil API 连续 JSON 解析失败 10 次，放弃采集")
				break
			}
			log(fmt.Sprintf("veil API 请求失败 (JSON 解析，连续失败 %d/10)", failStreak))
			if !sleepCancellable(task, retryBackoff(failStreak), "重试等待") {
				break
			}
			continue
		}
		failStreak = 0
		// 判重键：id 非零用 id；id 缺失/为 0 时用标题+首图 URL，避免全判重复
		gid := ""
		if idf, _ := payload["id"].(float64); idf != 0 {
			gid = fmt.Sprintf("id:%v", payload["id"])
		} else {
			first := ""
			if imgs, _ := payload["images"].([]any); len(imgs) > 0 {
				if m, _ := imgs[0].(map[string]any); m != nil {
					first, _ = m["url"].(string)
				}
			}
			gid = fmt.Sprintf("t:%v|%s", payload["title"], first)
		}
		if seen[gid] {
			log(fmt.Sprintf("veil 抽到重复套图 %v，跳过", payload["id"]))
			dupStreak++
			continue
		}
		dupStreak = 0
		seen[gid] = true
		success++
		images, _ := payload["images"].([]any)
		title := payload["title"]
		if title == nil {
			title = payload["id"]
		}
		var tags []string
		if raw, ok := payload["tags"].([]any); ok {
			for _, t := range raw {
				if c := cleanTag(fmt.Sprint(t)); c != "" {
					tags = append(tags, c)
				}
			}
		}
		sub := "veil.ortlinde.com/"
		if len(tags) > 0 {
			sub += tags[0]
		} else {
			cat, _ := payload["category"].(string)
			if cat == "" {
				cat = "未分类"
			}
			sub += cleanTag(cat)
		}
		tagStr := strings.Join(tags, ", ")
		if tagStr == "" {
			tagStr = "无"
		}
		log(fmt.Sprintf("veil 标签：%s → 目录 %s", tagStr, sub))
		var setItems []imgItem
		for _, im := range images {
			m, _ := im.(map[string]any)
			u, _ := m["url"].(string)
			if u != "" {
				setItems = append(setItems, imgItem{URL: resolveURL(base, u), Referer: pageURL, Sub: sub, HasSub: true})
			}
		}
		newN := notifyFound(onFound, setItems) // 每套实时计入采集进度
		out = append(out, setItems...)
		if count > 0 {
			log(fmt.Sprintf("veil 套图 %d/%d「%v」%d 张（新图 %d）", success, count, title, len(images), newN))
		} else {
			log(fmt.Sprintf("veil 套图 第 %d 套（不限制）「%v」%d 张（新图 %d）", len(seen), title, len(images), newN))
		}
	}
	return out
}

func resolveURL(base, ref string) string {
	b, err1 := url.Parse(base)
	r, err2 := url.Parse(ref)
	if err1 != nil || err2 != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

// linkPriority 整站采集链接优先级：0=疑似详情页（路径末段纯数字 ID，如
// /album/58672、/girl/17204），1=列表/标签/分页（/album/t169、?p=2 等），
// 2=新闻/关于/登录等低价值页。所有同站后缀链接都采，只是顺序不同，
// 避免 BFS 队列被导航/标签/新闻页填满页面上限、图集详情页排不到。
func linkPriority(rawURL string) int {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 1
	}
	segs := []string{}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg != "" {
			segs = append(segs, strings.ToLower(seg))
		}
	}
	lowValue := map[string]bool{"news": true, "about": true, "find": true, "help": true,
		"login": true, "register": true, "contact": true, "privacy": true, "terms": true}
	for _, seg := range segs {
		if lowValue[seg] {
			return 2
		}
	}
	if len(segs) > 0 {
		last := segs[len(segs)-1]
		numeric := len(last) >= 2
		for _, c := range last {
			if c < '0' || c > '9' {
				numeric = false
				break
			}
		}
		if numeric {
			return 0
		}
	}
	return 1
}

// sharedVisitedPages 同一任务内跨网址共享的已采页面集：同站多网址
// （如选中 216 个一级标签）各自整站 BFS 时，同一页面全任务只抓一次，
// 先认领到的网址负责抓取、图片归其标签目录，后续网址直接跳过，
// 避免 216 份重复爬同一站、详情页被海量重复标签页淹没。
// 认领在出队抓取前原子完成（并发安全）；条目保留子链接，深度受限模式下
// 页面先被深层路径认领、后被浅层路径遇到时，浅层一方用保留的子链接
// 继续展开，不重抓页面也不丢子链。
type sharedVisitedPages struct {
	mu      sync.Mutex
	entries map[string]*sharedPageEntry
}

type sharedPageEntry struct {
	level int           // 已认领/已展开的最小层级
	done  chan struct{} // 抓取完成（成功或失败）后关闭
	links []string      // 同站子链接（done 关闭前写入）
}

func newSharedVisitedPages() *sharedVisitedPages {
	return &sharedVisitedPages{entries: map[string]*sharedPageEntry{}}
}

// encounter 出队时认领页面：fetch=true 表示调用方负责抓取（须调 finish）；
// fetch=false 表示已被其他网址认领，entry 供浅层展开时等子链接。
// expand=true 表示本次层级比已认领层级浅，需要用 entry 的子链接展开一层。
func (s *sharedVisitedPages) encounter(rawURL string, level int) (entry *sharedPageEntry, fetch, expand bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[rawURL]
	if !ok {
		e = &sharedPageEntry{level: level, done: make(chan struct{})}
		s.entries[rawURL] = e
		return e, true, false
	}
	if level < e.level {
		e.level = level
		return e, false, true
	}
	return e, false, false
}

// finish 抓取结束登记子链接并唤醒等待展开的一方；只调一次。
func (s *sharedVisitedPages) finish(e *sharedPageEntry, links []string) {
	e.links = links
	close(e.done)
}

// waitLinks 等认领方抓完取子链接；任务取消返回 ok=false。
func (s *sharedVisitedPages) waitLinks(e *sharedPageEntry, task *Task) ([]string, bool) {
	if task != nil && task.cancelCh != nil {
		select {
		case <-e.done:
		case <-task.cancelCh:
			return nil, false
		}
	} else {
		<-e.done
	}
	return e.links, true
}

// isPaginationLink 同一图集分页链接：同域名同路径，仅分页参数
// （p/page/pageno/page_no）不同，如 /album/23861 与 /album/23861?p=2。
// 选中页面模式只跟这类链接（同图集不算子链外扩），推荐/兄弟不跟。
func isPaginationLink(startURL, candidate string) bool {
	su, err1 := url.Parse(startURL)
	cu, err2 := url.Parse(candidate)
	if err1 != nil || err2 != nil || su.Host != cu.Host {
		return false
	}
	norm := func(path string) string {
		if len(path) > 1 {
			path = strings.TrimSuffix(path, "/")
		}
		return path
	}
	if norm(su.Path) != norm(cu.Path) {
		return false
	}
	pageKeys := map[string]bool{"p": true, "page": true, "pageno": true, "page_no": true}
	// 候选必须带数字分页参数，或是去掉分页参数的第 1 页
	hasPage := false
	for k, vs := range cu.Query() {
		if !pageKeys[strings.ToLower(k)] {
			continue
		}
		for _, v := range vs {
			if v == "" {
				continue
			}
			numeric := true
			for _, c := range v {
				if c < '0' || c > '9' {
					numeric = false
					break
				}
			}
			if numeric {
				hasPage = true
			}
		}
	}
	if !hasPage && len(cu.Query()) > 0 {
		return false
	}
	// 非分页参数必须与起始页一致，避免把同路径的其它筛选页当分页
	strip := func(q url.Values) url.Values {
		out := url.Values{}
		for k, vs := range q {
			if !pageKeys[strings.ToLower(k)] {
				out[k] = vs
			}
		}
		return out
	}
	return strip(su.Query()).Encode() == strip(cu.Query()).Encode()
}

// collectFromURL forcedSub 非 nil 时为选中一级标签的强制子目录（host/标签名，
// 当前页面为 host）：该页及 depth 内所有子页面图片统一归入，不被页面自身标签覆盖。
// forcedSub 为 nil 时保持旧行为（每页用自身第一个标签命名）。
// shared 为同一任务跨网址共享的已采页面集，nil 时本次调用独占一份。
func collectFromURL(startURL string, depth, maxPages int, log func(string), task *Task, forcedSub *string, onFound foundFunc, shared *sharedVisitedPages) []imgItem {
	return collectFromURLFetchFoundShared(startURL, depth, maxPages, log, task, forcedSub, taskFetchFn, onFound, shared)
}

func collectFromURLFetch(startURL string, depth, maxPages int, log func(string), task *Task, forcedSub *string,
	fetchFn func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error)) []imgItem {
	return collectFromURLFetchFound(startURL, depth, maxPages, log, task, forcedSub, fetchFn, nil)
}

func collectFromURLFetchFound(startURL string, depth, maxPages int, log func(string), task *Task, forcedSub *string,
	fetchFn func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error),
	onFound foundFunc) []imgItem {
	return collectFromURLFetchFoundShared(startURL, depth, maxPages, log, task, forcedSub, fetchFn, onFound, nil)
}

func collectFromURLFetchFoundShared(startURL string, depth, maxPages int, log func(string), task *Task, forcedSub *string,
	fetchFn func(task *Task, rawURL, referer string, timeout time.Duration, maxBytes int64) ([]byte, string, string, error),
	onFound foundFunc, shared *sharedVisitedPages) []imgItem {
	depth = normalizeDepthValue(depth) // 旧子链1/2/3 并入子链不限深度
	if shared == nil {
		shared = newSharedVisitedPages()
	}
	startHost := ""
	if u, err := url.Parse(startURL); err == nil {
		startHost = u.Host
	}
	type page struct {
		url   string
		level int
	}
	seenPages := map[string]bool{}
	queuedPages := map[string]bool{startURL: true}
	seenImages := map[string]bool{}
	// 三级优先队列（详情>列表/分页>新闻/关于），桶内 FIFO；同站所有后缀
	// 链接都入队，只是详情页先采，不被导航/标签页挤掉页面上限。
	var queues [3][]page
	var heads [3]int
	queues[1] = append(queues[1], page{startURL, 0})
	remaining := func() int {
		n := 0
		for i := range queues {
			n += len(queues[i]) - heads[i]
		}
		return n
	}
	enqueueLinks := func(links []string, level int) {
		for _, clean := range links {
			if !seenPages[clean] && !queuedPages[clean] {
				queuedPages[clean] = true
				pr := linkPriority(clean)
				queues[pr] = append(queues[pr], page{clean, level})
			}
		}
	}
	sharedSkipped := 0 // 本次调用因同站共享去重跳过的页面数
	var out []imgItem
	for remaining() > 0 && (maxPages <= 0 || len(seenPages) < maxPages) { // maxPages<=0 页数不限（全部模式不兜底）
		if task != nil {
			if task.isCancelled() {
				log("已取消，停止网址采集")
				break
			}
			task.waitIfPaused()
			if task.isCancelled() {
				break
			}
		}
		prio := 0
		for prio < 3 && heads[prio] >= len(queues[prio]) {
			prio++
		}
		if prio >= 3 {
			break
		}
		p := queues[prio][heads[prio]]
		queues[prio][heads[prio]] = page{}
		heads[prio]++
		if heads[prio] > 1024 && heads[prio]*2 >= len(queues[prio]) {
			queues[prio] = append([]page{}, queues[prio][heads[prio]:]...)
			heads[prio] = 0
		}
		if seenPages[p.url] {
			continue
		}
		// 跨网址共享认领：已被同任务其他网址认领的页面不重抓（图片归先采
		// 到的网址目录）；本次层级更浅时用认领方保留的子链接展开一层，
		// 深度受限模式不丢子链。
		entry, fetch, expand := shared.encounter(p.url, p.level)
		if !fetch {
			sharedSkipped++
			if expand && depth == depthSublink { // depth=-1 当前页面+子链：不限深度递归到叶子页；选中页面不展开他人子链
				if links, ok := shared.waitLinks(entry, task); ok {
					enqueueLinks(links, p.level+1)
				}
			}
			continue
		}
		seenPages[p.url] = true
		data, ctype, finalURL, err := fetchFn(task, p.url, "", 20*time.Second, 0)
		if err != nil {
			shared.finish(entry, nil)
			log(fmt.Sprintf("页面打开失败 %s (%v)", p.url, err))
			continue
		}
		trimmed := strings.TrimSpace(string(data))
		if strings.Contains(ctype, "json") || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var payload any
			if json.Unmarshal(data, &payload) == nil {
				urls, tags := extractJSONImages(payload)
				sub, hasSub := "", false
				if forcedSub != nil {
					sub, hasSub = *forcedSub, true
					log(fmt.Sprintf("JSON API 自动识别：归入选中标签目录 %s", sub))
				} else if len(tags) > 0 {
					sub, hasSub = startHost+"/"+tags[0], true
					log(fmt.Sprintf("JSON API 自动识别：标签 %s → 目录 %s", strings.Join(tags, ", "), sub))
				}
				var pageItems []imgItem
				for _, raw := range urls {
					abs := resolveURL(finalURL, raw)
					if !seenImages[abs] {
						seenImages[abs] = true
						pageItems = append(pageItems, imgItem{URL: abs, Referer: finalURL, Sub: sub, HasSub: hasSub})
					}
				}
				found := notifyFound(onFound, pageItems) // 逐页实时计入采集进度
				out = append(out, pageItems...)
				shared.finish(entry, nil)
				log(fmt.Sprintf("JSON API 自动识别 %s 找到 %d 张新图片", finalURL, found))
				continue
			}
		}
		if ctype != "" && !strings.Contains(ctype, "html") {
			if strings.HasPrefix(ctype, "image/") && !seenImages[finalURL] {
				seenImages[finalURL] = true
				it := imgItem{URL: finalURL}
				if forcedSub != nil {
					it.Sub, it.HasSub = *forcedSub, true
				}
				if notifyFound(onFound, []imgItem{it}) > 0 {
					log(fmt.Sprintf("页面 %s 找到 1 张新图片", finalURL))
				}
				out = append(out, it)
			}
			shared.finish(entry, nil)
			continue
		}
		htmlText := decodeHTML(data, ctype)
		imgs, links := parsePageImages(htmlText)
		// 分类/图集名分组：详情页（末段数字 ID，含 ?p=N 分页）图片归
		// 标签目录下的图集名子目录；列表/标签页封面仍归标签目录；
		// 推荐区进入的其它图集按其自身标题另建目录，不混入当前套图。
		album := ""
		if linkPriority(finalURL) == 0 {
			album = extractAlbumName(htmlText)
		} else if (depth == depthCurrent && p.level == 0) || depth == depthSelected {
			// 当前页面/选中页面模式：优先识别标题名称分组（slug 型详情页
			// 及其分页也建图集层，列表页不建）
			album = currentPageAlbumName(finalURL, htmlText)
		}
		pageSub, hasSub := "", false
		if forcedSub != nil {
			pageSub, hasSub = *forcedSub, true
		} else {
			pageTags := extractPageTags(htmlText)
			if len(pageTags) > 0 {
				pageSub, hasSub = startHost+"/"+pageTags[0], true
				log(fmt.Sprintf("页面标签：%s → 目录 %s", strings.Join(pageTags, ", "), pageSub))
			}
		}
		var pageItems []imgItem
		for _, raw := range imgs {
			raw = strings.TrimSpace(raw)
			if raw == "" || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "blob:") {
				continue
			}
			abs := resolveURL(finalURL, raw)
			if u, err := url.Parse(abs); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
				continue
			}
			if !seenImages[abs] {
				seenImages[abs] = true
				pageItems = append(pageItems, imgItem{URL: abs, Referer: finalURL, Sub: pageSub, HasSub: hasSub, Album: album})
			}
		}
		found := notifyFound(onFound, pageItems) // 逐页实时计入采集进度，日志与进度同口径
		out = append(out, pageItems...)
		log(fmt.Sprintf("页面 %s 找到 %d 张新图片", finalURL, found))
		// 同站子链接无条件整理保留到共享条目（深度受限时浅层一方展开用），
		// 本次层级未达深度上限才入本队列。
		var childLinks []string
		for _, href := range links {
			abs := resolveURL(finalURL, strings.TrimSpace(href))
			u, err := url.Parse(abs)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host != startHost {
				continue
			}
			if imageExts[strings.ToLower(filepath.Ext(u.Path))] {
				continue
			}
			childLinks = append(childLinks, strings.Split(abs, "#")[0])
		}
		shared.finish(entry, childLinks)
		if depth == depthSelected {
			// 选中页面：只采勾选页面本身，不跟子链；同图集分页
			// （?p=N）仍采，推荐/兄弟链接不入队。
			var pageLinks []string
			for _, clean := range childLinks {
				if isPaginationLink(startURL, clean) {
					pageLinks = append(pageLinks, clean)
				}
			}
			enqueueLinks(pageLinks, p.level+1)
		} else if depth == depthSublink { // 子链不限深度：递归子链的子链，同站共享去重防环
			enqueueLinks(childLinks, p.level+1)
		}
	}
	if sharedSkipped > 0 {
		log(fmt.Sprintf("同站共享去重跳过 %d 页（%s 已被同任务其他网址采过，不重复抓）", sharedSkipped, startURL))
	}
	if rem := remaining(); rem > 0 && maxPages > 0 && len(seenPages) >= maxPages {
		log(fmt.Sprintf("已达页面上限 %d 页，队列还剩 %d 页未采（%s 未采完，可缩小范围或分批采）", maxPages, rem, startURL))
	} else if task == nil || !task.isCancelled() {
		log(fmt.Sprintf("网址采集完成 %s：已采 %d 页，发现 %d 张图片", startURL, len(seenPages), len(out)))
	}
	return out
}

// ---------------------------------------------------------------- 分类数据源

func num(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	}
	return 0
}

func wallhaven(task *Task, preset *Category, keyword, sorting string, count, minSizeKB, depth int, log func(string), tiers map[int]bool, onFound foundFunc) ([]imgItem, error) {
	q, cats := keyword, "111"
	if preset != nil {
		if q == "" {
			q = preset.Q
		}
		cats = preset.Categories
	}
	if sorting == "" && preset != nil && preset.Sorting != "" {
		sorting = preset.Sorting // 精选壁纸 toplist 等预设排序生效
	}
	if sorting == "" {
		sorting = "relevance"
	}
	var results []imgItem
	maxPage := depthPageLimit(depth) // 0=不限
	for page := 1; len(results) < count && (maxPage <= 0 || page <= maxPage); page++ {
		if task != nil && task.isCancelled() {
			return results, nil
		}
		params := url.Values{"q": {q}, "categories": {cats}, "purity": {"100"}, "sorting": {sorting}, "page": {strconv.Itoa(page)}}
		data, _, _, err := taskFetchFn(task, "https://wallhaven.cc/api/v1/search?"+params.Encode(), "", 15*time.Second, 0)
		if err != nil {
			return results, err // 已实时计数的部分结果保留，不丢弃
		}
		var payload map[string]any
		if err := json.Unmarshal(data, &payload); err != nil {
			return results, err
		}
		items, _ := payload["data"].([]any)
		if len(items) == 0 {
			break
		}
		pageStart := len(results)
		for _, raw := range items {
			it, _ := raw.(map[string]any)
			if minSizeKB > 0 && num(it["file_size"]) < float64(minSizeKB*1024) {
				continue
			}
			if !resolutionOK(int(num(it["dimension_x"])), int(num(it["dimension_y"])), it["dimension_x"] != nil, tiers) {
				continue
			}
			if path, _ := it["path"].(string); path != "" {
				results = append(results, imgItem{URL: path, Referer: "https://wallhaven.cc/"})
			}
			if len(results) >= count {
				break
			}
		}
		newN := notifyFound(onFound, results[pageStart:])
		meta, _ := payload["meta"].(map[string]any)
		log(fmt.Sprintf("Wallhaven 第 %d 页，共 %v 张，已选 %d/%d（本页新图 %d）", page, meta["total"], len(results), count, newN))
		if lp := int(num(meta["last_page"])); lp > 0 && page >= lp {
			break
		}
	}
	return results, nil
}

func openverse(task *Task, preset *Category, keyword string, count, minSizeKB, depth int, log func(string), tiers map[int]bool, onFound foundFunc) ([]imgItem, error) {
	q := keyword
	if q == "" && preset != nil {
		q = preset.Query
	}
	var results []imgItem
	maxPage := depthPageLimit(depth) // 0=不限
	for page := 1; len(results) < count && (maxPage <= 0 || page <= maxPage); page++ {
		if task != nil && task.isCancelled() {
			return results, nil
		}
		params := url.Values{"q": {q}, "page_size": {"50"}, "page": {strconv.Itoa(page)}, "license_type": {"all"}, "filter_dead": {"false"}}
		data, _, _, err := taskFetchFn(task, "https://api.openverse.org/v1/images/?"+params.Encode(), "", 15*time.Second, 0)
		if err != nil {
			return results, err
		}
		var payload map[string]any
		if err := json.Unmarshal(data, &payload); err != nil {
			return results, err
		}
		items, _ := payload["results"].([]any)
		if len(items) == 0 {
			break
		}
		pageStart := len(results)
		for _, raw := range items {
			it, _ := raw.(map[string]any)
			u, _ := it["url"].(string)
			if u == "" {
				continue
			}
			if minSizeKB > 0 && num(it["filesize"]) < float64(minSizeKB*1024) {
				continue
			}
			if !resolutionOK(int(num(it["width"])), int(num(it["height"])), it["width"] != nil, tiers) {
				continue
			}
			results = append(results, imgItem{URL: u, Referer: "https://openverse.org/"})
			if len(results) >= count {
				break
			}
		}
		newN := notifyFound(onFound, results[pageStart:])
		log(fmt.Sprintf("Openverse 第 %d 页，已选 %d/%d（本页新图 %d）", page, len(results), count, newN))
		if pc := int(num(payload["page_count"])); pc > 0 && page >= pc {
			break
		}
	}
	return results, nil
}

func commons(task *Task, preset *Category, keyword string, count, minSizeKB, depth int, log func(string), tiers map[int]bool, onFound foundFunc) ([]imgItem, error) {
	q := keyword
	if q == "" && preset != nil {
		q = preset.Query
	}
	var results []imgItem
	// Wikimedia 每批 50 条：子链模式不限批数，当前/选中页面只采第 1 批
	maxBatch := depthPageLimit(depth) // 0=不限
	for offset, batch := 0, 0; len(results) < count && (maxBatch <= 0 || batch < maxBatch); batch++ {
		if task != nil && task.isCancelled() {
			return results, nil
		}
		// 选了清晰度档时用原图（1920 缩略图拿不到 2K/4K）；未选档用 1920 缩略图省流量
		thumbWidth := "1920"
		if len(tiers) > 0 {
			thumbWidth = "3840"
		}
		params := url.Values{
			"action": {"query"}, "format": {"json"}, "generator": {"search"},
			"gsrsearch": {q + " filetype:bitmap"}, "gsrnamespace": {"6"},
			"gsrlimit": {"50"}, "gsroffset": {strconv.Itoa(offset)},
			"prop": {"imageinfo"}, "iiprop": {"url|size|mime"}, "iiurlwidth": {thumbWidth},
		}
		data, _, _, err := taskFetchFn(task, "https://commons.wikimedia.org/w/api.php?"+params.Encode(), "", 15*time.Second, 0)
		if err != nil {
			return results, err
		}
		var payload map[string]any
		if err := json.Unmarshal(data, &payload); err != nil {
			return results, err
		}
		query, _ := payload["query"].(map[string]any)
		pages, _ := query["pages"].(map[string]any)
		if len(pages) == 0 {
			break
		}
		pageStart := len(results)
		for _, raw := range pages {
			p, _ := raw.(map[string]any)
			infos, _ := p["imageinfo"].([]any)
			if len(infos) == 0 {
				continue
			}
			ii, _ := infos[0].(map[string]any)
			mime, _ := ii["mime"].(string)
			if mime != "image/jpeg" && mime != "image/png" && mime != "image/webp" {
				continue
			}
			if minSizeKB > 0 && num(ii["size"]) < float64(minSizeKB*1024) {
				continue
			}
			if !resolutionOK(int(num(ii["width"])), int(num(ii["height"])), ii["width"] != nil, tiers) {
				continue
			}
			u, _ := ii["url"].(string) // 原图
			if len(tiers) == 0 {
				if thumb, _ := ii["thumburl"].(string); thumb != "" {
					u = thumb
				}
			}
			if u != "" {
				results = append(results, imgItem{URL: u, Referer: "https://commons.wikimedia.org/"})
			}
			if len(results) >= count {
				break
			}
		}
		newN := notifyFound(onFound, results[pageStart:])
		log(fmt.Sprintf("Wikimedia Commons 已选 %d/%d（本批新图 %d）", len(results), count, newN))
		cont, _ := payload["continue"].(map[string]any)
		next, ok := cont["gsroffset"].(float64)
		if !ok {
			break
		}
		offset = int(next)
	}
	return results, nil
}

func collectFromCategory(task *Task, preset *Category, keyword, sorting string, count, minSizeKB, depth int, log func(string), tiers map[int]bool, onFound foundFunc, sources []string) []imgItem {
	log("采集模式：" + depthModeName(depth))
	newTotal := 0
	counting := func(items []imgItem) int {
		n := notifyFound(onFound, items)
		newTotal += n
		return n
	}
	// 固定兜底顺序 Bing→Google→Wallhaven→Openverse→Wikimedia，按所选源过滤；
	// sources 为空=全部（旧任务兼容）。预设分类时 Bing/Google 用 preset 搜索词。
	chain := []struct {
		key, name string
		fn        func() ([]imgItem, error)
	}{
		{"bing", "Bing", func() ([]imgItem, error) {
			return bingImages(task, preset, keyword, count, minSizeKB, depth, log, tiers, counting)
		}},
		{"google", "Google", func() ([]imgItem, error) {
			return googleImages(task, preset, keyword, count, minSizeKB, depth, log, tiers, counting)
		}},
		{"wallhaven", "Wallhaven", func() ([]imgItem, error) {
			return wallhaven(task, preset, keyword, sorting, count, minSizeKB, depth, log, tiers, counting)
		}},
		{"openverse", "Openverse", func() ([]imgItem, error) {
			return openverse(task, preset, keyword, count, minSizeKB, depth, log, tiers, counting)
		}},
		{"wikimedia", "Wikimedia Commons", func() ([]imgItem, error) {
			return commons(task, preset, keyword, count, minSizeKB, depth, log, tiers, counting)
		}},
	}
	for _, s := range chain {
		if !sourceEnabled(sources, s.key) {
			continue
		}
		if task != nil {
			if task.isCancelled() {
				return nil
			}
			task.waitIfPaused()
			if task.isCancelled() {
				return nil
			}
		}
		log(fmt.Sprintf("正在从 %s 搜索…", s.name))
		results, err := s.fn()
		if len(results) > 0 {
			// 部分结果已实时计入进度，中途出错也用已采到的，不换源重采双计
			if err != nil {
				log(fmt.Sprintf("%s 中途出错（%v），使用已采到的 %d 张（新图 %d）", s.name, err, len(results), newTotal))
			} else {
				log(fmt.Sprintf("使用数据源 %s，找到 %d 张（新图 %d）", s.name, len(results), newTotal))
			}
			return results
		}
		if err != nil {
			log(fmt.Sprintf("%s 不可用（%v），换下一个数据源", s.name, err))
			continue
		}
		log(fmt.Sprintf("%s 没有结果，换下一个数据源", s.name))
	}
	return nil
}

func safeFilename(rawURL, ctype string) string {
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		if p, err := url.PathUnescape(u.Path); err == nil {
			path = p
		} else {
			path = u.Path
		}
	}
	name := filepath.Base(path)
	if name == "." || name == "/" || name == "" {
		name = "image"
	}
	name = cleanTagRe.ReplaceAllString(name, "_")
	ext := strings.ToLower(filepath.Ext(name))
	root := strings.TrimSuffix(name, filepath.Ext(name))
	if !imageExts[ext] {
		ext = contentTypeExt[ctype]
		if ext == "" {
			ext = ".jpg"
		}
		if root == "" {
			root = "image"
		}
		name = root + ext
	}
	if len([]rune(name)) > 120 {
		rootRunes := []rune(strings.TrimSuffix(name, ext))
		if len(rootRunes) > 100 {
			rootRunes = rootRunes[:100]
		}
		name = string(rootRunes) + ext
	}
	return name
}

func main() {
	host := flag.String("host", "127.0.0.1", "监听地址")
	port := flag.Int("port", 8765, "端口")
	flag.Parse()
	if v := os.Getenv("IMAGE_SCRAPER_CONFIG"); v != "" {
		configPath = v
	} else {
		exe, _ := os.Executable()
		configPath = filepath.Join(filepath.Dir(exe), "config.json")
	}
	cfg = loadConfig()
	_ = os.MkdirAll(cfg.SaveDir, 0o755)
	go schedulerLoop()
	go restoreTasks()
	go tgBotLoop()
	addr := fmt.Sprintf("%s:%d", *host, *port)
	fmt.Printf("Alicloud采集工具已启动: http://%s\n保存目录: %s\n", addr, cfg.SaveDir)
	server := &http.Server{Addr: addr, Handler: http.HandlerFunc(handle),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second,
		MaxHeaderBytes: 1 << 20}
	if err := server.ListenAndServe(); err != nil {
		fmt.Println("已停止:", err)
	}
}

// extractJSONImages 递归提取 JSON 里的图片 URL 和标签（通用 API 自动识别）
func extractJSONImages(v any) ([]string, []string) {
	var urls, tags []string
	seen := map[string]bool{}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				lk := strings.ToLower(k)
				if lk == "tags" || lk == "tag" || lk == "category" || lk == "categories" {
					switch tv := val.(type) {
					case string:
						for _, p := range strings.FieldsFunc(tv, func(r rune) bool { return r == ',' || r == ' ' }) {
							if c := cleanTag(p); c != "" && len(tags) < 5 {
								tags = append(tags, c)
							}
						}
					case []any:
						for _, e := range tv {
							if str, ok := e.(string); ok {
								if c := cleanTag(str); c != "" && len(tags) < 5 {
									tags = append(tags, c)
								}
							}
						}
					}
					continue
				}
				walk(val)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case string:
			u := strings.TrimSpace(t)
			if (strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "/")) && !seen[u] {
				ext := strings.ToLower(filepath.Ext(strings.Split(u, "?")[0]))
				if imageExts[ext] || strings.Contains(u, "/image/") || strings.Contains(u, "/images/") {
					seen[u] = true
					urls = append(urls, u)
				}
			}
		}
	}
	walk(v)
	return urls, tags
}

// konachan API：post.json 分页，tags 作目录
func collectKonachan(pageURL string, count int, log func(string), task *Task, onFound foundFunc) []imgItem {
	// 透传用户 URL 的 tags 参数（粘贴带 tags 的搜索链接只采该标签）
	tagsParam := ""
	if u, err := url.Parse(pageURL); err == nil {
		tagsParam = u.Query().Get("tags")
	}
	if tagsParam != "" {
		log("konachan 按标签采集：" + tagsParam)
	}
	var out []imgItem
	seen := map[string]bool{}
	failStreak := 0
	for page := 1; ; page++ {
		if task != nil {
			task.waitIfPaused()
			if task.isCancelled() {
				break
			}
		}
		api := fmt.Sprintf("https://konachan.net/post.json?limit=100&page=%d", page)
		if tagsParam != "" {
			api += "&tags=" + url.QueryEscape(tagsParam)
		}
		data, _, _, err := taskFetchFn(task, api, "https://konachan.net/", 30*time.Second, 0)
		if err != nil {
			failStreak++
			if failStreak >= 10 {
				log(fmt.Sprintf("konachan API 连续失败 %d 次，放弃采集 (%v)", failStreak, err))
				break
			}
			wait := banWaitFor(task)
			log(fmt.Sprintf("konachan API 请求失败 (%v)，%d 秒后重试（连续失败 %d/10）", err, int(wait.Seconds()), failStreak))
			if !sleepCancellable(task, wait, "封禁等待") {
				break
			}
			page--
			continue
		}
		var posts []map[string]any
		if json.Unmarshal(data, &posts) != nil {
			failStreak++
			if failStreak >= 10 {
				log("konachan API 连续返回异常响应 10 次（可能被限流），放弃采集")
				break
			}
			wait := banWaitFor(task)
			log(fmt.Sprintf("konachan API 返回异常响应（可能被限流），%d 秒后重试（连续失败 %d/10）", int(wait.Seconds()), failStreak))
			if !sleepCancellable(task, wait, "封禁等待") {
				break
			}
			page--
			continue
		}
		failStreak = 0
		if len(posts) == 0 {
			log("konachan 已采完")
			break
		}
		var pageItems []imgItem
		for _, p := range posts {
			u, _ := p["file_url"].(string)
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			tags, _ := p["tags"].(string)
			sub := "konachan.net/未分类"
			if f := strings.Fields(tags); len(f) > 0 {
				sub = "konachan.net/" + cleanTag(f[0])
			}
			pageItems = append(pageItems, imgItem{URL: u, Referer: "https://konachan.net/", Sub: sub, HasSub: true})
			if count > 0 && len(out)+len(pageItems) >= count {
				newN := notifyFound(onFound, pageItems)
				out = append(out, pageItems...)
				log(fmt.Sprintf("konachan 已采 %d 张（第 %d 页，本页新图 %d）", len(out), page, newN))
				return out
			}
		}
		newN := notifyFound(onFound, pageItems)
		out = append(out, pageItems...)
		log(fmt.Sprintf("konachan 第 %d 页，累计 %d 张（本页新图 %d）", page, len(out), newN))
		if !sleepCancellable(task, 500*time.Millisecond, "") {
			break
		}
	}
	return out
}

// 通用 API 自适应：探测常见 JSON 接口并分页
func collectGenericAPI(pageURL string, count int, log func(string), task *Task, onFound foundFunc) []imgItem {
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	base := u.Scheme + "://" + u.Host
	userQuery := u.Query()
	candidates := []string{"/post.json?limit=100&page=%d", "/api/posts?limit=100&page=%d", "/api/images?limit=100&page=%d", "/api/v1/posts?limit=100&page=%d"}
	// 用户粘的本身就是 API 地址时优先试它（保留其路径）
	if strings.Contains(u.Path, "/api/") || strings.HasSuffix(u.Path, ".json") {
		candidates = append([]string{u.Path + "?limit=100&page=%d"}, candidates...)
	}
	// 透传用户 query（如 tags），候选自带 limit/page 优先
	mergeQuery := func(api string) string {
		if len(userQuery) == 0 {
			return api
		}
		au, err := url.Parse(api)
		if err != nil {
			return api
		}
		q := au.Query()
		for k, vs := range userQuery {
			if q.Get(k) == "" {
				for _, v := range vs {
					q.Add(k, v)
				}
			}
		}
		au.RawQuery = q.Encode()
		return au.String()
	}
	for _, cand := range candidates {
		probe := mergeQuery(base + fmt.Sprintf(cand, 1))
		data, ctype, _, err := taskFetchFn(task, probe, pageURL, 15*time.Second, 0)
		if err != nil {
			continue
		}
		var payload any
		if json.Unmarshal(data, &payload) != nil {
			continue
		}
		urls, _ := extractJSONImages(payload)
		if len(urls) == 0 {
			continue
		}
		_ = ctype
		log(fmt.Sprintf("自适应 API 识别成功：%s", probe))
		var out []imgItem
		seen := map[string]bool{}
		failStreak := 0
		for page := 1; ; page++ {
			if task != nil {
				task.waitIfPaused()
				if task.isCancelled() {
					break
				}
			}
			api := mergeQuery(base + fmt.Sprintf(cand, page))
			data, _, _, err := taskFetchFn(task, api, pageURL, 30*time.Second, 0)
			if err != nil {
				failStreak++
				if failStreak >= 10 {
					log(fmt.Sprintf("API 连续失败 %d 次，放弃采集 (%v)", failStreak, err))
					break
				}
				wait := banWaitFor(task)
				log(fmt.Sprintf("API 请求失败 (%v)，%d 秒后重试（连续失败 %d/10）", err, int(wait.Seconds()), failStreak))
				if !sleepCancellable(task, wait, "封禁等待") {
					break
				}
				page--
				continue
			}
			var payload any
			if json.Unmarshal(data, &payload) != nil {
				failStreak++
				if failStreak >= 10 {
					log("API 连续返回异常响应 10 次，放弃采集")
					break
				}
				wait := banWaitFor(task)
				log(fmt.Sprintf("API 返回异常响应，%d 秒后重试（连续失败 %d/10）", int(wait.Seconds()), failStreak))
				if !sleepCancellable(task, wait, "封禁等待") {
					break
				}
				page--
				continue
			}
			failStreak = 0
			urls, tags := extractJSONImages(payload)
			if len(urls) == 0 {
				log("API 已采完")
				break
			}
			sub, hasSub := "", false
			if len(tags) > 0 {
				sub, hasSub = u.Host+"/"+tags[0], true
			}
			var pageItems []imgItem
			for _, raw := range urls {
				abs := resolveURL(api, raw)
				if !seen[abs] {
					seen[abs] = true
					pageItems = append(pageItems, imgItem{URL: abs, Referer: pageURL, Sub: sub, HasSub: hasSub})
					if count > 0 && len(out)+len(pageItems) >= count {
						notifyFound(onFound, pageItems)
						out = append(out, pageItems...)
						return out
					}
				}
			}
			newN := notifyFound(onFound, pageItems)
			out = append(out, pageItems...)
			log(fmt.Sprintf("API 第 %d 页，累计 %d 张（本页新图 %d）", page, len(out), newN))
			if newN == 0 {
				break
			}
			if !sleepCancellable(task, 500*time.Millisecond, "") {
				break
			}
		}
		return out
	}
	return nil
}
