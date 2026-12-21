package main

// 鉴黄（NSFW 过滤）、OCR 带字删除/边缘水印裁剪、自动识别分类上传、随机 ID 文件名。
// 四组功能默认全关，配置在 config.json 的 filter 段，系统设置里可改。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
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
	"sync/atomic"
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

// 配置不完整时的明确错误：调用方若按“开启但地址为空”跳过检查会静默失效，
// 因此 filter 层统一返回可识别的错误/警告语义，设置保存与任务启动时应把
// validateFilterSettings 的结果提示给用户（调用方接线不在本文件内）。
var (
	errNSFWNotConfigured = errors.New("鉴黄已开启但 nsfw_api_url 为空，鉴黄不会生效")
	errAINotConfigured   = errors.New("AI 分类未配置完整（ai_api_url/ai_model 缺失），将归 other")
)

func validHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// validateFilterSettings 返回配置警告（空切片表示无警告）：开启了功能但
// 必填地址/模型缺失或地址非法时不再静默失效。
func validateFilterSettings(fs filterSettings) []string {
	var warnings []string
	if fs.NSFWEnabled {
		if strings.TrimSpace(fs.NSFWAPIURL) == "" {
			warnings = append(warnings, errNSFWNotConfigured.Error())
		} else if !validHTTPURL(fs.NSFWAPIURL) {
			warnings = append(warnings, "nsfw_api_url 不是有效的 http/https 地址，鉴黄不会生效: "+fs.NSFWAPIURL)
		}
		if fs.NSFWThreshold <= 0 || fs.NSFWThreshold > 1 {
			warnings = append(warnings, "nsfw_threshold 超出 (0,1]，将按默认 0.7 执行")
		}
	}
	if fs.ClassifyEnabled && (strings.TrimSpace(fs.AIAPIURL) == "" || strings.TrimSpace(fs.AIModel) == "") {
		missing := []string{}
		if strings.TrimSpace(fs.AIAPIURL) == "" {
			missing = append(missing, "ai_api_url")
		}
		if strings.TrimSpace(fs.AIModel) == "" {
			missing = append(missing, "ai_model")
		}
		warnings = append(warnings, "自动分类已开启但 "+strings.Join(missing, "/")+
			" 为空，AI 分类将归 other（按标签分类不受影响）")
	} else if fs.AIAPIURL != "" && !validHTTPURL(fs.AIAPIURL) {
		warnings = append(warnings, "ai_api_url 不是有效的 http/https 地址，AI 分类将归 other: "+fs.AIAPIURL)
	}
	return warnings
}

// sniffImageMIME 按魔数识别图片 MIME（含标准库 DetectContentType 不认的
// AVIF/HEIC/SVG/BMP/TIFF/ICO）；认不出返回 ""，不再误标 image/jpeg。
func sniffImageMIME(data []byte) string {
	switch {
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "image/jpeg"
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		switch string(data[8:12]) {
		case "avif", "avis":
			return "image/avif"
		case "heic", "heix", "hevc", "mif1", "mif2", "heim", "heis":
			return "image/heic"
		}
		return ""
	case len(data) >= 2 && string(data[:2]) == "BM":
		return "image/bmp"
	case len(data) >= 4 && (string(data[:4]) == "II*\x00" || string(data[:4]) == "MM\x00*"):
		return "image/tiff"
	case len(data) >= 4 && data[0] == 0 && data[1] == 0 && data[2] == 1 && data[3] == 0:
		return "image/x-icon"
	}
	// SVG 是文本：去 BOM/空白后以 < 开头且头部含 <svg（排除普通 HTML 页）
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if len(trimmed) > 0 && trimmed[0] == '<' {
		head := trimmed
		if len(head) > 2048 {
			head = head[:2048]
		}
		lower := strings.ToLower(string(head))
		if strings.Contains(lower, "<svg") && !strings.Contains(lower, "<html") {
			return "image/svg+xml"
		}
	}
	return ""
}

// parseImageHeaderDimensions 从文件头解析尺寸（标准库解不了的 WebP/AVIF
// 也能拿到），供 OCR 词框定位/边缘水印判定；解析不了返回 ok=false。
func parseImageHeaderDimensions(data []byte) (int, int, bool) {
	sane := func(w, h int) (int, int, bool) {
		if w > 0 && h > 0 && w <= 200000 && h <= 200000 {
			return w, h, true
		}
		return 0, 0, false
	}
	switch sniffImageMIME(data) {
	case "image/png":
		if len(data) >= 24 {
			return sane(int(binary.BigEndian.Uint32(data[16:20])), int(binary.BigEndian.Uint32(data[20:24])))
		}
	case "image/gif":
		if len(data) >= 10 {
			return sane(int(binary.LittleEndian.Uint16(data[6:8])), int(binary.LittleEndian.Uint16(data[8:10])))
		}
	case "image/bmp":
		if len(data) >= 26 {
			w := int(int32(binary.LittleEndian.Uint32(data[18:22])))
			h := int(int32(binary.LittleEndian.Uint32(data[22:26])))
			if w < 0 {
				w = -w
			}
			if h < 0 {
				h = -h
			}
			return sane(w, h)
		}
	case "image/webp":
		if len(data) >= 16 {
			switch string(data[12:16]) {
			case "VP8X": // 画布宽高-1 各 24 位小端
				if len(data) >= 30 {
					w := int(data[24]) | int(data[25])<<8 | int(data[26])<<16
					h := int(data[27]) | int(data[28])<<8 | int(data[29])<<16
					return sane(w+1, h+1)
				}
			case "VP8 ": // 有损帧头宽高各 14 位
				if len(data) >= 30 {
					return sane(int(binary.LittleEndian.Uint16(data[26:28])&0x3FFF),
						int(binary.LittleEndian.Uint16(data[28:30])&0x3FFF))
				}
			case "VP8L": // 无损帧头宽高-1 各 14 位打包
				if len(data) >= 25 {
					bits := binary.LittleEndian.Uint32(data[21:25])
					return sane(int(bits&0x3FFF)+1, int((bits>>14)&0x3FFF)+1)
				}
			}
		}
	case "image/avif", "image/heic":
		// 找 ispe 盒：size(4) "ispe"(4) version/flags(4) width(4) height(4)
		if at := bytes.Index(data, []byte("ispe")); at >= 0 && at+16 <= len(data) {
			return sane(int(binary.BigEndian.Uint32(data[at+8:at+12])),
				int(binary.BigEndian.Uint32(data[at+12:at+16])))
		}
	}
	return 0, 0, false
}

// scaleImageNearest 最近邻缩放；whiteBG 时透明像素按白底合成（JPEG/OCR 用，
// 避免透明区变黑）。nw/nh 至少为 1。
func scaleImageNearest(img image.Image, nw, nh int, whiteBG bool) *image.RGBA {
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	tmp := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		sy := b.Min.Y + y*h/nh
		for x := 0; x < nw; x++ {
			tmp.SetNRGBA(x, y, color.NRGBAModel.Convert(img.At(b.Min.X+x*w/nw, sy)).(color.NRGBA))
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	if whiteBG {
		draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
		draw.Draw(dst, dst.Bounds(), tmp, image.Point{}, draw.Over)
	} else {
		draw.Draw(dst, dst.Bounds(), tmp, image.Point{}, draw.Src)
	}
	return dst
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

// checkNSFW 把图片以 multipart 字段 image POST 到分类服务，返回分数。
// 地址为空/非法、图片为空时返回明确错误（不再静默跳过）；调用方仍可按
// 既有策略放行，但日志里能看出是配置问题而非服务故障。
func checkNSFW(ctx context.Context, apiURL string, data []byte, filename string) (map[string]float64, error) {
	apiURL = strings.TrimSpace(apiURL)
	if apiURL == "" {
		return nil, errNSFWNotConfigured
	}
	if !validHTTPURL(apiURL) {
		return nil, fmt.Errorf("nsfw_api_url 不是有效的 http/https 地址: %q", apiURL)
	}
	if len(data) == 0 {
		return nil, errors.New("鉴黄图片数据为空")
	}
	// 大图先缩放再送（与 AI 分类同口径），避免鉴黄服务因体积拒绝；
	// AVIF/SVG 等 prepareAIImage 不支持的格式保持原样由服务判定
	ct := sniffImageMIME(data)
	if ct == "image/jpeg" || ct == "image/png" || ct == "image/gif" {
		if prepared, preparedCT, prepErr := prepareAIImage(data); prepErr == nil && len(prepared) < len(data) {
			data, ct = prepared, preparedCT
			if ct == "image/jpeg" {
				filename = strings.TrimSuffix(filename, filepath.Ext(filename)) + ".jpg"
			}
		}
	}
	select {
	case nsfwSem <- struct{}{}:
		defer func() { <-nsfwSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(textproto.MIMEHeader)
	// 文件名去掉路径与引号/换行，避免破坏 multipart 头
	safeName := strings.Map(func(r rune) rune {
		if r == '"' || r == '\r' || r == '\n' || r == '/' || r == '\\' {
			return -1
		}
		return r
	}, filepath.Base(filename))
	if safeName == "" || safeName == "." {
		safeName = "image"
	}
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename="%s"`, safeName))
	if ct == "" {
		ct = "application/octet-stream"
	}
	hdr.Set("Content-Type", ct)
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
// 供把 tesseract 词框坐标按比例还原到原图。标准库解不了的 WebP/AVIF
// 从文件头解析尺寸（原图直送 tesseract，坐标即原图坐标），避免尺寸为 0
// 时边缘小水印无法判定 Keep/裁剪而被直接删除；像素过大不缩放时同样
// 返回真实尺寸。只有尺寸也解析不了时才返回 0（坐标不可用）。
func prepareOCRImageScaled(data []byte) (out []byte, origW, origH, prepW, prepH int) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		if w, h, ok := parseImageHeaderDimensions(data); ok {
			return data, w, h, w, h
		}
		if cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(data)); cfgErr == nil && cfg.Width > 0 && cfg.Height > 0 {
			return data, cfg.Width, cfg.Height, cfg.Width, cfg.Height
		}
		return data, 0, 0, 0, 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return data, 0, 0, 0, 0
	}
	if int64(w)*int64(h) > 64<<20 {
		return data, w, h, w, h // 过大不缩放（防内存爆），尺寸仍可用
	}
	longest := w
	if h > longest {
		longest = h
	}
	if longest <= 800 {
		return data, w, h, w, h
	}
	nw, nh := w*800/longest, h*800/longest
	dst := scaleImageNearest(img, nw, nh, true)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 80}); err != nil {
		return data, w, h, w, h
	}
	return buf.Bytes(), w, h, dst.Bounds().Dx(), dst.Bounds().Dy()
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

// ocrWordReliable 可靠词：置信度 >=60 且有效字符 >=2。低置信/单字多为
// 纹理误识别，不参与删除触发与裁剪判定。
func ocrWordReliable(w ocrWord) bool {
	return w.Conf >= 60 && countOCRChars(w.Text) >= 2
}

// ocrWordsCharCount 可靠词有效字数合计——删除阈值的触发口径：只有不可靠
// 词凑够字数时不删，可靠词达到阈值才触发带字删除/水印裁剪判定。
func ocrWordsCharCount(words []ocrWord) int {
	n := 0
	for _, w := range words {
		if ocrWordReliable(w) {
			n += countOCRChars(w.Text)
		}
	}
	return n
}

// ocrWordsTotalCharCount 全部词有效字数合计（仅供日志/诊断，不作删除依据）
func ocrWordsTotalCharCount(words []ocrWord) int {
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
// 不可靠词（置信度 <60 或有效字符 <2，多为纹理误识别）不参与判定、
// 裁剪范围与删除阈值字数统计（ocrWordsCharCount 只计可靠词）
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
		if !ocrWordReliable(word) {
			continue
		}
		// 词框钳制到图内（坐标缩放取整可能越界 1px）；钳制后为空的
		// 可靠词几何不可信，无法证明在边缘，按中间文字处理不裁
		left, top := word.Left, word.Top
		right, bottom := left+word.Width, top+word.Height
		if left < 0 {
			left = 0
		}
		if top < 0 {
			top = 0
		}
		if right > w {
			right = w
		}
		if bottom > h {
			bottom = h
		}
		if right <= left || bottom <= top {
			return image.Rectangle{}, watermarkCropDelete
		}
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

// watermarkCropLimits 裁剪后复检条件（0/空表示不检该项）。调用方在裁剪前
// 按大小/尺寸/方向筛过原图，裁剪后必须按同一条件复检，否则裁完可能
// 跌破最小大小、翻转方向或超出最大大小仍被保存。
type watermarkCropLimits struct {
	MinBytes, MaxBytes  int
	MinWidth, MinHeight int
	Orientation         string // landscape/portrait/square，空表示不检
	RequireSameOrient   bool   // true 时裁剪后方向必须与原图一致
}

// imageOrientationName 方向名（与任务筛选口径一致）
func imageOrientationName(w, h int) string {
	switch {
	case w > h:
		return "landscape"
	case h > w:
		return "portrait"
	default:
		return "square"
	}
}

// cropWatermarkImage 按 rect 裁剪 JPEG/PNG/GIF 并复检结果（尺寸与 rect
// 一致、格式不变、非细条）；WebP/AVIF 等标准库解不了的返回 false
// （调用方走原删除/保留逻辑）。JPEG 优先质量 100，但重编码体积超过
// 原图时逐级降质，尽量不让裁剪把文件撑大到突破大小上限。
func cropWatermarkImage(data []byte, rect image.Rectangle) ([]byte, bool) {
	return cropWatermarkImageWithLimits(data, rect, watermarkCropLimits{})
}

// cropWatermarkImageWithLimits 同 cropWatermarkImage，另按 limits 复检
// 裁剪后大小/尺寸/方向，任一不满足返回 false（不保存不合格裁剪结果）。
func cropWatermarkImageWithLimits(data []byte, rect image.Rectangle, limits watermarkCropLimits) ([]byte, bool) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png" && format != "gif") {
		return nil, false
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 64<<20 {
		return nil, false
	}
	// rect 必须完整落在图内且剩余尺寸不是细条，不再静默 Intersect 缩小
	if rect.Min.X < 0 || rect.Min.Y < 0 || rect.Max.X > cfg.Width || rect.Max.Y > cfg.Height ||
		rect.Dx() < 8 || rect.Dy() < 8 {
		return nil, false
	}
	if limits.MinWidth > 0 && rect.Dx() < limits.MinWidth {
		return nil, false
	}
	if limits.MinHeight > 0 && rect.Dy() < limits.MinHeight {
		return nil, false
	}
	orient := imageOrientationName(rect.Dx(), rect.Dy())
	if limits.Orientation != "" && orient != limits.Orientation {
		return nil, false
	}
	if limits.RequireSameOrient && orient != imageOrientationName(cfg.Width, cfg.Height) {
		return nil, false
	}

	var out []byte
	if format == "gif" {
		out, err = cropGIFImage(data, rect)
		if err != nil {
			return nil, false
		}
	} else {
		img, _, decErr := image.Decode(bytes.NewReader(data))
		if decErr != nil {
			return nil, false
		}
		dst := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
		draw.Draw(dst, dst.Bounds(), img, rect.Min.Add(img.Bounds().Min), draw.Src)
		if format == "jpeg" {
			var best []byte
			for _, q := range []int{100, 95, 90, 85, 80} {
				var buf bytes.Buffer
				if encErr := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: q}); encErr != nil {
					return nil, false
				}
				if best == nil || buf.Len() < len(best) {
					best = buf.Bytes()
				}
				if buf.Len() <= len(data) {
					best = buf.Bytes()
					break
				}
			}
			out = best
		} else {
			var buf bytes.Buffer
			enc := png.Encoder{CompressionLevel: png.BestCompression}
			if encErr := enc.Encode(&buf, dst); encErr != nil {
				return nil, false
			}
			out = buf.Bytes()
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	// 复检：编码结果尺寸/格式必须与预期一致，大小满足 limits
	outCfg, outFormat, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || outFormat != format || outCfg.Width != rect.Dx() || outCfg.Height != rect.Dy() {
		return nil, false
	}
	if limits.MinBytes > 0 && len(out) < limits.MinBytes {
		return nil, false
	}
	if limits.MaxBytes > 0 && len(out) > limits.MaxBytes {
		return nil, false
	}
	return out, true
}

// cropGIFImage 裁剪 GIF：单帧按静态图裁剪重编码；多帧要求每帧都是整幅
// 画布（子矩形帧/处置方式复杂，拒绝裁剪避免损坏动画），逐帧裁剪保留
// 帧延迟与循环次数。
func cropGIFImage(data []byte, rect image.Rectangle) ([]byte, error) {
	g, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil || len(g.Image) == 0 {
		return nil, fmt.Errorf("GIF 解码失败: %v", err)
	}
	if len(g.Image) == 1 {
		img, _, decErr := image.Decode(bytes.NewReader(data))
		if decErr != nil {
			return nil, decErr
		}
		dst := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
		draw.Draw(dst, dst.Bounds(), img, rect.Min.Add(img.Bounds().Min), draw.Src)
		var buf bytes.Buffer
		if encErr := gif.Encode(&buf, dst, &gif.Options{NumColors: 256}); encErr != nil {
			return nil, encErr
		}
		return buf.Bytes(), nil
	}
	full := image.Rect(0, 0, g.Config.Width, g.Config.Height)
	frames := make([]*image.Paletted, len(g.Image))
	for i, frame := range g.Image {
		if frame.Bounds() != full {
			return nil, fmt.Errorf("GIF 第 %d 帧不是整幅画布，不裁剪", i)
		}
		dst := image.NewPaletted(image.Rect(0, 0, rect.Dx(), rect.Dy()), frame.Palette)
		draw.Draw(dst, dst.Bounds(), frame, rect.Min, draw.Src)
		frames[i] = dst
	}
	out := &gif.GIF{
		Image:           frames,
		Delay:           g.Delay,
		LoopCount:       g.LoopCount,
		Disposal:        g.Disposal,
		Config:          image.Config{Width: rect.Dx(), Height: rect.Dy()},
		BackgroundIndex: g.BackgroundIndex,
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---------------------------------------------------------------- 分类

// parseAICategory 从模型回复里提取固定分类词，提不到返回 ""。
// 按词边界（字母/数字 token）匹配，不做子串匹配：randomly/otherworldly/
// portraits 等含分类词子串的普通词不会误分类；"not anime, scenery" 里
// 被否定的分类词跳过；{"category":"anime"}、"category: anime" 这类
// 结构化回复优先取 category/label/result 后面的分类词。
func parseAICategory(text string) string {
	tokens := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	isCategory := func(tok string) bool {
		for _, c := range classifyCategories {
			if tok == c {
				return true
			}
		}
		return false
	}
	negated := func(i int) bool {
		if i == 0 {
			return false
		}
		switch tokens[i-1] {
		case "not", "no", "never", "non":
			return true
		case "t": // isn't / aren't / doesn't 被拆成 isn/aren/doesn + t
			if i >= 2 {
				switch tokens[i-2] {
				case "isn", "aren", "doesn", "don":
					return true
				}
			}
		}
		return false
	}
	// 结构化优先：category/label/result/class 后 3 个 token 内的分类词
	for i, tok := range tokens {
		if tok != "category" && tok != "label" && tok != "result" && tok != "class" {
			continue
		}
		for j := i + 1; j < len(tokens) && j <= i+3; j++ {
			if isCategory(tokens[j]) && !negated(j) {
				return tokens[j]
			}
		}
	}
	for i, tok := range tokens {
		if isCategory(tok) && !negated(i) {
			return tok
		}
	}
	return ""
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

// AI 分类送图上限：最长边 1280、体积 4MB（base64 后约 5.3MB），大图先
// 本地缩放重编码，避免请求体过大被服务拒绝/超时与无谓 token 消耗。
const (
	aiMaxImageDimension = 1280
	aiMaxImageBytes     = 4 << 20
	aiMaxImagePixels    = 64 << 20
)

// prepareAIImage 为 AI 分类准备图片：识别真实 MIME（AVIF/SVG/HEIC/BMP/
// TIFF/ICO 等多数视觉服务不支持，明确报错归 other，不再误标 jpeg 发送）；
// JPEG/PNG/GIF 超尺寸/超体积时缩放重编码为 JPEG；WebP 无法本地解码，
// 体积合规原样发送、超限明确报错。解码失败但体积合规的 JPEG/PNG/GIF
// 原样发送，由服务端判定（保持既有行为）。
func prepareAIImage(data []byte) ([]byte, string, error) {
	if len(data) == 0 {
		return nil, "", errors.New("AI 分类图片数据为空")
	}
	mime := sniffImageMIME(data)
	switch mime {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		// 支持
	case "":
		return nil, "", errors.New("AI 分类不支持：无法识别图片格式")
	default:
		return nil, "", fmt.Errorf("AI 分类不支持 %s 图片", mime)
	}
	if mime == "image/webp" {
		if len(data) > aiMaxImageBytes {
			return nil, "", fmt.Errorf("WebP 图片 %dKB 超过 AI 分类上限 %dKB 且无法本地缩放",
				len(data)/1024, aiMaxImageBytes/1024)
		}
		return data, mime, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		if len(data) <= aiMaxImageBytes {
			return data, mime, nil
		}
		return nil, "", fmt.Errorf("图片 %dKB 超过 AI 分类上限 %dKB 且无法解码缩放",
			len(data)/1024, aiMaxImageBytes/1024)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > aiMaxImagePixels {
		return nil, "", fmt.Errorf("图片尺寸 %dx%d 过大，AI 分类跳过", cfg.Width, cfg.Height)
	}
	if cfg.Width <= aiMaxImageDimension && cfg.Height <= aiMaxImageDimension && len(data) <= aiMaxImageBytes {
		return data, mime, nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("图片解码失败，无法缩放后送 AI 分类: %v", err)
	}
	nw, nh := cfg.Width, cfg.Height
	if longest := max(nw, nh); longest > aiMaxImageDimension {
		nw = max(1, nw*aiMaxImageDimension/longest)
		nh = max(1, nh*aiMaxImageDimension/longest)
	}
	for {
		scaled := scaleImageNearest(img, nw, nh, true)
		for _, q := range []int{85, 75, 65, 55} {
			var buf bytes.Buffer
			if encErr := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: q}); encErr != nil {
				return nil, "", encErr
			}
			if buf.Len() <= aiMaxImageBytes {
				return buf.Bytes(), "image/jpeg", nil
			}
		}
		if nw <= 160 && nh <= 160 {
			return nil, "", errors.New("图片缩放后仍超过 AI 分类体积上限")
		}
		nw, nh = max(1, nw/2), max(1, nh/2)
	}
}

// aiClassify OpenAI 兼容 chat completions，图片 base64 data URL，只回一个分类词
func aiClassify(ctx context.Context, fs filterSettings, data []byte) (string, error) {
	if strings.TrimSpace(fs.AIAPIURL) == "" || strings.TrimSpace(fs.AIModel) == "" {
		return "", errAINotConfigured
	}
	if !validHTTPURL(fs.AIAPIURL) {
		return "", fmt.Errorf("ai_api_url 不是有效的 http/https 地址: %q", fs.AIAPIURL)
	}
	prepared, ct, err := prepareAIImage(data)
	if err != nil {
		return "", err
	}
	select {
	case aiSem <- struct{}{}:
		defer func() { <-aiSem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	dataURL := "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(prepared)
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

// classifyImage 只用 AI 识别；未配 AI 或失败归 other 并明确日志（不静默）；
// 返回分类与来源(ai/none)
func classifyImage(ctx context.Context, fs filterSettings, data []byte, w, h int, known bool, log func(string)) (string, string) {
	if strings.TrimSpace(fs.AIAPIURL) == "" || strings.TrimSpace(fs.AIModel) == "" {
		if log != nil {
			log(errAINotConfigured.Error() + "，归 other")
		}
		return "other", "none"
	}
	cat, err := aiClassify(ctx, fs, data)
	if err == nil {
		return cat, "ai"
	}
	if log != nil {
		log(fmt.Sprintf("AI 分类失败 (%v)，归 other", err))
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

var randomIDCounter atomic.Uint64

// randomIDGen 生成一个 6 位字母数字混合 ID（测试可替换验证冲突重试）。
// 用拒绝采样消除取模偏差（256 不是 62 的倍数，直接 %62 会让前 8 个
// 字符概率偏高）；crypto/rand 失败极罕见，退化为时间+计数器 xorshift，
// 保证仍输出合法字符且同纳秒内不重复同一序列。
var randomIDGen = func() string {
	const acceptBelow = 256 - 256%len(randomIDChars) // 248
	out := make([]byte, 0, 6)
	var buf [16]byte
	for len(out) < 6 {
		if _, err := rand.Read(buf[:]); err != nil {
			seed := uint64(time.Now().UnixNano()) ^ randomIDCounter.Add(1)*0x9E3779B97F4A7C15
			for len(out) < 6 {
				seed ^= seed << 13
				seed ^= seed >> 7
				seed ^= seed << 17
				if v := byte(seed); int(v) < acceptBelow {
					out = append(out, randomIDChars[int(v)%len(randomIDChars)])
				}
			}
			break
		}
		for _, v := range buf {
			if int(v) < acceptBelow && len(out) < 6 {
				out = append(out, randomIDChars[int(v)%len(randomIDChars)])
			}
		}
	}
	return string(out)
}

// normalizeRandomIDExt 规范扩展名：补点、去路径与非法字符（"jpg"->".jpg"，
// "../x.jpg"->".jpg"，""->""），避免生成带路径分隔符的文件名。
func normalizeRandomIDExt(ext string) string {
	ext = filepath.Base(strings.TrimSpace(ext))
	var b strings.Builder
	for _, r := range ext {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' {
			b.WriteRune(r)
		}
	}
	ext = strings.Trim(b.String(), ".")
	if ext == "" {
		return ""
	}
	// 只保留最后一段扩展名
	if at := strings.LastIndex(ext, "."); at >= 0 {
		ext = ext[at+1:]
	}
	return "." + ext
}

// randomIDName 随机 ID + 原扩展名；exists 判定冲突则换一个重试
func randomIDName(ext string, exists func(string) bool) (string, bool) {
	ext = normalizeRandomIDExt(ext)
	for attempt := 0; attempt < 100; attempt++ {
		name := randomIDGen() + ext
		if exists == nil || !exists(name) {
			return name, true
		}
	}
	return "", false
}
