package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestNSFWBlocked(t *testing.T) {
	cases := []struct {
		scores map[string]float64
		want   bool
	}{
		{map[string]float64{"porn": 0.7}, true},                     // 边界：等于阈值删
		{map[string]float64{"porn": 0.69}, false},                   // 低于阈值放行
		{map[string]float64{"porn": 0.4, "hentai": 0.3}, true},      // 两项相加到阈值
		{map[string]float64{"porn": 0.4, "hentai": 0.29}, false},    //
		{map[string]float64{"sexy": 0.99, "porn": 0.1}, false},      // sexy 不计入，泳装保留
		{map[string]float64{"neutral": 0.9, "drawing": 0.1}, false}, //
		{map[string]float64{"hentai": 0.95}, true},                  //
	}
	for i, c := range cases {
		if got := nsfwBlocked(c.scores, 0.7); got != c.want {
			t.Errorf("case %d: nsfwBlocked(%v,0.7)=%v want %v", i, c.scores, got, c.want)
		}
	}
	if !nsfwBlocked(map[string]float64{"porn": 0.5}, 0.5) {
		t.Error("自定义阈值边界应删")
	}
}

func TestParseNSFWScores(t *testing.T) {
	s, err := parseNSFWScores([]byte(`{"porn":0.8,"hentai":0.1,"sexy":0.05,"neutral":0.05}`))
	if err != nil || s["porn"] != 0.8 {
		t.Fatalf("扁平格式: %v %v", s, err)
	}
	s, err = parseNSFWScores([]byte(`{"scores":{"porn":0.2,"hentai":0.6}}`))
	if err != nil || s["hentai"] != 0.6 {
		t.Fatalf("嵌套格式: %v %v", s, err)
	}
	if _, err = parseNSFWScores([]byte(`{"ok":true}`)); err == nil {
		t.Error("无分数应报错（调用方放行）")
	}
}

func TestCheckNSFWMocksServer(t *testing.T) {
	var gotField string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _, err := r.FormFile("image")
		if err != nil {
			t.Errorf("multipart 字段应为 image: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		gotField = "image"
		data, _ := io.ReadAll(f)
		if len(data) == 0 {
			t.Error("图片内容为空")
		}
		_ = json.NewEncoder(w).Encode(map[string]float64{"porn": 0.9, "sexy": 0.1})
	}))
	defer srv.Close()
	scores, err := checkNSFW(context.Background(), srv.URL, []byte("\xff\xd8\xff\xe0fakejpeg"), "a.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if gotField != "image" || !nsfwBlocked(scores, 0.7) {
		t.Fatalf("scores=%v field=%s", scores, gotField)
	}
	// 服务 500 时报错，调用方放行
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	defer bad.Close()
	if _, err := checkNSFW(context.Background(), bad.URL, []byte("x"), "a.jpg"); err == nil {
		t.Error("HTTP 500 应报错")
	}
}

func TestParseAIResponse(t *testing.T) {
	cat, err := parseAIResponse([]byte(`{"choices":[{"message":{"content":"anime"}}]}`))
	if err != nil || cat != "anime" {
		t.Fatalf("纯词: %s %v", cat, err)
	}
	cat, err = parseAIResponse([]byte(`{"choices":[{"message":{"content":"The category is Beauty."}}]}`))
	if err != nil || cat != "beauty" {
		t.Fatalf("带多余文字: %s %v", cat, err)
	}
	cat, err = parseAIResponse([]byte(`{"choices":[{"message":{"content":[{"type":"text","text":"wallpaper"}]}}]}`))
	if err != nil || cat != "wallpaper" {
		t.Fatalf("分段 content: %s %v", cat, err)
	}
	if _, err = parseAIResponse([]byte(`{"choices":[{"message":{"content":"unknown-thing"}}]}`)); err == nil {
		t.Error("非固定分类应报错")
	}
	if _, err = parseAIResponse([]byte(`{"choices":[]}`)); err == nil {
		t.Error("无 choices 应报错")
	}
}

func TestAIClassifyMock(t *testing.T) {
	var gotAuth, gotModel string
	var gotImage bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Content []struct {
					Type     string `json:"type"`
					ImageURL struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		for _, m := range body.Messages {
			for _, c := range m.Content {
				if c.Type == "image_url" && strings.HasPrefix(c.ImageURL.URL, "data:image/") {
					gotImage = true
				}
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"scenery"}}]}`))
	}))
	defer srv.Close()
	fs := filterSettings{AIAPIURL: srv.URL + "/v1", AIAPIKey: "test-key", AIModel: "vision-x"}
	cat, err := aiClassify(context.Background(), fs, []byte("\xff\xd8\xff\xe0fake"))
	if err != nil || cat != "scenery" {
		t.Fatalf("cat=%s err=%v", cat, err)
	}
	if gotAuth != "Bearer test-key" || gotModel != "vision-x" || !gotImage {
		t.Fatalf("auth=%q model=%q image=%v", gotAuth, gotModel, gotImage)
	}
	// AI 失败时 classifyImage 归 other
	fs.AIAPIURL = srv.URL + "/v1"
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	defer bad.Close()
	fs.AIAPIURL = bad.URL
	cat, source := classifyImage(context.Background(), fs, []byte("x"), 1080, 1920, true, nil)
	if cat != "other" || source != "none" {
		t.Fatalf("AI 失败应归 other: %s %s", cat, source)
	}
}

var randomIDRe = regexp.MustCompile(`^[A-Za-z0-9]{6}\.jpg$`)

func TestRandomIDName(t *testing.T) {
	for i := 0; i < 50; i++ {
		name, ok := randomIDName(".jpg", nil)
		if !ok || !randomIDRe.MatchString(name) {
			t.Fatalf("随机 ID 格式不对: %s", name)
		}
	}
	// 冲突重试：前两次撞名，第三次成功
	old := randomIDGen
	defer func() { randomIDGen = old }()
	seq := []string{"abc123", "abc123", "xyz789"}
	i := 0
	randomIDGen = func() string { v := seq[i]; i++; return v }
	name, ok := randomIDName(".png", func(n string) bool { return n == "abc123.png" })
	if !ok || name != "xyz789.png" {
		t.Fatalf("冲突重试: %s %v", name, ok)
	}
	// 一直冲突则失败
	randomIDGen = func() string { return "abc123" }
	if _, ok := randomIDName(".png", func(string) bool { return true }); ok {
		t.Error("一直冲突应返回失败")
	}
}

func TestClassifyRemoteDirAndTag(t *testing.T) {
	fs := filterSettings{}
	if got := classifyRemoteDir(fs, "/WebDAV/picapi/", "beauty", "杏子Yada", "xiurenwang"); got != "/WebDAV/picapi/beauty/杏子Yada" {
		t.Fatalf("默认路径: %s", got)
	}
	fs.UploadPathTemplate = "{remote_dir}/{category}/{tag}"
	if got := classifyRemoteDir(fs, "/WebDAV/picapi", "anime", "veil", "veil"); got != "/WebDAV/picapi/anime/veil" {
		t.Fatalf("模板路径: %s", got)
	}
	fs.UploadPathTemplate = "/pics/{host}/{category}"
	if got := classifyRemoteDir(fs, "/WebDAV/picapi", "wallpaper", "haowallpaper", "haowallpaper"); got != "/pics/haowallpaper/wallpaper" {
		t.Fatalf("host 模板: %s", got)
	}
	// 标签推导
	if got := tagForItem(imgItem{URL: "https://www.xiurenwang.cc/a/1.jpg"}, "www.xiurenwang.cc/杏子Yada", true); got != "杏子Yada" {
		t.Fatalf("标签段: %s", got)
	}
	if got := tagForItem(imgItem{URL: "https://www.xiurenwang.cc/a/1.jpg"}, "www.xiurenwang.cc", true); got != "xiurenwang" {
		t.Fatalf("只有 host 取主名: %s", got)
	}
	if got := tagForItem(imgItem{URL: "https://haowallpaper.com/a/1.jpg"}, "", false); got != "haowallpaper" {
		t.Fatalf("无子目录用 URL host 主名: %s", got)
	}
}

func TestClassifyMode(t *testing.T) {
	// 模式归一：只接受 tag，其余默认 keyword
	for in, want := range map[string]string{"tag": "tag", "keyword": "keyword", "": "keyword", "bogus": "keyword"} {
		if got := normalizeClassifyMode(in); got != want {
			t.Errorf("normalizeClassifyMode(%q)=%s want %s", in, got, want)
		}
	}
	// buildCrawlOpts 解析 classify_mode
	opts, _, errStr := buildCrawlOpts(map[string]any{"classify_mode": "tag", "categories": []any{"scenery"}})
	if errStr != "" || opts.ClassifyMode != "tag" {
		t.Fatalf("classify_mode=tag 解析: %+v %s", opts, errStr)
	}
	opts, _, _ = buildCrawlOpts(map[string]any{"classify_mode": "bogus", "categories": []any{"scenery"}})
	if opts.ClassifyMode != "keyword" {
		t.Fatalf("非法 classify_mode 应默认 keyword: %s", opts.ClassifyMode)
	}
	opts, _, _ = buildCrawlOpts(map[string]any{"categories": []any{"scenery"}})
	if opts.ClassifyMode != "keyword" {
		t.Fatalf("缺失 classify_mode 应默认 keyword: %s", opts.ClassifyMode)
	}
	// 按标签：category=标签、tag=来源站，路径 {标签}/{网站}
	cat, tag := tagModeCategoryTag(imgItem{URL: "https://www.xiurenwang.cc/a/1.jpg"}, "www.xiurenwang.cc/杏子Yada", true)
	if cat != "杏子Yada" || tag != "xiurenwang" {
		t.Fatalf("按标签分类: %s/%s", cat, tag)
	}
	if got := classifyRemoteDir(filterSettings{}, "/WebDAV/picapi", cat, tag, tag); got != "/WebDAV/picapi/杏子Yada/xiurenwang" {
		t.Fatalf("按标签路径: %s", got)
	}
	// 关键词图按标签：category=关键词名
	cat, tag = tagModeCategoryTag(imgItem{URL: "https://www.pexels.com/a/1.jpg"}, "美女", true)
	if cat != "美女" || tag != "pexels" {
		t.Fatalf("关键词图按标签: %s/%s", cat, tag)
	}
}

func TestParseFilterSettingsDefaults(t *testing.T) {
	fs := parseFilterSettings(nil)
	if fs.NSFWEnabled || fs.OCREnabled || fs.ClassifyEnabled || fs.RandomIDEnabled || !fs.WatermarkCrop || fs.NSFWThreshold != 0.7 || fs.OCRMinChars != 8 {
		t.Fatalf("默认应全关、阈值 0.7: %+v", fs)
	}
	fs = parseFilterSettings(map[string]any{"nsfw_enabled": true, "nsfw_threshold": 1.5})
	if !fs.NSFWEnabled || fs.NSFWThreshold != 0.7 {
		t.Fatalf("非法阈值应回默认: %+v", fs)
	}
	fs = parseFilterSettings(map[string]any{"ocr_enabled": true, "ocr_min_chars": float64(12)})
	if !fs.OCREnabled || fs.OCRMinChars != 12 {
		t.Fatalf("OCR 设置解析: %+v", fs)
	}
	fs = parseFilterSettings(map[string]any{"ocr_min_chars": float64(0)})
	if fs.OCRMinChars != 8 {
		t.Fatalf("非法最小字数应回默认 8: %+v", fs)
	}
}

func TestCountOCRChars(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		{"Hello 世界 123!", 10},      // 英文5+汉字2+数字3，空格感叹号不计
		{"こんにちは", 5},               // 平假名
		{"カタカナテスト", 7},             // 片假名
		{"안녕하세요", 5},               // 谚文
		{"，。！？·—…、；：「」『』", 0},      // 纯标点不计
		{"  \n\t\r ", 0},           // 纯空白不计
		{"www.example.com 水印", 15}, // 域名13字母+汉字2，点不计
		{"第3页 共12页", 7},            // 汉字4+数字3
		{"", 0},
	}
	for i, c := range cases {
		if got := countOCRChars(c.text); got != c.want {
			t.Errorf("case %d: countOCRChars(%q)=%d want %d", i, c.text, got, c.want)
		}
	}
}

func TestOCRBlocked(t *testing.T) {
	if !ocrBlocked(8, 8) {
		t.Error("等于最小字数应删")
	}
	if ocrBlocked(7, 8) {
		t.Error("低于最小字数应放行")
	}
	if !ocrBlocked(3, 3) || ocrBlocked(2, 3) {
		t.Error("自定义最小字数边界不对")
	}
	if !ocrBlocked(8, 0) || ocrBlocked(7, 0) {
		t.Error("非法最小字数应按默认 8")
	}
}

func TestPrepareOCRImage(t *testing.T) {
	// 大图缩到最长边 800
	img := image.NewRGBA(image.Rect(0, 0, 1600, 900))
	for y := 0; y < 900; y++ {
		for x := 0; x < 1600; x++ {
			img.Set(x, y, color.RGBA{uint8(x % 256), uint8(y % 256), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	out := prepareOCRImage(buf.Bytes())
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Width != 800 || cfg.Height != 450 {
		t.Fatalf("缩放结果: %dx%d err=%v", cfg.Width, cfg.Height, err)
	}
	// 小图原样返回
	small := image.NewRGBA(image.Rect(0, 0, 100, 50))
	var sbuf bytes.Buffer
	if err := jpeg.Encode(&sbuf, small, nil); err != nil {
		t.Fatal(err)
	}
	if got := prepareOCRImage(sbuf.Bytes()); !bytes.Equal(got, sbuf.Bytes()) {
		t.Error("小图应原样返回")
	}
	// 解不了的（webp 等/垃圾数据）原样返回
	garbage := []byte("RIFFxxxxWEBPVP8 not really")
	if got := prepareOCRImage(garbage); !bytes.Equal(got, garbage) {
		t.Error("解不了应原样返回")
	}
}

// installFakeTesseract 在临时目录放假 tesseract 并注入 PATH；
// 输出由环境变量 MOCK_OCR_TEXT 控制，MOCK_OCR_FAIL=1 时退出码 1
func installFakeTesseract(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ -n \"$MOCK_OCR_ARGS_FILE\" ]; then echo \"$@\" > \"$MOCK_OCR_ARGS_FILE\"; fi\n" +
		"cat > /dev/null\n" +
		"if [ \"$MOCK_OCR_FAIL\" = \"1\" ]; then echo 'mock ocr error' >&2; exit 1; fi\n" +
		"printf 'level\\tpage_num\\tblock_num\\tpar_num\\tline_num\\tword_num\\tleft\\ttop\\twidth\\theight\\tconf\\ttext\\n'\n" +
		"printf '5\\t1\\t1\\t1\\t1\\t1\\t10\\t10\\t100\\t20\\t90\\t%s\\n' \"$MOCK_OCR_TEXT\"\n"
	if err := os.WriteFile(filepath.Join(dir, "tesseract"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestOCRCharCountMockTesseract(t *testing.T) {
	installFakeTesseract(t)
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("MOCK_OCR_ARGS_FILE", argsFile)
	img := []byte("fake image bytes")

	// 带字达到阈值 -> 判定删除
	t.Setenv("MOCK_OCR_TEXT", "这是水印文字啊 hello")
	count, err := ocrCharCount(context.Background(), img)
	if err != nil || count != 12 || !ocrBlocked(count, 8) {
		t.Fatalf("带字图: count=%d err=%v", count, err)
	}
	args, _ := os.ReadFile(argsFile)
	if got := strings.TrimSpace(string(args)); got != "stdin stdout -l eng+chi_sim --psm 11 tsv" {
		t.Fatalf("tesseract 参数: %q", got)
	}

	// 字数不足 -> 放行
	t.Setenv("MOCK_OCR_TEXT", "hi 你好")
	count, err = ocrCharCount(context.Background(), img)
	if err != nil || count != 4 || ocrBlocked(count, 8) {
		t.Fatalf("少字图: count=%d err=%v", count, err)
	}

	// tesseract 执行失败 -> 返回 error（调用方放行）
	t.Setenv("MOCK_OCR_FAIL", "1")
	if _, err = ocrCharCount(context.Background(), img); err == nil {
		t.Fatal("tesseract 失败应返回 error")
	}
}

func TestOCRCharCountNoTesseract(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // 空目录，无 tesseract
	if _, err := ocrCharCount(context.Background(), []byte("x")); err == nil {
		t.Fatal("无 tesseract 应返回 error（调用方放行）")
	}
}

func TestWatermarkCropRect(t *testing.T) {
	// 底部版权行 -> 裁下边（裁到文字顶 -2）
	words := []ocrWord{{Text: "Copyright xiuren.com", Left: 50, Top: 1930, Width: 600, Height: 40, Conf: 90}}
	rect, decision := watermarkCropRect(words, 1000, 2000, 8, 0, 10)
	if decision != watermarkCropDo || rect != image.Rect(0, 0, 1000, 1928) {
		t.Fatalf("底部版权: rect=%v decision=%v", rect, decision)
	}
	// 右上角水印 + 底部版权 -> 同时裁上、裁下
	words = append(words, ocrWord{Text: "TuQu8.Com", Left: 850, Top: 10, Width: 140, Height: 30, Conf: 90})
	rect, decision = watermarkCropRect(words, 1000, 2000, 8, 0, 10)
	if decision != watermarkCropDo || rect != image.Rect(0, 42, 1000, 1928) {
		t.Fatalf("右上+底部: rect=%v decision=%v", rect, decision)
	}
	// 中间有文字 -> 不裁
	words = append(words, ocrWord{Text: "中间水印文字", Left: 400, Top: 900, Width: 200, Height: 40, Conf: 90})
	if _, decision := watermarkCropRect(words, 1000, 2000, 8, 0, 10); decision != watermarkCropDelete {
		t.Fatal("中间文字不应裁剪")
	}
	// 字数不足 -> 不裁（原样保留）
	if _, decision := watermarkCropRect([]ocrWord{{Text: "hi", Left: 10, Top: 1960, Width: 30, Height: 20, Conf: 90}}, 1000, 2000, 8, 0, 10); decision != watermarkCropDelete {
		t.Fatal("字数不足不应裁剪")
	}
	// 超限：上下各裁约 6%，面积合计 >10% -> 不裁
	words = []ocrWord{
		{Text: "watermark top", Left: 50, Top: 0, Width: 300, Height: 118, Conf: 90},
		{Text: "Copyright bottom", Left: 50, Top: 1882, Width: 300, Height: 118, Conf: 90},
	}
	if _, decision := watermarkCropRect(words, 1000, 2000, 8, 0, 10); decision != watermarkCropDelete {
		t.Fatal("上下合计裁剪面积超 10% 不应裁剪")
	}
	// 上限可调：上下合计约 12%，上限设 15 -> 可裁
	if _, decision := watermarkCropRect(words, 1000, 2000, 8, 0, 15); decision != watermarkCropDo {
		t.Fatal("上限 15 时上下合计 12% 应可裁剪")
	}
	// 上限可调：底部裁约 3.6%，上限设 3 -> 不裁
	if _, decision := watermarkCropRect([]ocrWord{{Text: "Copyright xiuren.com", Left: 50, Top: 1930, Width: 600, Height: 40, Conf: 90}}, 1000, 2000, 8, 0, 3); decision != watermarkCropDelete {
		t.Fatal("上限 3 时底部裁 3.6% 不应裁剪")
	}
	// 超限：小图单边裁剪含余量面积 >10% -> 不裁
	if _, decision := watermarkCropRect([]ocrWord{{Text: "watermark", Left: 5, Top: 0, Width: 80, Height: 2, Conf: 90}}, 100, 30, 8, 0, 10); decision != watermarkCropDelete {
		t.Fatal("单边裁剪面积超 10% 不应裁剪")
	}
	// 左侧竖排水印 -> 裁左边
	rect, decision = watermarkCropRect([]ocrWord{{Text: "watermark", Left: 5, Top: 900, Width: 40, Height: 200, Conf: 90}}, 1000, 2000, 8, 0, 10)
	if decision != watermarkCropDo || rect != image.Rect(47, 0, 1000, 2000) {
		t.Fatalf("左侧水印: rect=%v decision=%v", rect, decision)
	}
	// 中间纹理误识别（低置信多字 / 高置信单字）+ 底部高置信版权词 -> 裁下边
	words = []ocrWord{
		{Text: "AV", Left: 400, Top: 800, Width: 60, Height: 40, Conf: 51},
		{Text: "Lg", Left: 500, Top: 1000, Width: 50, Height: 40, Conf: 24},
		{Text: "吴", Left: 600, Top: 1200, Width: 40, Height: 40, Conf: 89},
		{Text: "Copyright xiuren.com All Rights Reserved", Left: 50, Top: 1930, Width: 700, Height: 40, Conf: 85},
	}
	rect, decision = watermarkCropRect(words, 1000, 2000, 8, 0, 10)
	if decision != watermarkCropDo || rect != image.Rect(0, 0, 1000, 1928) {
		t.Fatalf("中间误识别+底部版权: rect=%v decision=%v", rect, decision)
	}
	// 中间高置信长词 + 底部版权词 -> 不裁（走带字删除）
	words = append(words, ocrWord{Text: "watermark", Left: 400, Top: 900, Width: 200, Height: 40, Conf: 90})
	if _, decision := watermarkCropRect(words, 1000, 2000, 8, 0, 10); decision != watermarkCropDelete {
		t.Fatal("中间高置信长词不应裁剪")
	}
	// 下限：底部裁约 3.6%，下限 5 -> 不裁、原图保留（不走删除）
	bottom := []ocrWord{{Text: "Copyright xiuren.com", Left: 50, Top: 1930, Width: 600, Height: 40, Conf: 90}}
	if _, decision := watermarkCropRect(bottom, 1000, 2000, 8, 5, 10); decision != watermarkCropKeep {
		t.Fatal("比例 3.6% 低于下限 5 应原图保留")
	}
	// 下限 2 上限 10 -> 比例在区间内，裁剪
	rect, decision = watermarkCropRect(bottom, 1000, 2000, 8, 2, 10)
	if decision != watermarkCropDo || rect != image.Rect(0, 0, 1000, 1928) {
		t.Fatalf("下限2上限10: rect=%v decision=%v", rect, decision)
	}
	// 下限 0 行为不变：小比例也裁
	if _, decision := watermarkCropRect(bottom, 1000, 2000, 8, 0, 10); decision != watermarkCropDo {
		t.Fatal("下限 0 时底部 3.6% 应裁剪")
	}
	// 下限 > 上限时钳制到上限：比例 3.6% 下限20上限10 -> 按下限10，低于下限保留
	if _, decision := watermarkCropRect(bottom, 1000, 2000, 8, 20, 10); decision != watermarkCropKeep {
		t.Fatal("下限超上限应钳制，比例低于钳制后下限应保留")
	}
}

func TestCropWatermarkImage(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 100, 200))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	out, ok := cropWatermarkImage(buf.Bytes(), image.Rect(0, 10, 100, 190))
	if !ok {
		t.Fatal("JPEG 裁剪应成功")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || format != "jpeg" || cfg.Width != 100 || cfg.Height != 180 {
		t.Fatalf("JPEG 裁剪后: %dx%d %s err=%v", cfg.Width, cfg.Height, format, err)
	}
	// WebP/垃圾数据不裁
	if _, ok := cropWatermarkImage([]byte("RIFFxxxxWEBPVP8 not really"), image.Rect(0, 0, 10, 10)); ok {
		t.Fatal("解不了的格式不应裁剪")
	}
}

func TestParseOCRTSV(t *testing.T) {
	out := "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"1\t1\t0\t0\t0\t0\t0\t0\t1000\t2000\t-1\t\n" +
		"5\t1\t1\t1\t1\t1\t850\t10\t140\t30\t88.5\tTuQu8.Com\n" +
		"5\t1\t1\t1\t2\t1\t50\t1930\t600\t40\t92\tCopyright\n"
	words := parseOCRTSV(out)
	if len(words) != 2 || words[0].Text != "TuQu8.Com" || words[0].Left != 850 || words[1].Top != 1930 {
		t.Fatalf("TSV 解析: %+v", words)
	}
}
