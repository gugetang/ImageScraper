package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestParseFilterSettingsDefaults(t *testing.T) {
	fs := parseFilterSettings(nil)
	if fs.NSFWEnabled || fs.ClassifyEnabled || fs.RandomIDEnabled || fs.NSFWThreshold != 0.7 {
		t.Fatalf("默认应全关、阈值 0.7: %+v", fs)
	}
	fs = parseFilterSettings(map[string]any{"nsfw_enabled": true, "nsfw_threshold": 1.5})
	if !fs.NSFWEnabled || fs.NSFWThreshold != 0.7 {
		t.Fatalf("非法阈值应回默认: %+v", fs)
	}
}
