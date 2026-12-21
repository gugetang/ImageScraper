package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidateFilterSettingsWarnings(t *testing.T) {
	// 鉴黄开启但地址为空：明确警告，不静默失效
	w := validateFilterSettings(filterSettings{NSFWEnabled: true, NSFWThreshold: 0.7})
	if len(w) != 1 || !strings.Contains(w[0], "nsfw_api_url") {
		t.Fatalf("鉴黄空地址应警告: %v", w)
	}
	// 地址非法
	w = validateFilterSettings(filterSettings{NSFWEnabled: true, NSFWAPIURL: "ftp://x", NSFWThreshold: 0.7})
	if len(w) != 1 || !strings.Contains(w[0], "http") {
		t.Fatalf("鉴黄非法地址应警告: %v", w)
	}
	// 分类开启但 AI 未配完整
	w = validateFilterSettings(filterSettings{ClassifyEnabled: true, AIAPIURL: "https://api.example.com/v1"})
	if len(w) != 1 || !strings.Contains(w[0], "ai_model") {
		t.Fatalf("分类缺模型应警告: %v", w)
	}
	// 配置完整/全关无警告
	if w := validateFilterSettings(filterSettings{NSFWEnabled: true, NSFWAPIURL: "https://x.example.com", NSFWThreshold: 0.7,
		ClassifyEnabled: true, AIAPIURL: "https://api.example.com/v1", AIModel: "m"}); len(w) != 0 {
		t.Fatalf("配置完整不应警告: %v", w)
	}
	if w := validateFilterSettings(filterSettings{}); len(w) != 0 {
		t.Fatalf("全关不应警告: %v", w)
	}
}

func TestCheckNSFWConfigErrors(t *testing.T) {
	if _, err := checkNSFW(context.Background(), "", []byte("x"), "a.jpg"); !errors.Is(err, errNSFWNotConfigured) {
		t.Fatalf("空地址应返回 errNSFWNotConfigured: %v", err)
	}
	if _, err := checkNSFW(context.Background(), "  ", []byte("x"), "a.jpg"); !errors.Is(err, errNSFWNotConfigured) {
		t.Fatalf("空白地址应返回 errNSFWNotConfigured: %v", err)
	}
	if _, err := checkNSFW(context.Background(), "notaurl", []byte("x"), "a.jpg"); err == nil {
		t.Fatal("非法地址应报错")
	}
	if _, err := checkNSFW(context.Background(), "https://x.example.com", nil, "a.jpg"); err == nil {
		t.Fatal("空图片应报错")
	}
}

func TestCheckNSFWMIMAndFilename(t *testing.T) {
	var gotCT, gotName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hdr, err := r.FormFile("image")
		if err != nil {
			http.Error(w, "bad", 400)
			return
		}
		gotCT = hdr.Header.Get("Content-Type")
		gotName = hdr.Filename
		_, _ = w.Write([]byte(`{"porn":0.1}`))
	}))
	defer srv.Close()
	avif := []byte("\x00\x00\x00\x18ftypavif\x00\x00\x00\x00avifmif1")
	if _, err := checkNSFW(context.Background(), srv.URL, avif, `a"b.jpg`); err != nil {
		t.Fatal(err)
	}
	if gotCT != "image/avif" {
		t.Fatalf("AVIF 应标 image/avif 而非误标/缺失: %q", gotCT)
	}
	if strings.ContainsAny(gotName, "\"\r\n") {
		t.Fatalf("文件名应去掉引号换行: %q", gotName)
	}
}

func TestSniffImageMIME(t *testing.T) {
	cases := []struct {
		data []byte
		want string
	}{
		{[]byte("\xff\xd8\xff\xe0x"), "image/jpeg"},
		{[]byte("\x89PNG\r\n\x1a\nx"), "image/png"},
		{[]byte("GIF89ax"), "image/gif"},
		{[]byte("RIFFxxxxWEBPx"), "image/webp"},
		{[]byte("\x00\x00\x00\x18ftypavif"), "image/avif"},
		{[]byte("\x00\x00\x00\x18ftypheic"), "image/heic"},
		{[]byte("BMxxxx"), "image/bmp"},
		{[]byte("II*\x00xxxx"), "image/tiff"},
		{[]byte{0, 0, 1, 0, 1}, "image/x-icon"},
		{[]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), "image/svg+xml"},
		{[]byte("\xef\xbb\xbf  <?xml version=\"1.0\"?><svg></svg>"), "image/svg+xml"},
		{[]byte("<html><body><svg></svg></body></html>"), ""},
		{[]byte("not an image"), ""},
		{nil, ""},
	}
	for i, c := range cases {
		if got := sniffImageMIME(c.data); got != c.want {
			t.Errorf("case %d: sniffImageMIME=%q want %q", i, got, c.want)
		}
	}
}

func webpVP8X(w, h int) []byte {
	data := make([]byte, 30)
	copy(data, "RIFF")
	copy(data[8:], "WEBP")
	copy(data[12:], "VP8X")
	for i, v := range []int{w - 1, h - 1} {
		off := 24 + i*3
		data[off] = byte(v)
		data[off+1] = byte(v >> 8)
		data[off+2] = byte(v >> 16)
	}
	return data
}

func TestParseImageHeaderDimensions(t *testing.T) {
	if w, h, ok := parseImageHeaderDimensions(webpVP8X(1000, 2000)); !ok || w != 1000 || h != 2000 {
		t.Fatalf("WebP VP8X 尺寸: %dx%d ok=%v", w, h, ok)
	}
	// VP8L
	vp8l := make([]byte, 25)
	copy(vp8l, "RIFF")
	copy(vp8l[8:], "WEBP")
	copy(vp8l[12:], "VP8L")
	vp8l[20] = 0x2f
	binary.LittleEndian.PutUint32(vp8l[21:25], uint32(639)|uint32(479)<<14)
	if w, h, ok := parseImageHeaderDimensions(vp8l); !ok || w != 640 || h != 480 {
		t.Fatalf("WebP VP8L 尺寸: %dx%d ok=%v", w, h, ok)
	}
	// AVIF ispe
	avif := []byte("\x00\x00\x00\x18ftypavif\x00\x00\x00\x00" +
		"\x00\x00\x00\x14ispe\x00\x00\x00\x00\x00\x00\x03\x20\x00\x00\x02\x58")
	if w, h, ok := parseImageHeaderDimensions(avif); !ok || w != 800 || h != 600 {
		t.Fatalf("AVIF 尺寸: %dx%d ok=%v", w, h, ok)
	}
	if _, _, ok := parseImageHeaderDimensions([]byte("garbage")); ok {
		t.Fatal("垃圾数据不应解析出尺寸")
	}
}

func TestPrepareAIImage(t *testing.T) {
	// 大图缩放：2560x1440 -> 最长边 1280，JPEG
	img := image.NewRGBA(image.Rect(0, 0, 2560, 1440))
	for y := 0; y < 1440; y += 7 {
		for x := 0; x < 2560; x += 7 {
			img.Set(x, y, color.RGBA{uint8(x % 256), uint8(y % 256), 99, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatal(err)
	}
	out, mime, err := prepareAIImage(buf.Bytes())
	if err != nil || mime != "image/jpeg" {
		t.Fatalf("大图准备: mime=%s err=%v", mime, err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Width != 1280 || cfg.Height != 720 {
		t.Fatalf("大图应缩到 1280x720: %dx%d err=%v", cfg.Width, cfg.Height, err)
	}
	// 小 PNG 原样保留格式
	small := image.NewRGBA(image.Rect(0, 0, 64, 64))
	var pbuf bytes.Buffer
	if err := png.Encode(&pbuf, small); err != nil {
		t.Fatal(err)
	}
	out, mime, err = prepareAIImage(pbuf.Bytes())
	if err != nil || mime != "image/png" || !bytes.Equal(out, pbuf.Bytes()) {
		t.Fatalf("小 PNG 应原样: mime=%s err=%v", mime, err)
	}
	// AVIF/SVG 明确不支持，不误标 jpeg
	for _, data := range [][]byte{
		[]byte("\x00\x00\x00\x18ftypavif\x00\x00\x00\x00"),
		[]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"></svg>`),
		[]byte("BMxxxxxx"),
	} {
		if _, _, err := prepareAIImage(data); err == nil || !strings.Contains(err.Error(), "不支持") {
			t.Fatalf("不支持格式应明确报错: %v", err)
		}
	}
	if _, _, err := prepareAIImage([]byte("hello")); err == nil {
		t.Fatal("非图片应报错")
	}
	// WebP 合规原样、超限报错
	webp := webpVP8X(800, 600)
	if out, mime, err := prepareAIImage(webp); err != nil || mime != "image/webp" || !bytes.Equal(out, webp) {
		t.Fatalf("WebP 应原样: mime=%s err=%v", mime, err)
	}
	hugeWebP := append(webpVP8X(800, 600), make([]byte, aiMaxImageBytes)...)
	if _, _, err := prepareAIImage(hugeWebP); err == nil || !strings.Contains(err.Error(), "WebP") {
		t.Fatalf("超限 WebP 应报错: %v", err)
	}
}

func TestAIClassifyUnsupportedNotSent(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"anime"}}]}`))
	}))
	defer srv.Close()
	fs := filterSettings{AIAPIURL: srv.URL, AIModel: "m"}
	if _, err := aiClassify(context.Background(), fs, []byte(`<svg></svg>`)); err == nil {
		t.Fatal("SVG 应在发送前报错")
	}
	if hits != 0 {
		t.Fatalf("不支持格式不应发请求: hits=%d", hits)
	}
	// 未配置明确错误
	if _, err := aiClassify(context.Background(), filterSettings{}, []byte("\xff\xd8\xff\xe0x")); !errors.Is(err, errAINotConfigured) {
		t.Fatalf("未配置应返回 errAINotConfigured: %v", err)
	}
}

func TestClassifyImageUnconfiguredLogs(t *testing.T) {
	var logs []string
	cat, source := classifyImage(context.Background(), filterSettings{}, []byte("x"), 0, 0, false,
		func(s string) { logs = append(logs, s) })
	if cat != "other" || source != "none" || len(logs) != 1 || !strings.Contains(logs[0], "未配置") {
		t.Fatalf("未配置应归 other 并日志: %s %s %v", cat, source, logs)
	}
}

func TestParseAICategoryWordBoundary(t *testing.T) {
	cases := []struct{ in, want string }{
		{"anime", "anime"},
		{"The category is Beauty.", "beauty"},
		{`{"category": "wallpaper"}`, "wallpaper"},
		{"Category: scenery", "scenery"},
		{"anime-style illustration", "anime"},
		{"randomly chosen otherworldly portraits", ""}, // 子串不算
		{"beautiful naturephotography", ""},            // 子串不算
		{"not anime, this is scenery", "scenery"},      // 否定跳过
		{"isn't beauty, it's nature", "nature"},
		{"other", "other"},
		{"**portrait**", "portrait"},
		{"unknown-thing", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := parseAICategory(c.in); got != c.want {
			t.Errorf("parseAICategory(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

func TestOCRUnreliableOnlyNotBlocked(t *testing.T) {
	// 只有低置信词凑够阈值：不触发删除
	words := []ocrWord{
		{Text: "watermark", Left: 400, Top: 900, Width: 200, Height: 40, Conf: 30},
		{Text: "example", Left: 400, Top: 1000, Width: 200, Height: 40, Conf: 59},
	}
	if n := ocrWordsCharCount(words); n != 0 || ocrBlocked(n, 8) {
		t.Fatalf("低置信词不应触发删除: count=%d", n)
	}
	if n := ocrWordsTotalCharCount(words); n != 16 {
		t.Fatalf("全部词计数(诊断): %d", n)
	}
	// 只有高置信单字：不触发
	singles := make([]ocrWord, 10)
	for i := range singles {
		singles[i] = ocrWord{Text: "水", Left: i * 50, Top: 900, Width: 40, Height: 40, Conf: 95}
	}
	if n := ocrWordsCharCount(singles); n != 0 || ocrBlocked(n, 8) {
		t.Fatalf("单字词不应单独触发删除: count=%d", n)
	}
	// 可靠词达到阈值才触发
	words = append(words, ocrWord{Text: "copyright", Left: 50, Top: 1930, Width: 300, Height: 40, Conf: 90})
	if n := ocrWordsCharCount(words); n != 9 || !ocrBlocked(n, 8) {
		t.Fatalf("可靠词应触发: count=%d", n)
	}
}

func TestWatermarkWebPDimensionsKeep(t *testing.T) {
	// WebP 标准库解不了，但文件头尺寸可用：边缘小水印低于下限应 Keep，
	// 而非尺寸为 0 时直接 Delete
	data := webpVP8X(1000, 2000)
	out, ow, oh, pw, ph := prepareOCRImageScaled(data)
	if ow != 1000 || oh != 2000 || pw != 1000 || ph != 2000 || !bytes.Equal(out, data) {
		t.Fatalf("WebP OCR 尺寸: orig=%dx%d prep=%dx%d", ow, oh, pw, ph)
	}
	words := []ocrWord{{Text: "Copyright xiuren.com", Left: 50, Top: 1930, Width: 600, Height: 40, Conf: 90}}
	if _, decision := watermarkCropRect(words, ow, oh, 8, 5, 10); decision != watermarkCropKeep {
		t.Fatalf("WebP 边缘小水印低于下限应 Keep, got %v", decision)
	}
	if _, decision := watermarkCropRect(words, ow, oh, 8, 0, 10); decision != watermarkCropDo {
		t.Fatalf("WebP 边缘水印在区间内应 Do, got %v", decision)
	}
	// GIF 尺寸同样可用
	gifImg := image.NewRGBA(image.Rect(0, 0, 320, 240))
	var gbuf bytes.Buffer
	if err := gif.Encode(&gbuf, gifImg, nil); err != nil {
		t.Fatal(err)
	}
	if _, ow, oh, _, _ := prepareOCRImageScaled(gbuf.Bytes()); ow != 320 || oh != 240 {
		t.Fatalf("GIF OCR 尺寸: %dx%d", ow, oh)
	}
}

func TestCropGIFWatermark(t *testing.T) {
	// 静态 GIF 可裁
	img := image.NewRGBA(image.Rect(0, 0, 100, 200))
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	out, ok := cropWatermarkImage(buf.Bytes(), image.Rect(0, 0, 100, 180))
	if !ok {
		t.Fatal("静态 GIF 裁剪应成功")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || format != "gif" || cfg.Width != 100 || cfg.Height != 180 {
		t.Fatalf("静态 GIF 裁剪后: %dx%d %s err=%v", cfg.Width, cfg.Height, format, err)
	}
	// 动画 GIF 逐帧裁剪，帧数/延迟保留
	palette := color.Palette{color.Black, color.White}
	mkFrame := func() *image.Paletted {
		return image.NewPaletted(image.Rect(0, 0, 60, 80), palette)
	}
	anim := &gif.GIF{
		Image:     []*image.Paletted{mkFrame(), mkFrame(), mkFrame()},
		Delay:     []int{10, 20, 30},
		LoopCount: 0,
		Config:    image.Config{Width: 60, Height: 80},
	}
	var abuf bytes.Buffer
	if err := gif.EncodeAll(&abuf, anim); err != nil {
		t.Fatal(err)
	}
	out, ok = cropWatermarkImage(abuf.Bytes(), image.Rect(0, 0, 60, 72))
	if !ok {
		t.Fatal("动画 GIF 裁剪应成功")
	}
	decoded, err := gif.DecodeAll(bytes.NewReader(out))
	if err != nil || len(decoded.Image) != 3 || decoded.Config.Width != 60 || decoded.Config.Height != 72 {
		t.Fatalf("动画 GIF 裁剪后: frames=%d %dx%d err=%v",
			len(decoded.Image), decoded.Config.Width, decoded.Config.Height, err)
	}
	if len(decoded.Delay) != 3 || decoded.Delay[1] != 20 {
		t.Fatalf("动画 GIF 延迟应保留: %v", decoded.Delay)
	}
}

func TestCropWatermarkLimitsRecheck(t *testing.T) {
	// 噪声图：JPEG 重编码体积复检
	img := image.NewRGBA(image.Rect(0, 0, 200, 160))
	seed := uint32(12345)
	for y := 0; y < 160; y++ {
		for x := 0; x < 200; x++ {
			seed = seed*1664525 + 1013904223
			img.Set(x, y, color.RGBA{byte(seed >> 24), byte(seed >> 16), byte(seed >> 8), 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	rect := image.Rect(0, 0, 200, 144) // 横屏裁下边仍横屏
	out, ok := cropWatermarkImage(data, rect)
	if !ok {
		t.Fatal("JPEG 裁剪应成功")
	}
	if len(out) > len(data) {
		t.Fatalf("裁剪后不应比原图大: %d > %d", len(out), len(data))
	}
	// 大小复检
	if _, ok := cropWatermarkImageWithLimits(data, rect, watermarkCropLimits{MaxBytes: 100}); ok {
		t.Fatal("超过 MaxBytes 应拒绝")
	}
	if _, ok := cropWatermarkImageWithLimits(data, rect, watermarkCropLimits{MinBytes: len(data) * 2}); ok {
		t.Fatal("低于 MinBytes 应拒绝")
	}
	// 尺寸复检
	if _, ok := cropWatermarkImageWithLimits(data, rect, watermarkCropLimits{MinWidth: 201}); ok {
		t.Fatal("低于 MinWidth 应拒绝")
	}
	// 方向复检：200x160 横屏裁成 200x144 仍横屏；要求竖屏应拒绝
	if _, ok := cropWatermarkImageWithLimits(data, rect, watermarkCropLimits{Orientation: "portrait"}); ok {
		t.Fatal("方向不符应拒绝")
	}
	if _, ok := cropWatermarkImageWithLimits(data, rect, watermarkCropLimits{Orientation: "landscape", RequireSameOrient: true}); !ok {
		t.Fatal("方向一致应通过")
	}
	// 方向翻转：近方图裁下边翻成横屏，RequireSameOrient 应拒绝
	square := image.NewRGBA(image.Rect(0, 0, 100, 110))
	var sbuf bytes.Buffer
	if err := jpeg.Encode(&sbuf, square, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := cropWatermarkImageWithLimits(sbuf.Bytes(), image.Rect(0, 0, 100, 95),
		watermarkCropLimits{RequireSameOrient: true}); ok {
		t.Fatal("裁剪翻转方向应拒绝")
	}
	// rect 越界/细条拒绝，不静默缩小
	if _, ok := cropWatermarkImage(data, image.Rect(0, 0, 300, 144)); ok {
		t.Fatal("rect 越界应拒绝")
	}
	if _, ok := cropWatermarkImage(data, image.Rect(0, 0, 200, 4)); ok {
		t.Fatal("细条 rect 应拒绝")
	}
	// WebP 仍不可裁（标准库无解码），明确 false
	if _, ok := cropWatermarkImage(webpVP8X(100, 100), image.Rect(0, 0, 100, 90)); ok {
		t.Fatal("WebP 不应假装裁剪成功")
	}
}

func TestRandomIDExtNormalize(t *testing.T) {
	cases := map[string]string{
		".jpg": ".jpg", "jpg": ".jpg", " .PNG ": ".PNG",
		"../x.jpg": ".jpg", "a/b/c.webp": ".webp", "": "", ".": "",
		"tar.gz": ".gz", `x"y.jpg`: ".jpg",
	}
	for in, want := range cases {
		if got := normalizeRandomIDExt(in); got != want {
			t.Errorf("normalizeRandomIDExt(%q)=%q want %q", in, got, want)
		}
	}
	name, ok := randomIDName("jpg", nil)
	if !ok || !strings.HasSuffix(name, ".jpg") || len(name) != 10 {
		t.Fatalf("无点扩展名应补点: %s", name)
	}
	// 生成字符集与长度
	for i := 0; i < 200; i++ {
		id := randomIDGen()
		if len(id) != 6 {
			t.Fatalf("ID 长度: %q", id)
		}
		for _, r := range id {
			if !strings.ContainsRune(randomIDChars, r) {
				t.Fatalf("ID 含非法字符: %q", id)
			}
		}
	}
}
