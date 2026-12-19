package main

import (
	"net"
	"testing"
)

func mustIP(s string) net.IP { return net.ParseIP(s) }

func TestAutoUploadAndPassword(t *testing.T) {
	cfg = loadDefaultsFull()
	cfg.OpenList["enabled"] = true
	cfg.OpenList["auto_upload"] = false
	opts, _, errStr := buildCrawlOpts(map[string]any{"categories": []any{"scenery"}})
	if errStr != "" || opts.Upload {
		t.Fatalf("auto_upload=false 应不自动上传 opts=%+v err=%s", opts, errStr)
	}
	cfg.OpenList["auto_upload"] = true
	opts, _, _ = buildCrawlOpts(map[string]any{"categories": []any{"scenery"}})
	if !opts.Upload {
		t.Fatal("auto_upload=true 应自动上传")
	}
	if ok, up := verifyPassword("plain123", "plain123"); !ok || !up {
		t.Fatal("旧明文应匹配且需升级")
	}
	h := hashPassword("secret123")
	if ok, up := verifyPassword(h, "secret123"); !ok || up {
		t.Fatal("哈希应匹配且不需升级")
	}
	if ok, _ := verifyPassword(h, "wrong"); ok {
		t.Fatal("错误密码不应匹配")
	}
	if isPublicIP(mustIP("127.0.0.1")) || isPublicIP(mustIP("169.254.169.254")) || !isPublicIP(mustIP("8.8.8.8")) {
		t.Fatal("SSRF IP 判断错误")
	}
	if err := validateFetchURL("socks5://2.26.205.250:1080", "http://127.0.0.1/"); err == nil {
		t.Fatal("代理模式也应挡字面内网 IP")
	}
	if isImageData([]byte("<html>error</html>")) || !isImageData([]byte{0xFF, 0xD8, 0xFF, 0xE0}) {
		t.Fatal("魔数校验错误")
	}
	if resolutionOK(0, 0, false, map[int]bool{1: true}) {
		t.Fatal("未知尺寸选档应不通过")
	}
}
