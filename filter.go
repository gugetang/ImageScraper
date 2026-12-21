package main

// 鉴黄（NSFW 过滤）、OCR 带字删除、自动识别分类上传、随机 ID 文件名。
// 四组功能默认全关，配置在 config.json 的 filter 段，系统设置里可改。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// classifyCategories 自动分类的固定分类（与 picapi 九分类一致）
var classifyCategories = []string{
	"random", "beauty", "scenery", "portrait", "anime",
	"wallpaper", "nature", "cosplay", "other",
}

type filterSettings struct {
	NSFWEnabled        bool
	NSFWAPIURL         string
	NSFWThreshold      float64
	OCREnabled         bool
	OCRMinChars        int
	ClassifyEnabled    bool
	UploadPathTemplate string
	AIAPIURL           string
	AIAPIKey           string
	AIModel            string
	RandomIDEnabled    bool
}

func defaultFilterMap() map[string]any {
	return map[string]any{
		"nsfw_enabled":         false,
		"nsfw_api_url":         "",
		"nsfw_threshold":       0.7,
		"ocr_enabled":          false,
		"ocr_min_chars":        8,
		"classify_enabled":     false,
		"upload_path_template": "",
		"ai_api_url":           "",
		"ai_api_key":           "",
		"ai_model":             "",
		"random_id_enabled":    false,
	}
}

func parseFilterSettings(m map[string]any) filterSettings {
	fs := filterSettings{NSFWThreshold: 0.7, OCRMinChars: 8}
	if m == nil {
		return fs
	}
	fs.NSFWEnabled = boolOf(m["nsfw_enabled"])
	fs.NSFWAPIURL = strings.TrimSpace(str(m["nsfw_api_url"]))
	if v, ok := m["nsfw_threshold"]; ok {
		if t := num(v); t > 0 && t <= 1 {
			fs.NSFWThreshold = t
		}
	}
	fs.OCREnabled = boolOf(m["ocr_enabled"])
	if v, ok := m["ocr_min_chars"]; ok {
		if n := int(num(v)); n >= 1 && n <= 1000 {
			fs.OCRMinChars = n
		}
	}
	fs.ClassifyEnabled = boolOf(m["classify_enabled"])
	fs.UploadPathTemplate = strings.TrimSpace(str(m["upload_path_template"]))
	fs.AIAPIURL = strings.TrimSpace(str(m["ai_api_url"]))
	fs.AIAPIKey = strings.TrimSpace(str(m["ai_api_key"]))
	fs.AIModel = strings.TrimSpace(str(m["ai_model"]))
	fs.RandomIDEnabled = boolOf(m["random_id_enabled"])
	return fs
}

// ---------------------------------------------------------------- 鉴黄

// nsfwBlocked porn+hentai >= 阈值判露点；sexy 不计入（泳装/比基尼保留）
func nsfwBlocked(scores map[string]float64, threshold float64) bool {
	if threshold <= 0 || threshold > 1 {
		threshold = 0.7
	}
	return scores["porn"]+scores["hentai"] >= threshold
}

// parseNSFWScores 兼容扁平 {porn:0.1,...} 与嵌套 {scores|data|result:{...}}
func parseNSFWScores(body []byte) (map[string]float64, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	collect := func(m map[string]any) map[string]float64 {
		out := map[string]float64{}
		for _, k := range []string{"porn", "hentai", "sexy", "neutral", "drawing"} {
			if v, ok := m[k]; ok {
				out[k] = num(v)
			}
		}
		return out
	}
	if s := collect(raw); len(s) > 0 {
		return s, nil
	}
	for _, key := range []string{"scores", "data", "result", "predictions"} {
		if sub, ok := raw[key].(map[string]any); ok {
			if s := collect(sub); len(s) > 0 {
				return s, nil
			}
		}
	}
	return nil, fmt.Errorf("响应里没有 porn/hentai 等分数")
}

// 鉴黄请求限并发，避免打满分类服务；超时/失败由调用方放行
var nsfwSem = make(chan struct{}, 4)

var nsfwHTTPClient = &http.Client{Timeout: 15 * time.Second}

// checkNSFW 把图片以 multipart 字段 image POST 到分类服务，返回分数
func checkNSFW(ctx context.Context, apiURL string, data []byte, filename string) (map[string]float64, error) {
	select {
	case nsfwSem <- struct{}{}:
		defer func() { <-nsfwSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename="%s"`, filename))
	if ct := http.DetectContentType(data); strings.HasPrefix(ct, "image/") {
		hdr.Set("Content-Type", ct)
	}
	part, err := mw.CreatePart(hdr)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, apiURL, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := nsfwHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("鉴黄服务 HTTP %d", resp.StatusCode)
	}
	return parseNSFWScores(body)
}

// ---------------------------------------------------------------- OCR 带字删除

// OCR 限并发 2（tesseract 吃 CPU）；超时/失败/无 tesseract 由调用方放行
var ocrSem = make(chan struct{}, 2)

// countOCRChars 统计识别文本里字母/数字字符数（汉字/假名/谚文都是 Letter），标点空格不计
func countOCRChars(text string) int {
	n := 0
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

// ocrBlocked 识别字数 >= 最小字数判定带字/水印
func ocrBlocked(count, minChars int) bool {
	if minChars < 1 || minChars > 1000 {
		minChars = 8
	}
	return count >= minChars
}

// prepareOCRImage jpg/png 先缩到最长边 800 再喂 tesseract（省算力，与原流水线一致）；
// webp/avif/gif 等标准库解不了的原样返回，tesseract 识别不了时调用方放行
func prepareOCRImage(data []byte) []byte {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || int64(w)*int64(h) > 64<<20 {
		return data
	}
	longest := w
	if h > longest {
		longest = h
	}
	if longest <= 800 {
		return data
	}
	nw, nh := w*800/longest, h*800/longest
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		sy := b.Min.Y + y*h/nh
		for x := 0; x < nw; x++ {
			dst.Set(x, y, color.RGBAModel.Convert(img.At(b.Min.X+x*w/nw, sy)))
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 80}); err != nil {
		return data
	}
	return buf.Bytes()
}

// ocrCharCount 跑 tesseract 识别并返回有效字数；无 tesseract/超时/失败返回 error（调用方放行）
func ocrCharCount(ctx context.Context, data []byte) (int, error) {
	select {
	case ocrSem <- struct{}{}:
		defer func() { <-ocrSem }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		return 0, fmt.Errorf("未找到 tesseract: %w", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(reqCtx, bin, "stdin", "stdout", "-l", "eng+chi_sim", "--psm", "11")
	cmd.Stdin = bytes.NewReader(prepareOCRImage(data))
	cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return 0, fmt.Errorf("tesseract 失败: %v %s", err, msg)
	}
	return countOCRChars(string(out)), nil
}

// ---------------------------------------------------------------- 分类

// parseAICategory 从模型回复里提取固定分类词，提不到返回 ""
func parseAICategory(text string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	for _, c := range classifyCategories {
		if text == c {
			return c
		}
	}
	// 回复带多余文字时找第一个出现的分类词
	best, bestAt := "", -1
	for _, c := range classifyCategories {
		if at := strings.Index(text, c); at >= 0 && (bestAt < 0 || at < bestAt) {
			best, bestAt = c, at
		}
	}
	return best
}

var aiHTTPClient = &http.Client{Timeout: 30 * time.Second}
var aiSem = make(chan struct{}, 2)

// aiChatURL ai_api_url 可填完整 chat/completions 地址，也可填 .../v1 基础地址
func aiChatURL(apiURL string) string {
	u := strings.TrimSuffix(strings.TrimSpace(apiURL), "/")
	if strings.HasSuffix(u, "/chat/completions") {
		return u
	}
	return u + "/chat/completions"
}

// aiClassify OpenAI 兼容 chat completions，图片 base64 data URL，只回一个分类词
func aiClassify(ctx context.Context, fs filterSettings, data []byte) (string, error) {
	select {
	case aiSem <- struct{}{}:
		defer func() { <-aiSem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	ct := http.DetectContentType(data)
	if !strings.HasPrefix(ct, "image/") {
		ct = "image/jpeg"
	}
	dataURL := "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data)
	payload := map[string]any{
		"model":       fs.AIModel,
		"temperature": 0,
		"max_tokens":  16,
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": "Classify this image into exactly one of these categories: " +
					strings.Join(classifyCategories, ", ") +
					". Reply with only the single category word, nothing else."},
				{"type": "image_url", "image_url": map[string]any{"url": dataURL}},
			},
		}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, aiChatURL(fs.AIAPIURL), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if fs.AIAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+fs.AIAPIKey)
	}
	resp, err := aiHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("AI 服务 HTTP %d", resp.StatusCode)
	}
	return parseAIResponse(respBody)
}

// parseAIResponse 解析 chat completions 响应并提取分类词
func parseAIResponse(body []byte) (string, error) {
	var raw struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", err
	}
	if len(raw.Choices) == 0 {
		return "", fmt.Errorf("AI 响应没有 choices")
	}
	content := raw.Choices[0].Message.Content
	var text string
	if err := json.Unmarshal(content, &text); err != nil {
		// content 为分段数组 [{type:text,text:...}]
		var parts []struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(content, &parts); err != nil {
			return "", fmt.Errorf("AI 响应 content 格式不认识")
		}
		var sb strings.Builder
		for _, p := range parts {
			sb.WriteString(p.Text)
		}
		text = sb.String()
	}
	if cat := parseAICategory(text); cat != "" {
		return cat, nil
	}
	return "", fmt.Errorf("AI 回复不是固定分类: %q", strings.TrimSpace(text))
}

// classifyImage 只用 AI 识别；未配 AI 或失败归 other；返回分类与来源(ai/none)
func classifyImage(ctx context.Context, fs filterSettings, data []byte, w, h int, known bool, log func(string)) (string, string) {
	if fs.AIAPIURL != "" && fs.AIModel != "" {
		cat, err := aiClassify(ctx, fs, data)
		if err == nil {
			return cat, "ai"
		}
		if log != nil {
			log(fmt.Sprintf("AI 分类失败 (%v)，归 other", err))
		}
	}
	return "other", "none"
}

// tagForItem 该图所属标签：子目录 host/标签 取标签段；只有 host 取主名；
// 无子目录用图片 URL 的 host 主名；分类子目录（无点）本身作标签
func tagForItem(item imgItem, sub string, hasSub bool) string {
	if hasSub && sub != "" {
		parts := strings.Split(filepath.ToSlash(sub), "/")
		last := parts[len(parts)-1]
		if len(parts) > 1 {
			return last
		}
		if strings.Contains(last, ".") {
			return displayHostMain(last)
		}
		return last
	}
	if u, err := url.Parse(item.URL); err == nil && u.Host != "" {
		return displayHostMain(u.Host)
	}
	return "other"
}

// normalizeClassifyMode 分类模式：只接受 keyword/tag，缺失/非法默认 keyword（按关键词）
func normalizeClassifyMode(m string) string {
	if m == "tag" {
		return "tag"
	}
	return "keyword"
}

// tagModeCategoryTag 按标签分类：category=该图标签（网址图一级标签/关键词图关键词名），
// tag=来源站主名；上传路径 remote_dir/{标签}/{网站}/
func tagModeCategoryTag(item imgItem, sub string, hasSub bool) (string, string) {
	category := tagForItem(item, sub, hasSub)
	tag := "other"
	if u, err := url.Parse(item.URL); err == nil && u.Host != "" {
		tag = displayHostMain(u.Host)
	}
	return category, tag
}

// classifyRemoteDir 自动分类上传目录：默认 remote_dir/{category}/{tag}；
// 配了 upload_path_template 则替换 {remote_dir}/{category}/{tag}/{host} 占位符
func classifyRemoteDir(fs filterSettings, remoteBase, category, tag, host string) string {
	remoteBase = strings.TrimSuffix(remoteBase, "/")
	if fs.UploadPathTemplate != "" {
		r := strings.NewReplacer(
			"{remote_dir}", remoteBase,
			"{category}", category,
			"{tag}", tag,
			"{host}", host,
		)
		return strings.TrimSuffix(r.Replace(fs.UploadPathTemplate), "/")
	}
	return remoteBase + "/" + category + "/" + tag
}

// ---------------------------------------------------------------- 随机 ID

const randomIDChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// randomIDGen 生成一个 6 位字母数字混合 ID（测试可替换验证冲突重试）
var randomIDGen = func() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败极罕见，退化为时间种子
		n := time.Now().UnixNano()
		for i := range b {
			b[i] = randomIDChars[int(n)%len(randomIDChars)]
			n /= int64(len(randomIDChars))
		}
		return string(b[:])
	}
	for i, v := range b {
		b[i] = randomIDChars[int(v)%len(randomIDChars)]
	}
	return string(b[:])
}

// randomIDName 随机 ID + 原扩展名；exists 判定冲突则换一个重试
func randomIDName(ext string, exists func(string) bool) (string, bool) {
	for attempt := 0; attempt < 100; attempt++ {
		name := randomIDGen() + ext
		if exists == nil || !exists(name) {
			return name, true
		}
	}
	return "", false
}
