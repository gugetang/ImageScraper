#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
图片爬取工具 — 从网页抓取并下载图片（纯标准库，无需安装任何依赖）

用法:
  python3 image_scraper.py <URL> [选项]

示例:
  python3 image_scraper.py https://example.com/gallery
  python3 image_scraper.py https://example.com -o ./imgs -d 2 --min-size 20
  python3 image_scraper.py https://example.com --ext jpg,png,webp --max 50

选项:
  -o, --output DIR   保存目录（默认 ./images）
  -d, --depth N      爬取深度（默认 0，只抓当前页；>0 时跟随同域名链接）
  --min-size KB      只保存大于该大小的图片，单位 KB（默认 0，不限）
  --ext LIST         只保存指定扩展名，逗号分隔，如 jpg,png,webp
  -j, --jobs N       并发下载数（默认 8）
  --max N            最多下载图片数（默认不限）
  --insecure         忽略 HTTPS 证书错误
"""

import argparse
import gzip
import hashlib
import os
import re
import ssl
import sys
import threading
from concurrent.futures import ThreadPoolExecutor, as_completed
from html.parser import HTMLParser
from urllib.parse import urljoin, urlparse, unquote
from urllib.request import Request, urlopen
from urllib.error import URLError, HTTPError

USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

IMAGE_EXTS = {".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".svg",
              ".avif", ".ico", ".tiff", ".tif"}

CONTENT_TYPE_EXT = {
    "image/jpeg": ".jpg",
    "image/png": ".png",
    "image/gif": ".gif",
    "image/webp": ".webp",
    "image/bmp": ".bmp",
    "image/svg+xml": ".svg",
    "image/avif": ".avif",
    "image/x-icon": ".ico",
    "image/vnd.microsoft.icon": ".ico",
    "image/tiff": ".tiff",
}

# img 标签上可能放图片地址的属性（包括各种懒加载写法）
IMG_ATTRS = ("src", "data-src", "data-original", "data-lazy-src",
             "data-lazy", "data-url", "data-image", "data-thumb")


def make_opener(insecure=False):
    ctx = ssl.create_default_context()
    if insecure:
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE
    return ctx


def fetch(url, referer=None, ctx=None, timeout=20):
    """下载 URL 内容，返回 (bytes, content_type, final_url)。"""
    headers = {
        "User-Agent": USER_AGENT,
        "Accept": "text/html,application/xhtml+xml,image/*,*/*;q=0.8",
        "Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
        "Accept-Encoding": "gzip",
    }
    if referer:
        headers["Referer"] = referer
    req = Request(url, headers=headers)
    with urlopen(req, timeout=timeout, context=ctx) as resp:
        data = resp.read()
        if resp.headers.get("Content-Encoding", "").lower() == "gzip":
            try:
                data = gzip.decompress(data)
            except OSError:
                pass
        ctype = resp.headers.get("Content-Type", "").split(";")[0].strip().lower()
        return data, ctype, resp.geturl()


def decode_html(data, ctype_header=""):
    """按 Content-Type / meta charset 解码 HTML，失败则用 utf-8 兜底。"""
    charset = None
    m = re.search(r"charset=([\w\-]+)", ctype_header or "", re.I)
    if m:
        charset = m.group(1)
    if not charset:
        head = data[:4096].decode("ascii", errors="ignore")
        m = re.search(r'<meta[^>]+charset=["\']?([\w\-]+)', head, re.I)
        if m:
            charset = m.group(1)
    for enc in (charset, "utf-8", "gb18030"):
        if not enc:
            continue
        try:
            return data.decode(enc)
        except (UnicodeDecodeError, LookupError):
            continue
    return data.decode("utf-8", errors="replace")


def parse_srcset(srcset):
    """从 srcset 里挑分辨率最高的一张。"""
    best_url, best_w = None, -1
    for part in srcset.split(","):
        part = part.strip()
        if not part or part.startswith("data:"):
            continue
        pieces = part.split()
        url = pieces[0]
        width = 0
        if len(pieces) > 1:
            desc = pieces[1].lower()
            try:
                if desc.endswith("w"):
                    width = int(desc[:-1])
                elif desc.endswith("x"):
                    width = int(float(desc[:-1]) * 1000)
            except ValueError:
                pass
        if width >= best_w:
            best_w, best_url = width, url
    return best_url


class ImageLinkParser(HTMLParser):
    """提取页面里的图片地址和页面链接。"""

    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.images = []      # 原始图片地址（未解析相对路径）
        self.links = []       # <a href> 链接
        self._in_style = False

    def handle_starttag(self, tag, attrs):
        a = dict(attrs)
        if tag == "img":
            for attr in IMG_ATTRS:
                if a.get(attr):
                    self.images.append(a[attr])
                    break
            if a.get("srcset"):
                u = parse_srcset(a["srcset"])
                if u:
                    self.images.append(u)
            if a.get("data-srcset"):
                u = parse_srcset(a["data-srcset"])
                if u:
                    self.images.append(u)
        elif tag == "source":
            if a.get("srcset"):
                u = parse_srcset(a["srcset"])
                if u:
                    self.images.append(u)
            if a.get("src"):
                self.images.append(a["src"])
        elif tag == "a":
            if a.get("href"):
                self.links.append(a["href"])
                # 链接直接指向图片文件的情况
                path = urlparse(a["href"]).path.lower()
                if os.path.splitext(path)[1] in IMAGE_EXTS:
                    self.images.append(a["href"])
        elif tag == "link":
            rel = (a.get("rel") or "").lower()
            if "icon" in rel and a.get("href"):
                self.images.append(a["href"])
        elif tag == "meta":
            prop = (a.get("property") or a.get("name") or "").lower()
            if prop in ("og:image", "og:image:url", "twitter:image") and a.get("content"):
                self.images.append(a["content"])
        elif tag == "style":
            self._in_style = True
        # 内联样式里的 background-image
        style = a.get("style") or ""
        if "url(" in style:
            self.images.extend(re.findall(r"url\(\s*['\"]?([^'\")]+)['\"]?\s*\)", style))

    def handle_endtag(self, tag):
        if tag == "style":
            self._in_style = False

    def handle_data(self, data):
        if self._in_style and "url(" in data:
            self.images.extend(re.findall(r"url\(\s*['\"]?([^'\")]+)['\"]?\s*\)", data))


def collect_images(start_url, depth, ctx, max_pages=50):
    """抓取页面（可按深度跟随同域名链接），返回去重后的图片 URL 列表。"""
    start_host = urlparse(start_url).netloc
    seen_pages = set()
    queue = [(start_url, 0)]
    image_urls = []
    seen_images = set()

    while queue and len(seen_pages) < max_pages:
        page_url, level = queue.pop(0)
        if page_url in seen_pages:
            continue
        seen_pages.add(page_url)
        try:
            data, ctype, final_url = fetch(page_url, ctx=ctx)
        except (URLError, HTTPError, OSError) as e:
            print(f"  [跳过] 页面打开失败 {page_url} ({e})")
            continue
        if ctype and "html" not in ctype:
            # 起始 URL 本身就是一张图片
            if ctype.startswith("image/") and final_url not in seen_images:
                seen_images.add(final_url)
                image_urls.append((final_url, None))
            continue

        html = decode_html(data, ctype)
        parser = ImageLinkParser()
        try:
            parser.feed(html)
        except Exception:
            pass

        found = 0
        for raw in parser.images:
            raw = raw.strip()
            if not raw or raw.startswith("data:") or raw.startswith("blob:"):
                continue
            abs_url = urljoin(final_url, raw)
            if urlparse(abs_url).scheme not in ("http", "https"):
                continue
            if abs_url not in seen_images:
                seen_images.add(abs_url)
                image_urls.append((abs_url, final_url))
                found += 1
        print(f"  [页面] {final_url}  找到 {found} 张新图片")

        if level < depth:
            for href in parser.links:
                abs_link = urljoin(final_url, href.strip())
                p = urlparse(abs_link)
                if p.scheme not in ("http", "https"):
                    continue
                if p.netloc != start_host:
                    continue
                if os.path.splitext(p.path.lower())[1] in IMAGE_EXTS:
                    continue
                clean = abs_link.split("#")[0]
                if clean not in seen_pages:
                    queue.append((clean, level + 1))

    return image_urls


def safe_filename(url, ctype):
    """根据 URL 和 Content-Type 生成安全的文件名。"""
    path = unquote(urlparse(url).path)
    name = os.path.basename(path) or "image"
    name = re.sub(r'[\\/:*?"<>|\s]+', "_", name)
    root, ext = os.path.splitext(name)
    ext = ext.lower()
    if ext not in IMAGE_EXTS:
        ext = CONTENT_TYPE_EXT.get(ctype, ".jpg")
        name = (root or "image") + ext
    if len(name) > 120:
        name = name[:100] + ext
    return name


class Downloader:
    def __init__(self, out_dir, min_size_kb=0, allowed_exts=None, ctx=None):
        self.out_dir = out_dir
        self.min_bytes = min_size_kb * 1024
        self.allowed_exts = allowed_exts  # set of ".jpg" 或 None
        self.ctx = ctx
        self.lock = threading.Lock()
        self.used_names = set()
        self.seen_hashes = set()
        self.ok = 0
        self.skipped = 0
        self.failed = 0

    def _claim_name(self, name, url):
        """处理重名：同名不同图时加哈希后缀。"""
        with self.lock:
            if name not in self.used_names and not os.path.exists(
                    os.path.join(self.out_dir, name)):
                self.used_names.add(name)
                return name
            root, ext = os.path.splitext(name)
            suffix = hashlib.md5(url.encode()).hexdigest()[:8]
            candidate = f"{root}_{suffix}{ext}"
            self.used_names.add(candidate)
            return candidate

    def download_one(self, item):
        url, referer = item
        try:
            data, ctype, _ = fetch(url, referer=referer, ctx=self.ctx, timeout=30)
        except (URLError, HTTPError, OSError) as e:
            with self.lock:
                self.failed += 1
            return f"  [失败] {url} ({e})"

        if ctype and not ctype.startswith("image/"):
            # 有些站点的图片 Content-Type 不规范，按扩展名放行
            ext = os.path.splitext(urlparse(url).path.lower())[1]
            if ext not in IMAGE_EXTS:
                with self.lock:
                    self.skipped += 1
                return f"  [跳过] 不是图片 {url} ({ctype})"

        if len(data) < self.min_bytes:
            with self.lock:
                self.skipped += 1
            return f"  [跳过] 太小 {len(data) // 1024}KB {url}"

        digest = hashlib.md5(data).hexdigest()
        with self.lock:
            if digest in self.seen_hashes:
                self.skipped += 1
                return f"  [跳过] 内容重复 {url}"
            self.seen_hashes.add(digest)

        name = safe_filename(url, ctype)
        if self.allowed_exts and os.path.splitext(name)[1] not in self.allowed_exts:
            with self.lock:
                self.skipped += 1
            return f"  [跳过] 扩展名不符 {name}"

        name = self._claim_name(name, url)
        path = os.path.join(self.out_dir, name)
        try:
            with open(path, "wb") as f:
                f.write(data)
        except OSError as e:
            with self.lock:
                self.failed += 1
            return f"  [失败] 写入 {path} ({e})"

        with self.lock:
            self.ok += 1
        return f"  [完成] {name} ({len(data) / 1024:.0f}KB)"


def main():
    ap = argparse.ArgumentParser(description="图片爬取工具：从网页抓取并下载图片")
    ap.add_argument("url", help="要抓取的网页地址")
    ap.add_argument("-o", "--output", default="./images", help="保存目录（默认 ./images）")
    ap.add_argument("-d", "--depth", type=int, default=0,
                    help="爬取深度（默认 0，只抓当前页）")
    ap.add_argument("--min-size", type=int, default=0,
                    help="只保存大于该大小的图片，单位 KB")
    ap.add_argument("--ext", default="",
                    help="只保存指定扩展名，逗号分隔，如 jpg,png,webp")
    ap.add_argument("-j", "--jobs", type=int, default=8, help="并发下载数（默认 8）")
    ap.add_argument("--max", type=int, default=0, help="最多下载图片数（默认不限）")
    ap.add_argument("--insecure", action="store_true", help="忽略 HTTPS 证书错误")
    args = ap.parse_args()

    url = args.url.strip()
    if not urlparse(url).scheme:
        url = "https://" + url

    allowed_exts = None
    if args.ext:
        allowed_exts = {"." + e.strip().lower().lstrip(".")
                        for e in args.ext.split(",") if e.strip()}

    ctx = make_opener(args.insecure)
    os.makedirs(args.output, exist_ok=True)

    print(f"抓取页面: {url}（深度 {args.depth}）")
    images = collect_images(url, args.depth, ctx)
    print(f"共找到 {len(images)} 张图片（去重后）")

    if args.max and len(images) > args.max:
        images = images[:args.max]
        print(f"按 --max 只下载前 {args.max} 张")

    if not images:
        print("没有找到图片。")
        return

    dl = Downloader(args.output, min_size_kb=args.min_size,
                    allowed_exts=allowed_exts, ctx=ctx)
    print(f"开始下载到 {os.path.abspath(args.output)} ...")
    with ThreadPoolExecutor(max_workers=max(1, args.jobs)) as pool:
        futures = [pool.submit(dl.download_one, item) for item in images]
        for fut in as_completed(futures):
            print(fut.result())

    print(f"\n完成：成功 {dl.ok}，跳过 {dl.skipped}，失败 {dl.failed}，"
          f"保存在 {os.path.abspath(args.output)}")


if __name__ == "__main__":
    main()
