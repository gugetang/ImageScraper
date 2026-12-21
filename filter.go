package main

// 鉴黄（NSFW 过滤）、OCR 带字删除/边缘水印裁剪、自动识别分类上传、随机 ID 文件名。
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
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	NSFWEnabled             bool
	NSFWAPIURL              string
	NSFWThreshold           float64
	OCREnabled              bool
	OCRMinChars             int
	WatermarkCrop           bool // 边缘水印自动裁剪（跟随 OCR，默认开）
	WatermarkCropMinPercent int  // 裁剪总量下限（占原图面积 %，默认 0，0-50；低于下限原图保留不删）
	WatermarkCropMaxPercent int  // 裁剪总量上限（占原图面积 %，默认 10，1-50）
	ClassifyEnabled         bool
	UploadPathTemplate      string
	AIAPIURL                string
	AIAPIKey                string
	AIModel                 string
	RandomIDEnabled         bool
}

func defaultFilterMap() map[string]any {
	return map[string]any{
		"nsfw_enabled":               false,
		"nsfw_api_url":               "",
		"nsfw_threshold":             0.7,
		"ocr_enabled":                false,
		"ocr_min_chars":              8,
		"watermark_crop_enabled":     true,
		"watermark_crop_min_percent": 0,
		"watermark_crop_max_percent": 10,
		"classify_enabled":           false,
		"upload_path_template":       "",
		"ai_api_url":                 "",
		"ai_api_key":                 "",
		"ai_model":                   "",
		"random_id_enabled":          false,
	}
}

func parseFilterSettings(m map[string]any) filterSettings {
	fs := filterSettings{NSFWThreshold: 0.7, OCRMinChars: 8, WatermarkCrop: true, WatermarkCropMaxPercent: 10}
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
	if v, ok := m["watermark_crop_enabled"]; ok {
		fs.WatermarkCrop = boolOf(v)
	}
	if v, ok := m["watermark_crop_max_percent"]; ok {
		if n := int(num(v)); n >= 1 && n <= 50 {
			fs.WatermarkCropMaxPercent = n
		}
	}
	if v, ok := m["watermark_crop_min_percent"]; ok {
		if n := int(num(v)); n >= 0 && n <= 50 {
			fs.WatermarkCropMinPercent = n
		}
	}
	if fs.WatermarkCropMinPercent > fs.WatermarkCropMaxPercent {
		fs.WatermarkCropMinPercent = fs.WatermarkCropMaxPercent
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
	out, _, _, _, _ := prepareOCRImageScaled(data)
	return out
}

// prepareOCRImageScaled 同 prepareOCRImage，另返回原图与送识别图尺寸，
// 供把 tesseract 词框坐标按比例还原到原图；解不了/过大时尺寸为 0（坐标不可用）
func prepareOCRImageScaled(data []byte) (out []byte, origW, origH, prepW, prepH int) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data, 0, 0, 0, 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || int64(w)*int64(h) > 64<<20 {
		return data, 0, 0, 0, 0
	}
	longest := w
	if h > longest {
		longest = h
	}
	if longest <= 800 {
		return data, w, h, w, h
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
		return data, w, h, w, h
	}
	return buf.Bytes(), w, h, nw, nh
}

// ocrWord tesseract TSV 的一个词框（坐标已还原到原图）
type ocrWord struct {
	Text                     string
	Left, Top, Width, Height int
	Conf                     float64
}

// parseOCRTSV 解析 tesseract tsv 输出，只取 level=5 的词行
func parseOCRTSV(out string) []ocrWord {
	var words []ocrWord
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) < 12 || f[0] != "5" {
			continue
		}
		text := strings.Join(f[11:], " ")
		if strings.TrimSpace(text) == "" {
			continue
		}
		atoi := func(s string) int { n, _ := strconv.Atoi(strings.TrimSpace(s)); return n }
		conf, _ := strconv.ParseFloat(strings.TrimSpace(f[10]), 64)
		words = append(words, ocrWord{
			Text: text, Left: atoi(f[6]), Top: atoi(f[7]),
			Width: atoi(f[8]), Height: atoi(f[9]), Conf: conf,
		})
	}
	return words
}

// ocrRecognize 跑 tesseract（tsv 输出）返回词框与原图尺寸；
// 无 tesseract/超时/失败返回 error（调用方放行）
func ocrRecognize(ctx context.Context, data []byte) ([]ocrWord, int, int, error) {
	select {
	case ocrSem <- struct{}{}:
		defer func() { <-ocrSem }()
	case <-ctx.Done():
		return nil, 0, 0, ctx.Err()
	}
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		return nil, 0, 0, fmt.Errorf("未找到 tesseract: %w", err)
	}
	prepared, origW, origH, prepW, prepH := prepareOCRImageScaled(data)
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(reqCtx, bin, "stdin", "stdout", "-l", "eng+chi_sim", "--psm", "11", "tsv")
	cmd.Stdin = bytes.NewReader(prepared)
	cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, 0, 0, fmt.Errorf("tesseract 失败: %v %s", err, msg)
	}
	words := parseOCRTSV(string(out))
	if origW > 0 && prepW > 0 && (origW != prepW || origH != prepH) {
		sx := float64(origW) / float64(prepW)
		sy := float64(origH) / float64(prepH)
		for i := range words {
			words[i].Left = int(float64(words[i].Left) * sx)
			words[i].Width = int(float64(words[i].Width) * sx)
			words[i].Top = int(float64(words[i].Top) * sy)
			words[i].Height = int(float64(words[i].Height) * sy)
		}
	}
	return words, origW, origH, nil
}

// ocrWordsCharCount 词框有效字数合计（与 countOCRChars 同口径）
func ocrWordsCharCount(words []ocrWord) int {
	n := 0
	for _, w := range words {
		n += countOCRChars(w.Text)
	}
	return n
}

// ocrCharCount 跑 tesseract 识别并返回有效字数；无 tesseract/超时/失败返回 error（调用方放行）
func ocrCharCount(ctx context.Context, data []byte) (int, error) {
	words, _, _, err := ocrRecognize(ctx, data)
	if err != nil {
		return 0, err
	}
	return ocrWordsCharCount(words), nil
}

// watermarkCropDecision 边缘水印判定结果
type watermarkCropDecision int

const (
	watermarkCropDelete watermarkCropDecision = iota // 不裁，走带字删除
	watermarkCropKeep                                // 裁剪比例低于下限，水印太小，原图保留不删
	watermarkCropDo                                  // 裁掉边缘保留图片
)

// watermarkCropRect 边缘水印判定：可靠文字全部落在边缘带（上/下各 8% 高、
// 左/右各 8% 宽）内时返回应保留的裁剪矩形（裁到文字框外留 2px 余量）；
// 裁剪总量（面积）比例 < 下限（minPercent%，默认 0）返回 Keep（原图保留），
// 下限 ≤ 比例 ≤ 上限（maxPercent%，默认 10）返回 Do（裁剪），
// 比例 > 上限、字数不足或任一可靠文字在中间区域返回 Delete（带字删除）。
// 不可靠词（置信度 <60 或有效字符 <2，多为纹理误识别）不参与判定与裁剪范围，
// 但字数统计（删除阈值）仍按全部词计算，口径不变
func watermarkCropRect(words []ocrWord, w, h, minChars, minPercent, maxPercent int) (image.Rectangle, watermarkCropDecision) {
	if w <= 0 || h <= 0 || !ocrBlocked(ocrWordsCharCount(words), minChars) {
		return image.Rectangle{}, watermarkCropDelete
	}
	bandX := float64(w) * 0.08
	bandY := float64(h) * 0.08
	cropTop, cropBottom, cropLeft, cropRight := 0, 0, 0, 0
	for _, word := range words {
		// 忽略不可靠词：纹理误识别常为低置信度或单字，不应否决边缘裁剪，
		// 也不应扩大裁剪范围；真水印词通常置信度高且多字
		if countOCRChars(word.Text) < 2 || word.Conf < 60 {
			continue
		}
		left, top := word.Left, word.Top
		right, bottom := left+word.Width, top+word.Height
		// 候选边：词框整体落在该边边缘带内；选裁剪比例最小的一边
		type cand struct {
			side   int // 0上 1下 2左 3右
			extent int
			frac   float64
		}
		var cands []cand
		if float64(bottom) <= bandY {
			cands = append(cands, cand{0, bottom + 2, float64(bottom) / float64(h)})
		}
		if float64(top) >= float64(h)-bandY {
			cands = append(cands, cand{1, h - top + 2, float64(h-top) / float64(h)})
		}
		if float64(right) <= bandX {
			cands = append(cands, cand{2, right + 2, float64(right) / float64(w)})
		}
		if float64(left) >= float64(w)-bandX {
			cands = append(cands, cand{3, w - left + 2, float64(w-left) / float64(w)})
		}
		if len(cands) == 0 {
			return image.Rectangle{}, watermarkCropDelete // 中间区域有文字，不裁
		}
		best := cands[0]
		for _, c := range cands[1:] {
			if c.frac < best.frac {
				best = c
			}
		}
		switch best.side {
		case 0:
			if best.extent > cropTop {
				cropTop = best.extent
			}
		case 1:
			if best.extent > cropBottom {
				cropBottom = best.extent
			}
		case 2:
			if best.extent > cropLeft {
				cropLeft = best.extent
			}
		case 3:
			if best.extent > cropRight {
				cropRight = best.extent
			}
		}
	}
	if cropTop == 0 && cropBottom == 0 && cropLeft == 0 && cropRight == 0 {
		return image.Rectangle{}, watermarkCropDelete
	}
	rect := image.Rect(cropLeft, cropTop, w-cropRight, h-cropBottom)
	if rect.Dx() <= 0 || rect.Dy() <= 0 {
		return image.Rectangle{}, watermarkCropDelete
	}
	// 安全边界：裁剪总量（面积）低于下限原图保留（水印太小不值得裁、也不删），
	// 超过上限不裁走删除，避免误裁主体
	if maxPercent < 1 || maxPercent > 50 {
		maxPercent = 10
	}
	if minPercent < 0 {
		minPercent = 0
	}
	if minPercent > maxPercent {
		minPercent = maxPercent
	}
	origArea := float64(w) * float64(h)
	ratio := (origArea - float64(rect.Dx())*float64(rect.Dy())) / origArea
	if ratio < float64(minPercent)/100 {
		return rect, watermarkCropKeep
	}
	if ratio > float64(maxPercent)/100 {
		return image.Rectangle{}, watermarkCropDelete
	}
	return rect, watermarkCropDo
}

// cropWatermarkImage 按 rect 裁剪 JPEG/PNG：JPEG 质量 100 重编码，PNG 原样编码；
// WebP/AVIF/GIF 等标准库解不了的返回 false（调用方走原删除/保留逻辑）
func cropWatermarkImage(data []byte, rect image.Rectangle) ([]byte, bool) {
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") {
		return nil, false
	}
	b := img.Bounds()
	if int64(b.Dx())*int64(b.Dy()) > 64<<20 {
		return nil, false
	}
	rect = rect.Add(b.Min).Intersect(b)
	if rect.Dx() <= 0 || rect.Dy() <= 0 {
		return nil, false
	}
	dst := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	draw.Draw(dst, dst.Bounds(), img, rect.Min, draw.Src)
	var buf bytes.Buffer
	if format == "jpeg" {
		if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 100}); err != nil {
			return nil, false
		}
	} else {
		if err := png.Encode(&buf, dst); err != nil {
			return nil, false
		}
	}
	return buf.Bytes(), true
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

// tagModeCategoryTag 按标签分类：category=该图标签路径（A级/B级，单级时即标签名），
// tag=图集名（无图集时来源站主名）；上传路径 remote_dir/A级/B级/xx图集，与本地
// 文件夹层级一致。单级标签保持旧口径 remote_dir/{标签}/{网站}/[{图集名}/]。
func tagModeCategoryTag(item imgItem, sub string, hasSub bool) (string, string) {
	if hasSub && sub != "" {
		parts := strings.Split(filepath.ToSlash(sub), "/")
		if len(parts) > 2 { // host/A级/B级[/…]
			category := strings.Join(parts[1:], "/")
			if item.Album != "" {
				return category, item.Album
			}
			return category, displayHostMain(parts[0])
		}
	}
	category := tagForItem(item, sub, hasSub)
	tag := "other"
	if u, err := url.Parse(item.URL); err == nil && u.Host != "" {
		tag = displayHostMain(u.Host)
	}
	if item.Album != "" {
		tag += "/" + item.Album // 分类/图集名分组同步到上传路径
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
