package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// deepCopyJSONValue 深拷贝 JSON 形态的 map/slice，避免持久化/接口编码时与运行中写入共享引用。
func deepCopyJSONValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = deepCopyJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = deepCopyJSONValue(val)
		}
		return out
	case []string:
		return append([]string(nil), t...)
	case []map[string]any:
		out := make([]map[string]any, len(t))
		for i, val := range t {
			out[i] = deepCopyMap(val)
		}
		return out
	case map[string]int:
		out := make(map[string]int, len(t))
		for k, val := range t {
			out[k] = val
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(t))
		for k, val := range t {
			out[k] = val
		}
		return out
	default:
		return v
	}
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	return deepCopyJSONValue(m).(map[string]any)
}

// boundedIntFromFloat 把 JSON 数字安全转 int：NaN/Inf/超大值钳制到上限，负数归 0。
// 旧实现 int(1e100) 在 Go 中结果未定义（常见为最小 int），随后被当成 0=不限制。
func boundedIntFromFloat(f float64, max int) int {
	if math.IsNaN(f) || f <= 0 {
		return 0
	}
	if math.IsInf(f, 1) || f > float64(max) {
		return max
	}
	return int(f)
}

func boundedInt(v any, max int) int { return boundedIntFromFloat(num(v), max) }

// canonicalSaveRoot 统一保存根的绝对/符号链接形态，索引与删除共用同一键。
func canonicalSaveRoot(root string) string {
	if strings.TrimSpace(root) == "" {
		root = defaultSaveDir()
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = filepath.Clean(root)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	// 目录尚不存在时解析最近的已存在父目录，再拼回剩余部分。
	parent := abs
	var rest []string
	for {
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		rest = append([]string{filepath.Base(parent)}, rest...)
		parent = next
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			parts := append([]string{resolved}, rest...)
			return filepath.Join(parts...)
		}
	}
	return abs
}

// safeRelPath 清洗相对路径并拒绝绝对路径、..、点文件/点目录与空分量。
func safeRelPath(rel string) (string, bool) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if rel == "" || strings.HasPrefix(rel, "/") {
		return "", false
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return "", false
	}
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") {
			return "", false
		}
	}
	return clean, true
}

// safeJoinWithin 把 rel 拼到 root 内并做包含校验；rel 必须已是安全相对路径。
func safeJoinWithin(root, rel string) (string, bool) {
	clean, ok := safeRelPath(rel)
	if !ok {
		return "", false
	}
	rootAbs := canonicalSaveRoot(root)
	full := filepath.Join(rootAbs, filepath.FromSlash(clean))
	if full != rootAbs && !strings.HasPrefix(full, rootAbs+string(os.PathSeparator)) {
		return "", false
	}
	return full, true
}

// sanitizeRelDir 把 sub/album 等目录分量清洗成保存根内的相对目录。
// 每个分量都过 cleanTag，..、绝对路径、盘符与控制字符不能逃逸；
// host 形态（example.com）保留点号，cleanTag 不会去掉中间点。
func sanitizeRelDir(dir string) string {
	dir = strings.ReplaceAll(strings.TrimSpace(dir), "\\", "/")
	var parts []string
	for _, part := range strings.Split(dir, "/") {
		part = strings.TrimSpace(part)
		if part == "" || part == "." || part == ".." {
			continue
		}
		// 去掉 Windows 盘符/UNC 残留
		part = strings.TrimSuffix(part, ":")
		cleaned := cleanDirComponent(part)
		if cleaned == "" || cleaned == "." || cleaned == ".." {
			continue
		}
		parts = append(parts, cleaned)
	}
	return strings.Join(parts, "/")
}

// cleanDirComponent 清洗目录分量但保留空格（图集名含空格是既有目录形态），
// 只去掉路径分隔/Windows 非法字符与控制字符。
func cleanDirComponent(part string) string {
	var b strings.Builder
	for _, r := range part {
		if r < 0x20 || strings.ContainsRune(`<>:"/\|?*`, r) {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	out = strings.Trim(out, ".")
	return strings.TrimSpace(out)
}

func sanitizePathComponent(name string) string {
	return sanitizeRelDir(name)
}

// atomicWriteFile 原子写 + fsync 文件与目录，降低掉电/磁盘满时静默回退旧状态的概率。
func atomicWriteFile(filename string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(filename)
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filename); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// normalizeHostKey 同站比较键：小写、去尾点、去 www、去默认端口。
func normalizeHostKey(scheme, host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(host, ".")
	if h, p, err := net.SplitHostPort(host); err == nil {
		host = h
		if !((scheme == "https" && p == "443") || (scheme == "http" && p == "80")) {
			host = net.JoinHostPort(host, p)
		}
	}
	host = strings.TrimPrefix(host, "www.")
	return host
}

func sameSiteURL(a, b string) bool {
	au, err1 := url.Parse(a)
	bu, err2 := url.Parse(b)
	if err1 != nil || err2 != nil || au.Host == "" || bu.Host == "" {
		return false
	}
	return normalizeHostKey(au.Scheme, au.Host) == normalizeHostKey(bu.Scheme, bu.Host)
}

var trackingQueryKeys = map[string]bool{
	"fbclid": true, "gclid": true, "dclid": true, "msclkid": true,
	"mc_cid": true, "mc_eid": true, "igshid": true, "spm": true,
	"ref_src": true, "_ga": true,
}

// canonicalPageURL 页面去重键：scheme/www/默认端口/尾斜杠/跟踪参数/片段差异视为同一页。
// 只作去重键，不改变实际抓取 URL（首次出现的原 URL 负责抓取）。
func canonicalPageURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.TrimSpace(raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return strings.TrimSpace(raw)
	}
	host := normalizeHostKey(scheme, u.Host)
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	q := u.Query()
	for k := range q {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "utm_") || trackingQueryKeys[lk] {
			delete(q, k)
		}
	}
	// 查询参数排序后编码，保证顺序差异不重复
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var pairs []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			pairs = append(pairs, url.QueryEscape(k)+"="+url.QueryEscape(v))
		}
	}
	out := "https://" + host + p
	if len(pairs) > 0 {
		out += "?" + strings.Join(pairs, "&")
	}
	return out
}

// looksLikeNonstandardIP 识别 inet_aton 式非标准 IP（单整数、十六进制、八进制、
// 少段形式如 127.1），这类主机名在部分解析器/代理端会被当 IP，必须拒绝。
func looksLikeNonstandardIP(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || net.ParseIP(h) != nil {
		return false
	}
	if strings.HasPrefix(h, "0x") {
		_, err := strconv.ParseUint(h[2:], 16, 64)
		return err == nil
	}
	parts := strings.Split(h, ".")
	if len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if strings.HasPrefix(p, "0x") {
			if _, err := strconv.ParseUint(p[2:], 16, 64); err != nil {
				return false
			}
			continue
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

type cookieJarCtxKey struct{}

func contextWithCookieJar(ctx context.Context, jar http.CookieJar) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if jar == nil {
		jar, _ = cookiejar.New(nil)
	}
	return context.WithValue(ctx, cookieJarCtxKey{}, jar)
}

func cookieJarFromContext(ctx context.Context) http.CookieJar {
	if ctx != nil {
		if jar, ok := ctx.Value(cookieJarCtxKey{}).(http.CookieJar); ok && jar != nil {
			return jar
		}
	}
	jar, _ := cookiejar.New(nil)
	return jar
}

// trustedProxyNets 显式可信代理（环境变量 IMAGE_SCRAPER_TRUSTED_PROXIES，
// 逗号分隔 IP/CIDR；或 config Extra trusted_proxies 字符串/数组）。
// 未配置时一律不信任 X-Forwarded-For / X-Forwarded-Proto。
func trustedProxyNets() []*net.IPNet {
	var raw []string
	if v := strings.TrimSpace(os.Getenv("IMAGE_SCRAPER_TRUSTED_PROXIES")); v != "" {
		raw = append(raw, strings.Split(v, ",")...)
	}
	cfgMu.RLock()
	if cfg != nil && cfg.Extra != nil {
		if data, ok := cfg.Extra["trusted_proxies"]; ok {
			var s string
			if json.Unmarshal(data, &s) == nil && s != "" {
				raw = append(raw, strings.Split(s, ",")...)
			} else {
				var arr []string
				if json.Unmarshal(data, &arr) == nil {
					raw = append(raw, arr...)
				}
			}
		}
	}
	cfgMu.RUnlock()
	var nets []*net.IPNet
	for _, item := range raw {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, n, err := net.ParseCIDR(item); err == nil {
			nets = append(nets, n)
			continue
		}
		if ip := net.ParseIP(item); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return nets
}

func isTrustedProxyIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, n := range trustedProxyNets() {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

// clientIPFromRequest 默认只信 RemoteAddr；直连 peer 是显式可信代理时才解析
// X-Forwarded-For，并从右向左剥离可信跳，取第一个非可信 IP。
func clientIPFromRequest(r *http.Request) string {
	peer := remoteIP(r)
	peerIP := net.ParseIP(peer)
	if peerIP == nil || !isTrustedProxyIP(peerIP) {
		return peer
	}
	xff := r.Header.Get("X-Forwarded-For")
	if strings.TrimSpace(xff) == "" {
		return peer
	}
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		ipStr := strings.TrimSpace(parts[i])
		ip := net.ParseIP(ipStr)
		if ip == nil {
			return peer
		}
		if !isTrustedProxyIP(ip) {
			return ipStr
		}
	}
	return peer
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	peerIP := net.ParseIP(remoteIP(r))
	if peerIP == nil || !isTrustedProxyIP(peerIP) {
		return false
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

var errConfigCorrupt = fmt.Errorf("配置文件损坏或不可读，已拒绝开放注册并禁止覆盖原配置")
