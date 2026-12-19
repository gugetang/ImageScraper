#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
图片采集工具（带 Web UI 管理）— 纯标准库，无需安装任何依赖

功能:
  - 分类采集：24 个分类（美女 / 风景 / 动漫 / 游戏 / 猫咪 / 汽车 / 太空等，数据源 Wallhaven）
  - 网址采集：输入任意网页地址（可多个，每行一个），抓取页面图片（可跟随同域名链接）
  - 画质过滤（HD / Full HD / 2K / 4K）、下载并发数可调、画廊图标大小可调
  - 保存到本地指定目录（可按分类分子目录）
  - 通过 OpenList 上传到云盘（自动建目录，支持自动上传）
  - Web UI 管理：任务进度、日志、已下载图片画廊

用法:
  python3 image_scraper_ui.py                # 默认 http://127.0.0.1:8765
  python3 image_scraper_ui.py --host 0.0.0.0 --port 8765   # 局域网/服务器访问

配置保存在同目录 config.json（OpenList 密码为明文存储，注意文件权限）。
如果要在公网暴露，请在设置里填写 UI 访问密码，或放在反向代理后面加认证。
"""

import argparse
import gzip
import hashlib
import html as html_mod
import json
import os
import re
import secrets
import ssl
import queue
import threading
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from html.parser import HTMLParser
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urljoin, urlparse, unquote, quote, parse_qs
from urllib.request import Request, urlopen
from urllib.error import URLError, HTTPError

BASE_DIR = os.path.dirname(os.path.abspath(__file__))
# 配置文件路径可用环境变量指定（Docker 部署时放到数据卷里）
CONFIG_PATH = os.environ.get("IMAGE_SCRAPER_CONFIG") or os.path.join(
    BASE_DIR, "config.json")

USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

IMAGE_EXTS = {".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".svg",
              ".avif", ".ico", ".tiff", ".tif"}

CONTENT_TYPE_EXT = {
    "image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
    "image/webp": ".webp", "image/bmp": ".bmp", "image/svg+xml": ".svg",
    "image/avif": ".avif", "image/x-icon": ".ico",
    "image/vnd.microsoft.icon": ".ico", "image/tiff": ".tiff",
}

IMG_ATTRS = ("src", "data-src", "data-original", "data-lazy-src",
             "data-lazy", "data-url", "data-image", "data-thumb")

# 分类预设：Wallhaven categories 三位分别是 通用/动漫/人物；
# query 是给 Openverse / Wikimedia Commons 用的搜索词
CATEGORIES = [
    {"key": "beauty",  "name": "美女",     "q": "woman",            "categories": "001",
     "query": "woman portrait"},
    {"key": "handsome", "name": "帅哥",    "q": "man",              "categories": "001",
     "query": "man portrait"},
    {"key": "scenery", "name": "风景",     "q": "landscape nature", "categories": "100",
     "query": "landscape mountains nature"},
    {"key": "anime",   "name": "动漫",     "q": "anime",            "categories": "010",
     "query": "anime illustration"},
    {"key": "games",   "name": "游戏",     "q": "video game",       "categories": "110",
     "query": "video game art"},
    {"key": "movies",  "name": "电影",     "q": "movie",            "categories": "100",
     "query": "movie film still"},
    {"key": "animals", "name": "动物",     "q": "animals",          "categories": "100",
     "query": "wildlife animals"},
    {"key": "cats",    "name": "猫咪",     "q": "cat",              "categories": "100",
     "query": "cat"},
    {"key": "dogs",    "name": "狗狗",     "q": "dog",              "categories": "100",
     "query": "dog"},
    {"key": "cars",    "name": "汽车",     "q": "car",              "categories": "100",
     "query": "sports car"},
    {"key": "motorcycles", "name": "摩托", "q": "motorcycle",       "categories": "100",
     "query": "motorcycle"},
    {"key": "aircraft", "name": "飞机",    "q": "airplane",         "categories": "100",
     "query": "airplane aviation"},
    {"key": "city",    "name": "城市",     "q": "city",             "categories": "100",
     "query": "city skyline night"},
    {"key": "architecture", "name": "建筑", "q": "architecture",    "categories": "100",
     "query": "architecture building"},
    {"key": "space",   "name": "太空",     "q": "space",            "categories": "100",
     "query": "nebula galaxy space"},
    {"key": "ocean",   "name": "海洋",     "q": "ocean sea",        "categories": "100",
     "query": "ocean waves sea"},
    {"key": "forest",  "name": "森林",     "q": "forest",           "categories": "100",
     "query": "forest trees"},
    {"key": "flowers", "name": "花卉",     "q": "flowers",          "categories": "100",
     "query": "flowers"},
    {"key": "food",    "name": "美食",     "q": "food",             "categories": "100",
     "query": "food photography"},
    {"key": "sports",  "name": "运动",     "q": "sports",           "categories": "100",
     "query": "sports action"},
    {"key": "tech",    "name": "科技",     "q": "technology",       "categories": "100",
     "query": "technology"},
    {"key": "abstract", "name": "抽象",    "q": "abstract",         "categories": "100",
     "query": "abstract art"},
    {"key": "minimal", "name": "极简",     "q": "minimalism",       "categories": "100",
     "query": "minimal"},
    {"key": "top",     "name": "精选壁纸", "q": "",                 "categories": "111",
     "sorting": "toplist", "query": "landscape wallpaper"},
]

DEFAULT_CONFIG = {
    "save_dir": os.environ.get("IMAGE_SCRAPER_SAVE_DIR")
    or os.path.join(BASE_DIR, "images"),
    "subdir_by_category": True,
    "concurrency": 8,
    "dedupe": True,
    "custom_categories": [],
    "hidden_categories": [],
    "ui_prefs": {},
    "schedule": {"freq": "", "time": "08:00", "weekday": 0,
                 "body": None, "last_run": ""},
    "site_name": "Alicloud采集工具",
    "ui_username": "admin",
    "ui_password": "",
    "openlist": {
        "enabled": True,
        "url": "",
        "username": "",
        "password": "",
        "remote_dir": "/images",
        "auto_upload": False,
        "delete_after_upload": False,
    },
    "telegram": {"enabled": False, "bot_token": "", "chat_id": ""},
}

# ---------------------------------------------------------------- 配置

_config_lock = threading.Lock()


def load_config():
    cfg = json.loads(json.dumps(DEFAULT_CONFIG))
    if os.path.exists(CONFIG_PATH):
        try:
            with open(CONFIG_PATH, "r", encoding="utf-8") as f:
                saved = json.load(f)
            for k, v in saved.items():
                if isinstance(v, dict) and isinstance(cfg.get(k), dict):
                    cfg[k].update(v)
                else:
                    cfg[k] = v
        except (OSError, ValueError):
            pass
    return cfg


def save_config(cfg):
    with _config_lock:
        parent = os.path.dirname(CONFIG_PATH)
        if parent:
            os.makedirs(parent, exist_ok=True)
        with open(CONFIG_PATH, "w", encoding="utf-8") as f:
            json.dump(cfg, f, ensure_ascii=False, indent=2)
        try:
            os.chmod(CONFIG_PATH, 0o600)
        except OSError:
            pass


CONFIG = load_config()


def all_categories():
    """内置分类（去掉用户隐藏的）+ 用户自定义分类。"""
    hidden = set(CONFIG.get("hidden_categories") or [])
    cats = [dict(c) for c in CATEGORIES if c["key"] not in hidden]
    for c in CONFIG.get("custom_categories") or []:
        if c.get("key") and c.get("name"):
            cats.append({"key": c["key"], "name": c["name"],
                         "q": c.get("q") or c["name"],
                         "categories": "111",
                         "query": c.get("q") or c["name"],
                         "custom": True})
    return cats

# ---------------------------------------------------------------- 通用下载

_ssl_ctx = ssl.create_default_context()


def fetch(url, referer=None, timeout=20, headers_extra=None, data=None,
          method=None):
    headers = {
        "User-Agent": USER_AGENT,
        "Accept": "text/html,application/xhtml+xml,image/*,*/*;q=0.8",
        "Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
        "Accept-Encoding": "gzip",
    }
    if referer:
        headers["Referer"] = referer
    if headers_extra:
        headers.update(headers_extra)
    req = Request(url, headers=headers, data=data, method=method)
    with urlopen(req, timeout=timeout, context=_ssl_ctx) as resp:
        body = resp.read()
        if resp.headers.get("Content-Encoding", "").lower() == "gzip":
            try:
                body = gzip.decompress(body)
            except OSError:
                pass
        ctype = resp.headers.get("Content-Type", "").split(";")[0].strip().lower()
        return body, ctype, resp.geturl()


def decode_html(data, ctype_header=""):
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
    best_url, best_w = None, -1
    for part in srcset.split(","):
        part = part.strip()
        if not part or part.startswith("data:"):
            continue
        pieces = part.split()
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
            best_w, best_url = width, pieces[0]
    return best_url


class ImageLinkParser(HTMLParser):
    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.images = []
        self.links = []
        self._in_style = False

    def handle_starttag(self, tag, attrs):
        a = dict(attrs)
        if tag == "img":
            for attr in IMG_ATTRS:
                if a.get(attr):
                    self.images.append(a[attr])
                    break
            for attr in ("srcset", "data-srcset"):
                if a.get(attr):
                    u = parse_srcset(a[attr])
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
                if os.path.splitext(urlparse(a["href"]).path.lower())[1] in IMAGE_EXTS:
                    self.images.append(a["href"])
        elif tag == "link":
            if "icon" in (a.get("rel") or "").lower() and a.get("href"):
                self.images.append(a["href"])
        elif tag == "meta":
            prop = (a.get("property") or a.get("name") or "").lower()
            if prop in ("og:image", "og:image:url", "twitter:image") and a.get("content"):
                self.images.append(a["content"])
        elif tag == "style":
            self._in_style = True
        style = a.get("style") or ""
        if "url(" in style:
            self.images.extend(re.findall(r"url\(\s*['\"]?([^'\")]+)['\"]?\s*\)", style))

    def handle_endtag(self, tag):
        if tag == "style":
            self._in_style = False

    def handle_data(self, data):
        if self._in_style and "url(" in data:
            self.images.extend(re.findall(r"url\(\s*['\"]?([^'\")]+)['\"]?\s*\)", data))


def image_dimensions(data):
    """从图片文件头解析 (宽, 高)，解析不了返回 None。支持 PNG/JPEG/GIF/WebP/BMP。"""
    try:
        if data[:8] == b"\x89PNG\r\n\x1a\n" and len(data) >= 24:
            return (int.from_bytes(data[16:20], "big"),
                    int.from_bytes(data[20:24], "big"))
        if data[:6] in (b"GIF87a", b"GIF89a") and len(data) >= 10:
            return (int.from_bytes(data[6:8], "little"),
                    int.from_bytes(data[8:10], "little"))
        if data[:2] == b"BM" and len(data) >= 26:
            return (abs(int.from_bytes(data[18:22], "little", signed=True)),
                    abs(int.from_bytes(data[22:26], "little", signed=True)))
        if data[:4] == b"RIFF" and data[8:12] == b"WEBP" and len(data) >= 30:
            kind = data[12:16]
            if kind == b"VP8X":
                return (int.from_bytes(data[24:27], "little") + 1,
                        int.from_bytes(data[27:30], "little") + 1)
            if kind == b"VP8 ":
                return (int.from_bytes(data[26:28], "little") & 0x3FFF,
                        int.from_bytes(data[28:30], "little") & 0x3FFF)
            if kind == b"VP8L":
                bits = int.from_bytes(data[21:25], "little")
                return ((bits & 0x3FFF) + 1, ((bits >> 14) & 0x3FFF) + 1)
            return None
        if data[:2] == b"\xff\xd8":  # JPEG：扫描 SOF 标记
            i = 2
            while i + 9 < len(data):
                if data[i] != 0xFF:
                    i += 1
                    continue
                marker = data[i + 1]
                if marker in (0xC0, 0xC1, 0xC2):
                    return (int.from_bytes(data[i + 7:i + 9], "big"),
                            int.from_bytes(data[i + 5:i + 7], "big"))
                if marker in (0xD8, 0x01) or 0xD0 <= marker <= 0xD7:
                    i += 2
                    continue
                i += 2 + int.from_bytes(data[i + 2:i + 4], "big")
    except Exception:
        return None
    return None


# 画质档位（长边 x 短边，横竖图都算）：图片属于它能达到的最高档，
# 多选表示只要选中档位的图片；一个都不选 = 不限
RESOLUTION_TIERS = [(1280, 720), (1920, 1080), (2560, 1440), (3840, 2160)]


def resolution_tier(width, height):
    """图片的画质档位下标，低于 HD 返回 -1，尺寸未知返回 None。"""
    if not width or not height:
        return None
    long_edge, short_edge = max(width, height), min(width, height)
    tier = -1
    for i, (tw, th) in enumerate(RESOLUTION_TIERS):
        if long_edge >= tw and short_edge >= th:
            tier = i
    return tier


def resolution_ok(width, height, tiers):
    """tiers 是选中的档位下标集合；空集 = 不限，尺寸未知不拦截。"""
    if not tiers:
        return True
    tier = resolution_tier(width, height)
    return tier is None or tier in tiers



def _clean_tag(tag):
    return re.sub(r'[\\/:*?"<>|\s]+', "_", str(tag).strip())[:60].strip("_")

def extract_page_tags(html):
    """抓页面标签：article:tag / keywords / rel=tag / class 含 tag 的链接文本。"""
    tags = []
    for m in re.finditer(
            r'<meta[^>]+(?:property|name)=["\'](?:article:tag|keywords)["\']'
            r'[^>]+content=["\']([^"\']+)["\']', html, re.I):
        tags += [t.strip() for t in re.split(r"[,，]", m.group(1)) if t.strip()]
    for m in re.finditer(
            r'<a[^>]+(?:rel=["\'][^"\']*\btag\b[^"\']*["\']|'
            r'class=["\'][^"\']*\btags?\b[^"\']*["\'])[^>]*>([^<]{1,60})</a>',
            html, re.I):
        t = re.sub(r"^#", "", m.group(1).strip())
        if t:
            tags.append(t)
    out = []
    for t in tags:
        c = _clean_tag(t)
        if c and c not in out:
            out.append(c)
    return out[:10]

def collect_veil_api(page_url, count, log, task=None):
    """veil.ortlinde.com 随机套图 API：抽 count 套，返回 [(url, referer)]。"""
    base = "https://veil.ortlinde.com"
    api = page_url if "/v1/gallery/random" in page_url else \
        base + "/v1/gallery/random"
    # 保留用户填的查询参数（如 category）
    if "?" in page_url and "?" not in api:
        api += "?" + page_url.split("?", 1)[1]
    out, seen_galleries = [], set()
    for i in range(count):
        if task is not None:
            task.wait_if_paused()
        try:
            data, _ct, _f = fetch(api, timeout=30)
            payload = json.loads(data.decode("utf-8", "ignore"))
        except Exception as e:
            log(f"veil API 请求失败 ({e})")
            continue
        gid = payload.get("id")
        if gid in seen_galleries:
            log(f"veil 抽到重复套图 {gid}，跳过")
            continue
        seen_galleries.add(gid)
        images = payload.get("images") or []
        log(f"veil 套图 {i + 1}/{count}「{payload.get('title', gid)}」"
            f"{len(images)} 张")
        tags = [_clean_tag(t) for t in (payload.get("tags") or []) if _clean_tag(t)]
        sub = "veil.ortlinde.com/" + (tags[0] if tags else
              _clean_tag(payload.get("category") or "未分类"))
        log(f"veil 标签：{', '.join(tags) or '无'} → 目录 {sub}")
        for img in images:
            u = img.get("url") or ""
            if u:
                out.append((urljoin(base, u), page_url, sub))
    return out


def collect_from_url(start_url, depth, log, max_pages=50, task=None):
    """从网页抓图片地址，返回 [(url, referer)]。"""
    start_host = urlparse(start_url).netloc
    seen_pages, queue = set(), [(start_url, 0)]
    image_urls, seen_images = [], set()
    while queue and len(seen_pages) < max_pages:
        if task is not None:
            task.wait_if_paused()
        page_url, level = queue.pop(0)
        if page_url in seen_pages:
            continue
        seen_pages.add(page_url)
        try:
            data, ctype, final_url = fetch(page_url)
        except (URLError, HTTPError, OSError) as e:
            log(f"页面打开失败 {page_url} ({e})")
            continue
        if ctype and "html" not in ctype:
            if ctype.startswith("image/") and final_url not in seen_images:
                seen_images.add(final_url)
                image_urls.append((final_url, None))
            continue
        parser = ImageLinkParser()
        html_text = decode_html(data, ctype)
        try:
            parser.feed(html_text)
        except Exception:
            pass
        page_tags = extract_page_tags(html_text)
        page_sub = (start_host + "/" + page_tags[0]) if page_tags else None
        if page_tags:
            log(f"页面标签：{', '.join(page_tags)} → 目录 {page_sub}")
        found = 0
        for raw in parser.images:
            raw = raw.strip()
            if not raw or raw.startswith(("data:", "blob:")):
                continue
            abs_url = urljoin(final_url, raw)
            if urlparse(abs_url).scheme not in ("http", "https"):
                continue
            if abs_url not in seen_images:
                seen_images.add(abs_url)
                image_urls.append((abs_url, final_url, page_sub))
                found += 1
        log(f"页面 {final_url} 找到 {found} 张新图片")
        if level < depth:
            for href in parser.links:
                abs_link = urljoin(final_url, href.strip())
                p = urlparse(abs_link)
                if p.scheme not in ("http", "https") or p.netloc != start_host:
                    continue
                if os.path.splitext(p.path.lower())[1] in IMAGE_EXTS:
                    continue
                clean = abs_link.split("#")[0]
                if clean not in seen_pages:
                    queue.append((clean, level + 1))
    return image_urls


def _wallhaven(preset, keyword, sorting, count, min_size_kb, log,
               tiers=None):
    q = keyword or (preset or {}).get("q", "")
    categories = (preset or {}).get("categories", "111")
    sorting = sorting or (preset or {}).get("sorting", "relevance")
    results, page = [], 1
    while len(results) < count and page <= (200 if count > 500 else 20):
        params = (f"q={quote(q)}&categories={categories}&purity=100"
                  f"&sorting={sorting}&page={page}")
        data, _, _ = fetch(f"https://wallhaven.cc/api/v1/search?{params}",
                           timeout=15)
        payload = json.loads(data.decode("utf-8"))
        items = payload.get("data") or []
        if not items:
            break
        for it in items:
            if min_size_kb and it.get("file_size", 0) < min_size_kb * 1024:
                continue
            if not resolution_ok(it.get("dimension_x"), it.get("dimension_y"),
                                 tiers):
                continue
            results.append((it["path"], "https://wallhaven.cc/"))
            if len(results) >= count:
                break
        meta = payload.get("meta") or {}
        log(f"Wallhaven 第 {page} 页，共 {meta.get('total', '?')} 张，"
            f"已选 {len(results)}/{count}")
        if page >= meta.get("last_page", page):
            break
        page += 1
    return results


def _openverse(preset, keyword, sorting, count, min_size_kb, log,
               tiers=None):
    q = keyword or (preset or {}).get("query", "")
    results, page = [], 1
    while len(results) < count and page <= (100 if count > 500 else 10):
        params = (f"q={quote(q)}&page_size=50&page={page}"
                  f"&license_type=all&filter_dead=false")
        data, _, _ = fetch(f"https://api.openverse.org/v1/images/?{params}",
                           timeout=15)
        payload = json.loads(data.decode("utf-8"))
        items = payload.get("results") or []
        if not items:
            break
        for it in items:
            if not it.get("url"):
                continue
            if min_size_kb and (it.get("filesize") or 0) < min_size_kb * 1024:
                continue
            if not resolution_ok(it.get("width"), it.get("height"),
                                 tiers):
                continue
            results.append((it["url"], "https://openverse.org/"))
            if len(results) >= count:
                break
        log(f"Openverse 第 {page} 页，已选 {len(results)}/{count}")
        if page >= (payload.get("page_count") or page):
            break
        page += 1
    return results


def _commons(preset, keyword, sorting, count, min_size_kb, log,
             tiers=None):
    q = keyword or (preset or {}).get("query", "")
    results, offset = [], 0
    while len(results) < count and offset < (5000 if count > 500 else 500):
        search = quote(f"{q} filetype:bitmap")
        api = ("https://commons.wikimedia.org/w/api.php?action=query"
               f"&format=json&generator=search&gsrsearch={search}"
               f"&gsrnamespace=6&gsrlimit=50&gsroffset={offset}"
               "&prop=imageinfo&iiprop=url|size|mime&iiurlwidth=1920")
        data, _, _ = fetch(api, timeout=15)
        payload = json.loads(data.decode("utf-8"))
        pages = ((payload.get("query") or {}).get("pages") or {}).values()
        if not pages:
            break
        for p in pages:
            ii = (p.get("imageinfo") or [{}])[0]
            if ii.get("mime") not in ("image/jpeg", "image/png", "image/webp"):
                continue
            if min_size_kb and (ii.get("size") or 0) < min_size_kb * 1024:
                continue
            if not resolution_ok(ii.get("width"), ii.get("height"),
                                 tiers):
                continue
            url = ii.get("thumburl") or ii.get("url")
            if url:
                results.append((url, "https://commons.wikimedia.org/"))
            if len(results) >= count:
                break
        log(f"Wikimedia Commons 已选 {len(results)}/{count}")
        cont = (payload.get("continue") or {}).get("gsroffset")
        if cont is None:
            break
        offset = cont
    return results


def collect_from_category(preset, keyword, sorting, count, min_size_kb, log,
                          tiers=None):
    """按分类/关键词搜索图片，多数据源自动兜底，返回 [(url, referer)]。"""
    sources = [("Wallhaven", _wallhaven),
               ("Openverse", _openverse),
               ("Wikimedia Commons", _commons)]
    for name, fn in sources:
        try:
            log(f"正在从 {name} 搜索…")
            results = fn(preset, keyword, sorting, count, min_size_kb, log,
                         tiers)
        except Exception as e:
            log(f"{name} 不可用（{e}），换下一个数据源")
            continue
        if results:
            log(f"使用数据源 {name}，找到 {len(results)} 张")
            return results
        log(f"{name} 没有结果，换下一个数据源")
    return []


def safe_filename(url, ctype):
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

# ---------------------------------------------------------------- OpenList


class OpenListClient:
    """OpenList / AList API 客户端：登录、建目录、上传。"""

    def __init__(self, base_url, username, password):
        self.base = base_url.rstrip("/")
        self.username = username
        self.password = password
        self.token = None

    def _api(self, path, payload=None, method="POST", raw=None,
             headers_extra=None, timeout=60):
        headers = {"User-Agent": USER_AGENT}
        if self.token:
            headers["Authorization"] = self.token
        if headers_extra:
            headers.update(headers_extra)
        data = raw
        if payload is not None:
            data = json.dumps(payload).encode("utf-8")
            headers["Content-Type"] = "application/json"
        req = Request(self.base + path, headers=headers, data=data,
                      method=method)
        with urlopen(req, timeout=timeout, context=_ssl_ctx) as resp:
            body = resp.read()
        return json.loads(body.decode("utf-8")) if body else {}

    def login(self):
        res = self._api("/api/auth/login",
                        {"username": self.username, "password": self.password})
        if res.get("code") != 200:
            raise RuntimeError(f"登录失败: {res.get('message', res)}")
        self.token = res["data"]["token"]
        return True

    def ensure_dir(self, remote_dir):
        """逐级创建远程目录，已存在不报错。"""
        parts = [p for p in remote_dir.split("/") if p]
        cur = ""
        for part in parts:
            cur += "/" + part
            try:
                self._api("/api/fs/mkdir", {"path": cur})
            except Exception:
                pass  # 已存在等情况忽略，上传时再暴露真实错误

    def upload_file(self, local_path, remote_dir):
        if not self.token:
            self.login()
        name = os.path.basename(local_path)
        remote_path = remote_dir.rstrip("/") + "/" + name
        with open(local_path, "rb") as f:
            data = f.read()
        headers = {
            "File-Path": quote(remote_path),
            "Content-Length": str(len(data)),
            "Content-Type": "application/octet-stream",
        }
        try:
            res = self._api("/api/fs/put", raw=data, method="PUT",
                            headers_extra=headers, timeout=300)
        except HTTPError as e:
            if e.code == 401:  # token 过期，重新登录再试一次
                self.token = None
                self.login()
                res = self._api("/api/fs/put", raw=data, method="PUT",
                                headers_extra=headers, timeout=300)
            else:
                raise
        if res.get("code") != 200:
            raise RuntimeError(f"上传失败 {name}: {res.get('message', res)}")
        return remote_path

# ---------------------------------------------------------------- 去重索引
# 索引文件放在保存目录下，记录已下载图片的 URL 和内容哈希，
# 服务重启、隔天再爬同一分类都不会重复下载。
# 结构: {"hashes": {md5: {"rel": 相对路径, "uploaded": 是否已上传后删本地}},
#        "urls": {url: md5}}

INDEX_NAME = ".image_hashes.json"


def _index_path(save_root):
    return os.path.join(save_root, INDEX_NAME)


def load_hash_index(save_root, log=lambda *a: None):
    index = {"hashes": {}, "urls": {}}
    path = _index_path(save_root)
    if os.path.exists(path):
        try:
            with open(path, "r", encoding="utf-8") as f:
                saved = json.load(f)
            index["hashes"] = saved.get("hashes") or {}
            index["urls"] = saved.get("urls") or {}
            if saved.get("no_scan"):
                index["no_scan"] = True
        except Exception:
            pass
    # 清理：本地文件已不存在且不是「上传后删除」的记录，视为用户手动删除，
    # 允许以后重新下载
    dead = {h for h, info in index["hashes"].items()
            if not info.get("uploaded")
            and not os.path.isfile(os.path.join(save_root, info.get("rel", "")))}
    for h in dead:
        del index["hashes"][h]
    if dead:
        index["urls"] = {u: h for u, h in index["urls"].items()
                         if h not in dead}
    # 扫描保存目录里索引还没记录的图片（旧版本下载的、手动拷入的），补建索引
    known = {info.get("rel") for info in index["hashes"].values()}
    added = 0
    if os.path.isdir(save_root) and not index.get("no_scan"):
        for root, _dirs, files in os.walk(save_root):
            for name in files:
                if os.path.splitext(name.lower())[1] not in IMAGE_EXTS:
                    continue
                full = os.path.join(root, name)
                rel = os.path.relpath(full, save_root).replace(os.sep, "/")
                if rel in known:
                    continue
                try:
                    digest = hashlib.md5()
                    with open(full, "rb") as f:
                        for chunk in iter(lambda: f.read(1 << 20), b""):
                            digest.update(chunk)
                except OSError:
                    continue
                index["hashes"].setdefault(
                    digest.hexdigest(), {"rel": rel, "uploaded": False})
                added += 1
    if added:
        log(f"去重索引补建：扫描到 {added} 张已有图片")
        save_hash_index(save_root, index)
    return index


def save_hash_index(save_root, index):
    try:
        os.makedirs(save_root, exist_ok=True)
        tmp = _index_path(save_root) + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(index, f, ensure_ascii=False)
        os.replace(tmp, _index_path(save_root))
    except OSError:
        pass


def mark_uploaded(save_root, rel):
    """文件上传后删本地时标记索引，避免以后重新下载。"""
    index = load_hash_index(save_root)
    for info in index["hashes"].values():
        if info.get("rel") == rel:
            info["uploaded"] = True
    save_hash_index(save_root, index)


# ---------------------------------------------------------------- 任务


class Task:
    _seq = 0
    _seq_lock = threading.Lock()

    def __init__(self, title):
        with Task._seq_lock:
            Task._seq += 1
            self.id = Task._seq
        self.title = title
        self.status = "running"      # running / done / failed
        self.total = 0
        self.done = 0
        self.ok = 0
        self.skipped = 0
        self.failed = 0
        self.uploaded = 0
        self.upload_total = 0
        self.upload_done = 0
        self.upload_failed = 0
        self.upload_skipped = 0
        self.deduped = 0
        self.deleted = 0
        self.retrying = 0
        self.logs = []
        self.created_at = time.strftime("%H:%M:%S")
        self.lock = threading.Lock()
        self.paused = False
        self.cancelled = False
        self.urls = []       # [{url, state: pending/active/done}]
        self.current = ""    # 当前来源提示
        self._resume = threading.Event()
        self._resume.set()

    def pause(self):
        self.paused = True
        self._resume.clear()
        self.log("已暂停")

    def resume(self):
        self.paused = False
        self._resume.set()
        self.log("已继续")

    def wait_if_paused(self):
        self._resume.wait()

    def cancel(self):
        self.cancelled = True
        self.paused = False
        self._resume.set()
        self.log("已取消")

    def log(self, msg):
        with self.lock:
            self.logs.append(f"[{time.strftime('%H:%M:%S')}] {msg}")
            self.logs = self.logs[-80:]

    def to_dict(self):
        with self.lock:
            return {
                "id": self.id, "title": self.title,
                "status": ("cancelled" if self.cancelled else
                           "paused" if self.status == "running"
                           and self.paused else self.status),
                "total": self.total, "done": self.done, "ok": self.ok,
                "skipped": self.skipped, "failed": self.failed,
                "uploaded": self.uploaded, "upload_total": self.upload_total,
                "upload_done": self.upload_done,
                "upload_failed": self.upload_failed,
                "upload_skipped": self.upload_skipped,
                "deduped": self.deduped, "deleted": self.deleted,
                "body": getattr(self, "body", {}),
                "retrying": self.retrying, "logs": list(self.logs[-30:]),
                "urls": [dict(u) for u in self.urls],
                "current": self.current,
                "created_at": self.created_at,
            }


TASKS = []
TASKS_LOCK = threading.Lock()


def _retry_upload(client, path, remote_dir, retries, log, task=None):
    for attempt in range(retries + 1):
        try:
            client.upload_file(path, remote_dir)
            return
        except Exception:
            if attempt >= retries:
                raise
            if task is not None:
                task.retrying += 1
            log(f"上传重试 {attempt + 1}/{retries} "
                f"{os.path.basename(path)}")
            time.sleep(min(2 * (attempt + 1), 10))


def run_crawl_task(task, opts):
    try:
        cfg = CONFIG
        save_root = opts.get("save_dir") or cfg["save_dir"]
        subdir = opts.get("subdir") or ""
        if cfg.get("subdir_by_category") and subdir:
            save_dir = os.path.join(save_root, subdir)
        else:
            save_dir = save_root
        os.makedirs(save_dir, exist_ok=True)

        tiers = opts.get("tiers") or set()
        images, seen_urls = [], set()

        def add_found(found, sub):
            for item in found:
                u, ref = item[0], item[1]
                isub = item[2] if len(item) > 2 and item[2] else sub
                if u not in seen_urls:
                    seen_urls.add(u)
                    images.append((u, ref, isub))

        # 来源一：分类 / 关键词
        keyword = opts.get("keyword", "")
        keys = opts.get("categories") or []
        presets = [c for c in all_categories() if c["key"] in keys]
        if keyword:
            task.current = f"关键词「{keyword}」正在采集中"
            task.log(f"关键词「{keyword}」搜索中…")
            add_found(collect_from_category(
                presets[0] if presets else None, keyword,
                opts.get("sorting", ""), opts.get("count") or 10 ** 9,
                opts.get("min_size_kb", 0), task.log, tiers), None)
        if not keyword or presets:
            for preset in presets:
                task.current = f"分类「{preset['name']}」正在采集中"
                task.log(f"分类「{preset['name']}」搜索中…")
                sub = re.sub(r'[\\/:*?"<>|\s]+', "_", preset["name"])
                add_found(collect_from_category(
                    preset, "", opts.get("sorting", ""),
                    opts.get("count") or 10 ** 9, opts.get("min_size_kb", 0),
                    task.log, tiers), sub)
        # 来源二：网址（可多个）
        crawl_all = opts.get("crawl_all")
        url_images = []
        page_urls = opts.get("urls") or []
        task.urls = [{"url": u, "state": "pending"} for u in page_urls]

        def crawl_one_url(idx, page_url):
            task.urls[idx]["state"] = "active"
            task.current = f"{page_url} 正在采集中"
            host = urlparse(page_url).netloc
            if "veil.ortlinde.com" in host:
                n = opts.get("count") or 10
                task.log(f"veil API 采集 {page_url}（抽 {n} 套）")
                found = collect_veil_api(page_url, n, task.log, task=task)
            elif crawl_all:
                task.log(f"整站采集 {page_url}（递归所有同站页面，"
                         f"最多 2000 页）")
                found = collect_from_url(page_url, 999, task.log,
                                         max_pages=2000, task=task)
            else:
                task.log(f"采集 {page_url}")
                found = collect_from_url(page_url, opts.get("depth", 0),
                                         task.log, task=task)
            task.urls[idx]["state"] = "done"
            return host, found

        if opts.get("url_parallel") and len(page_urls) > 1:
            task.log(f"{len(page_urls)} 个网址同时采集")
            with ThreadPoolExecutor(
                    max_workers=min(len(page_urls), 8)) as pool:
                results = list(pool.map(
                    lambda p: crawl_one_url(p[0], p[1]),
                    enumerate(page_urls)))
        else:
            results = [crawl_one_url(i, u)
                       for i, u in enumerate(page_urls)]
        for host, found in results:
            for item in found:
                u, ref = item[0], item[1]
                sub = item[2] if len(item) > 2 and item[2] else host
                if u not in seen_urls:
                    seen_urls.add(u)
                    url_images.append((u, ref, sub))
        if crawl_all or not opts.get("url_count"):
            images.extend(url_images)
            images = images[:20000]
        else:
            images.extend(url_images[:opts["url_count"]])
            images = images[:1000]

        task.total = len(images)
        task.current = "正在下载图片"
        task.log(f"共 {len(images)} 张，保存到 {save_dir}")
        if not images:
            task.status = "done"
            return

        min_bytes = opts.get("min_size_kb", 0) * 1024
        max_bytes = opts.get("max_size_kb", 0) * 1024
        allowed = opts.get("allowed_exts")
        dedupe = cfg.get("dedupe", True)
        index = load_hash_index(save_root, task.log) if dedupe else None
        if dedupe:
            task.log(f"去重索引已有 {len(index['hashes'])} 张，"
                     "已下载的会自动跳过")
        seen_hashes, used_names = set(), set()
        known_names = set()
        if dedupe and index:
            for info in index["hashes"].values():
                known_names.add(os.path.basename(info.get("rel", "")))
        state_lock = threading.Lock()
        throttle_lock = threading.Lock()
        throttle_last = [0.0]
        freq_lock = threading.Lock()
        freq_times = []
        saved_files = []
        upload_queue = queue.Queue()

        def download_one(item):
            url, referer, item_subdir = item
            sub = item_subdir if item_subdir is not None else subdir
            if cfg.get("subdir_by_category") and sub:
                item_dir = os.path.join(save_root, sub)
            else:
                item_dir = save_root
            os.makedirs(item_dir, exist_ok=True)
            task.wait_if_paused()
            if opts.get("test_only"):
                with state_lock:
                    task.done += 1
                    task.ok += 1
                return "测试采集"
            if task.cancelled:
                with state_lock:
                    task.done += 1
                return "已取消"
            if opts.get("interval"):
                with throttle_lock:
                    wait = throttle_last[0] + opts["interval"] - time.time()
                    if wait > 0:
                        time.sleep(wait)
                    throttle_last[0] = time.time()
            if dedupe and url in index["urls"]:
                with state_lock:
                    task.skipped += 1
                    task.done += 1
                task.deduped += 1
                return f"跳过（已下载过）{url}"
            # 下载前去重：文件名已在索引里就直接跳过，不下载
            url_name = os.path.basename(urlparse(url).path)
            if dedupe and url_name and url_name in known_names:
                with state_lock:
                    task.skipped += 1
                    task.done += 1
                task.deduped += 1
                return f"跳过（已下载过）{url_name}"
            if opts.get("allowed_exts") and url_name:
                ext0 = os.path.splitext(url_name.lower())[1]
                if ext0 in IMAGE_EXTS and ext0 not in opts["allowed_exts"]:
                    with state_lock:
                        task.skipped += 1
                        task.done += 1
                    return f"跳过（格式不符）{url_name}"
            freq = opts.get("freq")
            if freq:
                window, limit = freq
                while True:
                    with freq_lock:
                        now = time.time()
                        while freq_times and freq_times[0] <= now - window:
                            freq_times.pop(0)
                        if len(freq_times) < limit:
                            freq_times.append(now)
                            break
                        wait = freq_times[0] + window - now
                    time.sleep(min(wait, 5))
            retries = opts.get("retry_count", 0)
            for attempt in range(retries + 1):
                try:
                    data, ctype, _ = fetch(url, referer=referer, timeout=30)
                    break
                except (URLError, HTTPError, OSError) as e:
                    if attempt >= retries:
                        with state_lock:
                            task.failed += 1
                            task.done += 1
                        return f"失败 {url} ({e})"
                    task.retrying += 1
                    task.log(f"重试 {attempt + 1}/{retries} {url}")
                    time.sleep(min(2 * (attempt + 1), 10))
            ext = os.path.splitext(urlparse(url).path.lower())[1]
            if ctype and not ctype.startswith("image/") and ext not in IMAGE_EXTS:
                with state_lock:
                    task.skipped += 1
                    task.done += 1
                return f"跳过（不是图片）{url}"
            if len(data) < opts.get("min_size_kb", 0) * 1024:
                with state_lock:
                    task.skipped += 1
                    task.done += 1
                return f"跳过（太小 {len(data)//1024}KB）{url}"
            if opts.get("max_size_kb", 0) and len(data) > opts["max_size_kb"] * 1024:
                with state_lock:
                    task.skipped += 1
                    task.done += 1
                return f"跳过（太大 {len(data)//1024}KB）{url}"
            orientations = opts.get("orientations") or set()
            tiers = opts.get("tiers") or set()
            if tiers or orientations:
                dims = image_dimensions(data)
                if dims and tiers and not resolution_ok(
                        dims[0], dims[1], tiers):
                    with state_lock:
                        task.skipped += 1
                        task.done += 1
                    return f"跳过（画质 {dims[0]}x{dims[1]} 不在选中档位）{url}"
                if dims and orientations:
                    w, h = dims
                    orient = ("landscape" if w > h else
                              "portrait" if h > w else "square")
                    if orient not in orientations:
                        label = {"landscape": "横屏", "portrait": "竖屏",
                                 "square": "方图"}[orient]
                        with state_lock:
                            task.skipped += 1
                            task.done += 1
                        return f"跳过（方向 {label} {w}x{h} 不在选中）{url}"
            digest = hashlib.md5(data).hexdigest()
            name = safe_filename(url, ctype)
            if opts.get("allowed_exts") and os.path.splitext(name)[1] not in opts["allowed_exts"]:
                with state_lock:
                    task.skipped += 1
                    task.done += 1
                return f"跳过（格式不符）{name}"
            with state_lock:
                if digest in seen_hashes:
                    task.skipped += 1
                    task.done += 1
                    task.deduped += 1
                    return f"跳过（内容重复）{name}"
                if dedupe and digest in index["hashes"]:
                    index["urls"][url] = digest
                    task.skipped += 1
                    task.done += 1
                    task.deduped += 1
                    return f"跳过（已下载过，内容相同）{name}"
                seen_hashes.add(digest)
                if (name in used_names
                        or os.path.exists(os.path.join(item_dir, name))):
                    root, e = os.path.splitext(name)
                    name = f"{root}_{digest[:8]}{e}"
                used_names.add(name)
            path = os.path.join(item_dir, name)
            try:
                with open(path, "wb") as f:
                    f.write(data)
            except OSError as e:
                with state_lock:
                    task.failed += 1
                    task.done += 1
                return f"失败（写入）{name} ({e})"
            with state_lock:
                task.ok += 1
                task.done += 1
                saved_files.append(path)
                known_names.add(name)
                upload_queue.put(path)
                if dedupe:
                    rel = os.path.relpath(path, save_root).replace(os.sep, "/")
                    index["hashes"][digest] = {"rel": rel, "uploaded": False}
                    index["urls"][url] = digest
            return f"完成 {name} ({len(data)/1024:.0f}KB)"

        interval = opts.get("interval") or 0
        if interval:
            task.log(f"采集间隔 {interval} 秒")
        workers = max(1, min(int(cfg.get("concurrency") or 8), 64))
        task.log(f"下载并发数 {workers}")

        # 上传流水线：下载完成一张就上传一张，计数实时更新
        ol_cfg = cfg.get("openlist", {})
        upload_enabled = bool(opts.get("upload"))
        task.upload_total = task.total
        uploader = None
        if upload_enabled:
            if not ol_cfg.get("enabled", True):
                task.log("OpenList 已关闭，跳过上传")
                upload_enabled = False
            elif not (ol_cfg.get("url") and ol_cfg.get("username")):
                task.log("未配置 OpenList，跳过上传")
                upload_enabled = False
        if upload_enabled:
            base_remote = ol_cfg.get("remote_dir", "/images").rstrip("/")

            def upload_worker():
                client = OpenListClient(ol_cfg["url"], ol_cfg["username"],
                                        ol_cfg["password"])
                try:
                    client.login()
                except Exception as e:
                    task.log(f"OpenList 连接失败 ({e})")
                    while True:
                        path = upload_queue.get()
                        if path is None:
                            return
                        task.upload_failed += 1
                        task.upload_done += 1
                ensured = set()
                while True:
                    path = upload_queue.get()
                    if path is None:
                        return
                    task.wait_if_paused()
                    if task.cancelled:
                        task.upload_done += 1
                        continue
                    rel_dir = os.path.relpath(os.path.dirname(path),
                                              save_root)
                    remote_dir = base_remote
                    if rel_dir != ".":
                        remote_dir += "/" + rel_dir.replace(os.sep, "/")
                    try:
                        if remote_dir not in ensured:
                            client.ensure_dir(remote_dir)
                            ensured.add(remote_dir)
                        _retry_upload(client, path, remote_dir,
                                      opts.get("retry_count", 0),
                                      task.log, task)
                        task.uploaded += 1
                        task.upload_done += 1
                        task.log(f"已上传 {os.path.basename(path)}")
                        if ol_cfg.get("delete_after_upload"):
                            os.remove(path)
                            task.deleted += 1
                            if dedupe:
                                rel = os.path.relpath(
                                    path, save_root).replace(os.sep, "/")
                                for info in index["hashes"].values():
                                    if info.get("rel") == rel:
                                        info["uploaded"] = True
                            task.log(f"已删除本地 {os.path.basename(path)}")
                    except Exception as e:
                        task.upload_failed += 1
                        task.upload_done += 1
                        task.log(f"上传失败 {os.path.basename(path)} ({e})")

            uploader = threading.Thread(target=upload_worker, daemon=True)
            uploader.start()

        download_queue = queue.Queue()
        for it in images:
            download_queue.put(it)
        task._sources = {
            "categories": set(opts.get("categories") or []),
            "keyword": opts.get("keyword") or "",
            "urls": set(opts.get("urls") or []),
        }

        def add_source(body):
            """暂停期间新增分类/关键词/网址，继续时追加采集。"""
            new_opts, _t, err = build_crawl_opts(body)
            if err:
                return
            added = []
            src = task._sources
            for preset in [c for c in all_categories()
                           if c["key"] in (new_opts.get("categories") or [])
                           and c["key"] not in src["categories"]]:
                src["categories"].add(preset["key"])
                task.current = f"分类「{preset['name']}」正在采集中"
                task.log(f"新增分类「{preset['name']}」搜索中…")
                sub = re.sub(r'[\\/:*?"<>|\s]+', "_", preset["name"])
                for u, ref in collect_from_category(
                        preset, "", new_opts.get("sorting", ""),
                        new_opts.get("count") or 10 ** 9,
                        new_opts.get("min_size_kb", 0), task.log,
                        new_opts.get("tiers") or set()):
                    if u not in seen_urls:
                        seen_urls.add(u)
                        added.append((u, ref, sub))
            kw = new_opts.get("keyword") or ""
            if kw and kw != src["keyword"]:
                src["keyword"] = kw
                task.current = f"关键词「{kw}」正在采集中"
                task.log(f"新增关键词「{kw}」搜索中…")
                for u, ref in collect_from_category(
                        None, kw, new_opts.get("sorting", ""),
                        new_opts.get("count") or 10 ** 9,
                        new_opts.get("min_size_kb", 0), task.log,
                        new_opts.get("tiers") or set()):
                    if u not in seen_urls:
                        seen_urls.add(u)
                        added.append((u, ref, None))
            for page_url in new_opts.get("urls") or []:
                if page_url in src["urls"]:
                    continue
                src["urls"].add(page_url)
                task.urls.append({"url": page_url, "state": "active"})
                task.current = f"{page_url} 正在采集中"
                task.log(f"新增网址采集 {page_url}")
                found = collect_veil_api(
                    page_url, new_opts.get("count") or 10, task.log,
                    task=task) if "veil.ortlinde.com" in page_url else \
                    collect_from_url(
                    page_url,
                    999 if new_opts.get("crawl_all")
                    else new_opts.get("depth", 0),
                    task.log,
                    max_pages=2000 if new_opts.get("crawl_all") else 50,
                    task=task)
                task.urls[-1]["state"] = "done"
                host = urlparse(page_url).netloc
                for item in found:
                    u, ref = item[0], item[1]
                    isub = item[2] if len(item) > 2 and item[2] else host
                    if u not in seen_urls:
                        seen_urls.add(u)
                        added.append((u, ref, isub))
            if added:
                task.total += len(added)
                task.upload_total = task.total
                for it in added:
                    download_queue.put(it)
                task.log(f"已追加 {len(added)} 张到采集队列")
            task.current = "正在下载图片"

        task.add_source = add_source
        task._adding = threading.Event()

        def download_worker():
            while True:
                it = download_queue.get()
                if it is None:
                    return
                try:
                    task.log(download_one(it))
                except Exception as e:
                    task.log(f"失败 {it[0]} ({e})")

        dl_threads = [threading.Thread(target=download_worker, daemon=True)
                      for _ in range(workers)]
        for t in dl_threads:
            t.start()
        while True:
            if download_queue.empty() and not task._adding.is_set():
                # 等正在下载的完成：done 达到 total 且队列空
                if task.done >= task.total or task.cancelled:
                    break
            time.sleep(0.5)
        for _ in dl_threads:
            download_queue.put(None)
        for t in dl_threads:
            t.join()
        if dedupe:
            save_hash_index(save_root, index)
        if uploader:
            upload_queue.put(None)
            uploader.join()
        else:
            task.upload_skipped = len(saved_files)
            task.upload_done = len(saved_files)
        task.upload_total = task.upload_done

        if dedupe:
            save_hash_index(save_root, index)
        task.status = "cancelled" if task.cancelled else "done"
        task.log(f"任务{'已取消' if task.cancelled else '完成'}：成功 {task.ok}，跳过 {task.skipped}，"
                 f"失败 {task.failed}，已上传 {task.uploaded}")
    except Exception as e:
        task.status = "failed"
        task.log(f"任务出错: {e}")
    finally:
        clear_pending()
        site = CONFIG.get("site_name") or "Alicloud采集工具"
        if task.status == "done":
            tg_notify(f"✅ {site} 任务完成：{task.title}\n"
                      f"成功 {task.ok}，跳过 {task.skipped}，"
                      f"失败 {task.failed}，已上传 {task.uploaded}")
        elif task.status == "failed":
            tg_notify(f"❌ {site} 任务失败：{task.title}")


TG_KEYBOARD = {"inline_keyboard": [[
    {"text": "▶️ 开始采集", "callback_data": "crawl"},
    {"text": "⏸ 暂停采集", "callback_data": "pause"},
    {"text": "▶ 继续采集", "callback_data": "resume"},
    {"text": "📊 状态", "callback_data": "status"},
]]}


def _tg_api(token, method, payload, timeout=15):
    req = Request(f"https://api.telegram.org/bot{token}/{method}",
                  data=json.dumps(payload).encode(),
                  headers={"Content-Type": "application/json"})
    with urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode())


def tg_notify(text, buttons=True):
    """Telegram 推送（带控制按钮）。"""
    tg = CONFIG.get("telegram") or {}
    if not tg.get("enabled"):
        return False, "未启用"
    token = (tg.get("bot_token") or "").strip()
    chat_id = str(tg.get("chat_id") or "").strip()
    if not token or not chat_id:
        return False, "未填写 Bot Token 或 Chat ID"
    try:
        payload = {"chat_id": chat_id, "text": text}
        if buttons:
            payload["reply_markup"] = TG_KEYBOARD
        ok = _tg_api(token, "sendMessage", payload).get("ok")
        return bool(ok), "" if ok else "Telegram 返回失败"
    except Exception as e:
        return False, str(e)


def tg_handle(action):
    """处理 TG 按钮/命令，返回回复文本。"""
    site = CONFIG.get("site_name") or "Alicloud采集工具"
    with TASKS_LOCK:
        tasks = list(TASKS)
    active = next((t for t in tasks if t.status == "running"), None)
    if action == "crawl":
        if active and not active.paused:
            return f"⏳ 已有任务进行中：{active.title}"
        body = CONFIG.get("last_crawl") or \
            (CONFIG.get("schedule") or {}).get("body")
        if not body:
            return "⚠️ 还没有采集设置，先在网页点一次开始采集"
        opts, title, error = build_crawl_opts(body)
        if error:
            return f"⚠️ {error}"
        start_task(title, opts, body)
        return f"▶️ 已开始采集：{title}"
    if action == "pause":
        if active and not active.paused:
            active.pause()
            return f"⏸ 已暂停：{active.title}"
        return "没有进行中的任务"
    if action == "resume":
        if active and active.paused:
            active.resume()
            return f"▶ 已继续：{active.title}"
        return "没有已暂停的任务"
    if action == "status":
        if not tasks:
            return f"📊 {site}：暂无任务"
        t = tasks[0]
        state = {"running": "已暂停" if t.paused else "进行中",
                 "done": "已完成", "failed": "失败"}.get(t.status, t.status)
        return (f"📊 {site}\n{t.title}（{state}）\n"
                f"进度 {t.done}/{t.total}，成功 {t.ok}，"
                f"跳过 {t.skipped}，失败 {t.failed}，已上传 {t.uploaded}")
    return "命令：/crawl 开始 /pause 暂停 /resume 继续 /status 状态"


def tg_bot_loop():
    """长轮询 TG 消息，处理按钮和命令（仅限配置的 Chat ID）。"""
    offset = 0
    while True:
        tg = CONFIG.get("telegram") or {}
        token = (tg.get("bot_token") or "").strip()
        chat_id = str(tg.get("chat_id") or "").strip()
        if not tg.get("enabled") or not token or not chat_id:
            time.sleep(10)
            continue
        try:
            resp = _tg_api(token, "getUpdates",
                           {"offset": offset, "timeout": 25}, timeout=35)
            for upd in resp.get("result") or []:
                offset = upd["update_id"] + 1
                action = None
                cb = upd.get("callback_query")
                if cb:
                    if str((cb.get("message") or {}).get("chat", {})
                           .get("id")) != chat_id:
                        continue
                    action = cb.get("data")
                    try:
                        _tg_api(token, "answerCallbackQuery",
                                {"callback_query_id": cb["id"]})
                    except Exception:
                        pass
                else:
                    msg = upd.get("message") or {}
                    if str((msg.get("chat") or {}).get("id")) != chat_id:
                        continue
                    text = (msg.get("text") or "").strip().lower()
                    action = {"/crawl": "crawl", "/start": "status",
                              "/pause": "pause", "/resume": "resume",
                              "/status": "status"}.get(
                                  text.split("@")[0])
                if action:
                    tg_notify(tg_handle(action))
        except Exception:
            time.sleep(10)


PENDING_PATH = os.path.join(
    os.path.dirname(CONFIG_PATH) or ".", "pending_task.json")


def save_pending(body):
    """记录未完成任务参数，重启后自动续采。"""
    try:
        os.makedirs(os.path.dirname(PENDING_PATH) or ".", exist_ok=True)
        with open(PENDING_PATH, "w", encoding="utf-8") as f:
            json.dump(body, f, ensure_ascii=False)
    except OSError:
        pass


def clear_pending():
    try:
        os.remove(PENDING_PATH)
    except OSError:
        pass


def start_task(title, opts, body=None, queue=False):
    task = Task(title)
    task.opts = opts
    task.queued = queue
    task.body = body or {}
    with TASKS_LOCK:
        TASKS.insert(0, task)
        del TASKS[20:]
    if body is not None:
        save_pending(body)
        CONFIG["last_crawl"] = body
        save_config(CONFIG)
        site = CONFIG.get("site_name") or "Alicloud采集工具"
        threading.Thread(
            target=tg_notify,
            args=(f"▶️ {site} 开始采集：{title}",),
            daemon=True).start()
    if queue:
        task.status = "queued"
        task.log("已加入队列，等待前面的任务完成")

        def queued_run():
            while True:
                with TASKS_LOCK:
                    others = [t for t in TASKS
                              if t is not task and t.status == "running"]
                    earlier = [t for t in TASKS
                               if t is not task and t.status == "queued"
                               and t.id < task.id]
                if not others and not earlier:
                    break
                time.sleep(2)
            task.status = "running"
            run_crawl_task(task, opts)

        threading.Thread(target=queued_run, daemon=True).start()
    else:
        threading.Thread(target=run_crawl_task, args=(task, opts),
                         daemon=True).start()
    return task

# ---------------------------------------------------------------- Web 服务

SESSIONS = set()


def list_local_files(save_root):
    """列出保存目录（含一层子目录）里的图片，最新在前。"""
    items = []
    if not os.path.isdir(save_root):
        return items
    for root, dirs, files in os.walk(save_root):
        depth = os.path.relpath(root, save_root).count(os.sep)
        if depth > 1:
            dirs[:] = []
            continue
        for name in files:
            if os.path.splitext(name.lower())[1] not in IMAGE_EXTS:
                continue
            path = os.path.join(root, name)
            try:
                st = os.stat(path)
            except OSError:
                continue
            rel = os.path.relpath(path, save_root)
            items.append({"name": name, "rel": rel.replace(os.sep, "/"),
                          "size_kb": st.st_size // 1024,
                          "mtime": int(st.st_mtime)})
    items.sort(key=lambda x: -x["mtime"])
    return items[:120]


def _parse_interval(value):
    try:
        return max(0.0, min(float(value or 0), 7 * 86400))
    except (TypeError, ValueError):
        return 0.0


def _parse_freq(value):
    """解析采集频率，如 300s/100次、60/10、300s/100 -> (窗口秒, 次数)。"""
    if not value:
        return None
    m = re.match(r"^\s*(\d+(?:\.\d+)?)\s*s?\s*/\s*(\d+)\s*(?:次)?\s*$",
                 str(value))
    if not m:
        return None
    window, count = float(m.group(1)), int(m.group(2))
    if window <= 0 or count <= 0:
        return None
    return (window, count)


def build_crawl_opts(body):
    """把采集请求参数整理成任务 opts，返回 (opts, title, error)。"""
    def parse_limit(key, default):
        if key not in body:
            return default
        try:
            return max(0, int(body.get(key) or 0))
        except (TypeError, ValueError):
            return 0

    opts = {
        "count": parse_limit("count", 24),
        "url_count": parse_limit("url_count", 0),
        "depth": max(0, min(int(body.get("depth") or 0), 3)),
        "min_size_kb": max(0, int(body.get("min_size_kb") or 0)),
        "max_size_kb": max(0, int(body.get("max_size_kb") or 0)),
        "upload": bool(CONFIG["openlist"].get("enabled", True))
        and not body.get("test_only"),
        "test_only": bool(body.get("test_only")),
        "sorting": body.get("sorting") or "",
        "crawl_all": bool(body.get("crawl_all")),
        "url_parallel": bool(body.get("url_parallel")),
        "retry_count": max(0, min(int(body.get("retry_count") or 0), 50)),
        "freq": _parse_freq(body.get("freq")),
        "interval": _parse_interval(body.get("interval")),
        "orientations": {o for o in (body.get("orientations") or [])
                         if o in ("landscape", "portrait", "square")},
    }
    tier_by_value = {f"{w}x{h}": i
                     for i, (w, h) in enumerate(RESOLUTION_TIERS)}
    picked = body.get("resolutions")
    if isinstance(picked, list):
        opts["tiers"] = {tier_by_value[v] for v in picked
                         if v in tier_by_value}
    else:
        res = (body.get("resolution") or "").strip().lower()
        if res in tier_by_value:
            opts["tiers"] = set(range(tier_by_value[res],
                                      len(RESOLUTION_TIERS)))
    ext = (body.get("ext") or "").strip()
    if ext:
        opts["allowed_exts"] = {"." + e.strip().lower().lstrip(".")
                                for e in ext.split(",") if e.strip()}
        if ".jpg" in opts["allowed_exts"]:
            opts["allowed_exts"].add(".jpeg")
        if ".tiff" in opts["allowed_exts"]:
            opts["allowed_exts"].add(".tif")
    keyword = (body.get("keyword") or "").strip()
    keys = body.get("categories")
    if not isinstance(keys, list):
        keys = [body.get("category")] if body.get("category") else []
    presets = [c for c in all_categories() if c["key"] in keys]
    opts["categories"] = [c["key"] for c in presets]
    opts["keyword"] = keyword
    if opts["crawl_all"]:
        opts["categories"] = []
        opts["keyword"] = ""
    raw = body.get("urls")
    if isinstance(raw, str):
        raw = raw.splitlines()
    if not raw:
        raw = (body.get("url") or "").splitlines()
    urls = []
    for line in raw or []:
        u = (line or "").strip()
        if not u:
            continue
        if not urlparse(u).scheme:
            u = "https://" + u
        if u not in urls:
            urls.append(u)
    opts["urls"] = urls[:50]
    if not keyword and not presets and not urls:
        return None, None, "请选择分类、填关键词或填网址"
    opts["subdir"] = (re.sub(r'[\\/:*?"<>|\s]+', "_", keyword)
                      if keyword else "")
    parts = []
    if keyword:
        parts.append(f"关键词「{keyword}」")
    if presets:
        if len(presets) == 1:
            parts.append(presets[0]["name"])
        elif len(presets) == len(all_categories()):
            parts.append(f"全部{len(presets)}个分类")
        else:
            name = "+".join(c["name"] for c in presets[:4])
            if len(presets) > 4:
                name += f"等{len(presets)}个分类"
            parts.append(name)
    if urls:
        parts.append(f"{len(opts['urls'])}个网址")
    title = "采集 · " + " + ".join(parts)
    return opts, title, None


class Handler(BaseHTTPRequestHandler):
    server_version = "ImageScraperUI/1.0"

    def log_message(self, fmt, *args):
        pass  # 安静一点

    # ---------- 工具 ----------
    def send_json(self, obj, code=200):
        body = json.dumps(obj, ensure_ascii=False).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def read_json(self):
        length = int(self.headers.get("Content-Length") or 0)
        if not length:
            return {}
        try:
            return json.loads(self.rfile.read(length).decode("utf-8"))
        except ValueError:
            return {}

    def authed(self):
        if not CONFIG.get("ui_password"):
            return True
        cookie = self.headers.get("Cookie") or ""
        m = re.search(r"session=([\w\-]+)", cookie)
        return bool(m and m.group(1) in SESSIONS)

    # ---------- GET ----------
    def do_GET(self):
        parsed = urlparse(self.path)
        path = parsed.path
        if path == "/":
            if not CONFIG.get("ui_password"):
                return self.serve_html(REGISTER_HTML)
            if not self.authed():
                return self.serve_html(LOGIN_HTML)
            return self.serve_html(UI_HTML)
        if not self.authed():
            return self.send_json({"error": "unauthorized"}, 401)
        if path == "/api/config":
            cfg = json.loads(json.dumps(CONFIG))
            if cfg["openlist"].get("password"):
                cfg["openlist"]["password"] = "********"
            if cfg.get("ui_password"):
                cfg["ui_password"] = "********"
            if (cfg.get("telegram") or {}).get("bot_token"):
                cfg["telegram"]["bot_token"] = "********"
            cfg["categories"] = all_categories()
            cfg["config_path"] = CONFIG_PATH
            return self.send_json(cfg)
        if path == "/api/tasks":
            with TASKS_LOCK:
                return self.send_json([t.to_dict() for t in TASKS])
        if path == "/api/files":
            return self.send_json(list_local_files(CONFIG["save_dir"]))
        if path.startswith("/files/"):
            return self.serve_file(unquote(path[len("/files/"):]))
        return self.send_json({"error": "not found"}, 404)

    def serve_html(self, html):
        name = html_mod.escape(
            CONFIG.get("site_name") or "Alicloud采集工具")
        body = html.replace("__SITE_NAME__", name).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def serve_file(self, rel):
        root = os.path.abspath(CONFIG["save_dir"])
        full = os.path.abspath(os.path.join(root, rel))
        if not full.startswith(root + os.sep) or not os.path.isfile(full):
            return self.send_json({"error": "not found"}, 404)
        ext = os.path.splitext(full.lower())[1]
        ctype = {v: k for k, v in CONTENT_TYPE_EXT.items()}.get(
            ext, "application/octet-stream")
        with open(full, "rb") as f:
            data = f.read()
        self.send_response(200)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Cache-Control", "max-age=3600")
        self.end_headers()
        self.wfile.write(data)

    # ---------- POST ----------
    def do_POST(self):
        path = urlparse(self.path).path
        if path == "/api/register":
            if CONFIG.get("ui_password"):
                return self.send_json({"error": "已注册，请登录"}, 400)
            body = self.read_json()
            username = (body.get("username") or "").strip()
            password = body.get("password") or ""
            if not username or len(password) < 6:
                return self.send_json(
                    {"error": "用户名必填，密码至少 6 位"}, 400)
            CONFIG["ui_username"] = username
            CONFIG["ui_password"] = password
            save_config(CONFIG)
            token = secrets.token_urlsafe(24)
            SESSIONS.add(token)
            self.send_response(200)
            self.send_header("Set-Cookie",
                             f"session={token}; Path=/; HttpOnly")
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"ok":true}')
            return
        if path == "/api/login":
            body = self.read_json()
            if (body.get("username") == CONFIG.get("ui_username", "admin")
                    and body.get("password")
                    == CONFIG.get("ui_password")):
                token = secrets.token_urlsafe(24)
                SESSIONS.add(token)
                self.send_response(200)
                self.send_header("Set-Cookie",
                                 f"session={token}; Path=/; HttpOnly")
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(b'{"ok":true}')
                return
            return self.send_json({"error": "用户名或密码错误"}, 401)
        if not self.authed():
            return self.send_json({"error": "unauthorized"}, 401)

        body = self.read_json()
        if path == "/api/config":
            self.update_config(body)
            return self.send_json({"ok": True})
        if path == "/api/crawl":
            return self.handle_crawl(body)
        if path == "/api/openlist/test":
            return self.handle_openlist_test(body)
        if path == "/api/telegram/test":
            site = CONFIG.get("site_name") or "Alicloud采集工具"
            ok, err = tg_notify(f"✅ {site} Telegram 推送测试成功")
            return self.send_json({"ok": ok, "error": err})
        if path == "/api/upload":
            return self.handle_upload(body)
        if path == "/api/delete":
            return self.handle_delete(body)
        if path == "/api/categories":
            return self.handle_categories(body)
        if path == "/api/task-control":
            with TASKS_LOCK:
                task = next((t for t in TASKS
                             if t.id == body.get("id")), None)
            if not task:
                return self.send_json({"error": "任务不存在"}, 400)
            if body.get("action") == "clear":
                task.logs = []
                for f in ("done", "ok", "skipped", "failed", "uploaded",
                          "deduped", "deleted", "retrying", "upload_done",
                          "upload_failed", "upload_skipped"):
                    setattr(task, f, 0)
                task.log("已清空任务记录")
                return self.send_json({"ok": True})
            if body.get("action") == "delete":
                if task.status in ("running", "queued"):
                    task.cancel()
                with TASKS_LOCK:
                    if task in TASKS:
                        TASKS.remove(task)
                clear_pending()
                return self.send_json({"ok": True})
            if task.status not in ("running", "queued"):
                return self.send_json({"error": "任务已结束"}, 400)
            if body.get("action") == "cancel":
                task.cancel()
                return self.send_json({"ok": True})
            if body.get("action") == "pause":
                task.pause()
                threading.Thread(target=tg_notify,
                                 args=(f"⏸ 已暂停：{task.title}",),
                                 daemon=True).start()
            elif body.get("action") == "resume":
                if body.get("crawl") and getattr(task, "opts", None):
                    new_opts, _t, err = build_crawl_opts(body["crawl"])
                    if not err:
                        for k in ("interval", "retry_count", "freq", "min_size_kb",
                                  "max_size_kb", "allowed_exts", "tiers",
                                  "orientations"):
                            task.opts[k] = new_opts.get(k)
                        task.log("已应用暂停期间修改的参数")
                    if getattr(task, "add_source", None):
                        task._adding.set()
                        def _add(body=body["crawl"]):
                            try:
                                task.add_source(body)
                            except Exception as e:
                                task.log(f"追加采集出错: {e}")
                            finally:
                                task._adding.clear()
                        threading.Thread(target=_add, daemon=True).start()
                task.resume()
                threading.Thread(target=tg_notify,
                                 args=(f"▶ 已继续：{task.title}",),
                                 daemon=True).start()
            else:
                return self.send_json({"error": "未知操作"}, 400)
            return self.send_json({"ok": True})
        if path == "/api/schedule":
            freq = body.get("freq") or ""
            if freq not in ("", "hourly", "daily", "weekly"):
                return self.send_json({"error": "频率不对"}, 400)
            CONFIG["schedule"] = {
                "freq": freq,
                "time": (body.get("time") or "08:00")[:5],
                "weekday": max(0, min(int(body.get("weekday") or 0), 6)),
                "body": body.get("crawl") if freq else None,
                "last_run": "",
            }
            save_config(CONFIG)
            return self.send_json({"ok": True})
        if path == "/api/clear-traces":
            with TASKS_LOCK:
                running = [t for t in TASKS if t.status == "running"]
                cleared = len(TASKS) - len(running)
                TASKS[:] = running
            save_root = CONFIG["save_dir"]
            save_hash_index(save_root,
                            {"hashes": {}, "urls": {}, "no_scan": True})
            return self.send_json({"ok": True, "cleared_tasks": cleared})
        return self.send_json({"error": "not found"}, 404)

    def update_config(self, body):
        if "save_dir" in body and body["save_dir"]:
            CONFIG["save_dir"] = body["save_dir"]
        if "subdir_by_category" in body:
            CONFIG["subdir_by_category"] = bool(body["subdir_by_category"])
        if "dedupe" in body:
            CONFIG["dedupe"] = bool(body["dedupe"])
        if isinstance(body.get("ui_prefs"), dict):
            CONFIG["ui_prefs"] = body["ui_prefs"]
        if "concurrency" in body:
            try:
                CONFIG["concurrency"] = max(
                    1, min(int(body["concurrency"]), 64))
            except (TypeError, ValueError):
                pass
        if (body.get("site_name") or "").strip():
            CONFIG["site_name"] = body["site_name"].strip()[:60]
        if (body.get("ui_username") or "").strip():
            CONFIG["ui_username"] = body["ui_username"].strip()
        if body.get("ui_password_clear"):
            CONFIG["ui_password"] = ""
        elif body.get("ui_password"):
            CONFIG["ui_password"] = body["ui_password"]
        ol = body.get("openlist") or {}
        for k in ("url", "username", "remote_dir"):
            if k in ol:
                CONFIG["openlist"][k] = ol[k]
        if ol.get("password") and ol["password"] != "********":
            CONFIG["openlist"]["password"] = ol["password"]
        if "enabled" in ol:
            CONFIG["openlist"]["enabled"] = bool(ol["enabled"])
        if "auto_upload" in ol:
            CONFIG["openlist"]["auto_upload"] = bool(ol["auto_upload"])
        if "delete_after_upload" in ol:
            CONFIG["openlist"]["delete_after_upload"] = bool(
                ol["delete_after_upload"])
        tg = body.get("telegram") or {}
        if tg:
            cur = CONFIG.setdefault(
                "telegram",
                {"enabled": False, "bot_token": "", "chat_id": ""})
            if "enabled" in tg:
                cur["enabled"] = bool(tg["enabled"])
            if tg.get("bot_token") and tg["bot_token"] != "********":
                cur["bot_token"] = tg["bot_token"].strip()
            if "chat_id" in tg:
                cur["chat_id"] = str(tg["chat_id"]).strip()
        save_config(CONFIG)
        os.makedirs(CONFIG["save_dir"], exist_ok=True)

    def handle_crawl(self, body):
        """整合采集：分类 / 关键词 / 网址可任意组合，同一任务一起爬。"""
        opts, title, error = build_crawl_opts(body)
        if error:
            return self.send_json({"error": error}, 400)
        task = start_task(title, opts, body,
                          queue=bool(body.get("queue")))
        return self.send_json({"ok": True, "task_id": task.id,
                               "queued": task.status == "queued"})


    def handle_openlist_test(self, body):
        ol = CONFIG["openlist"]
        url = body.get("url") or ol.get("url")
        username = body.get("username") or ol.get("username")
        password = body.get("password")
        if not password or password == "********":
            password = ol.get("password")
        if not (url and username and password):
            return self.send_json({"ok": False, "error": "请填写地址、账号和密码"})
        try:
            OpenListClient(url, username, password).login()
            return self.send_json({"ok": True})
        except Exception as e:
            return self.send_json({"ok": False, "error": str(e)})

    def handle_categories(self, body):
        """添加 / 删除自定义分类，保存在配置里，重启不丢。"""
        action = body.get("action")
        custom = CONFIG.setdefault("custom_categories", [])
        if action == "add":
            name = (body.get("name") or "").strip()[:20]
            q = (body.get("q") or "").strip()[:60] or name
            if not name:
                return self.send_json({"error": "请填分类名称"}, 400)
            if any(c["name"] == name for c in all_categories()):
                return self.send_json({"error": "已有同名分类"}, 400)
            key = "custom_" + hashlib.md5(
                (name + str(time.time())).encode()).hexdigest()[:10]
            custom.append({"key": key, "name": name, "q": q})
            save_config(CONFIG)
            return self.send_json({"ok": True, "key": key})
        if action == "delete":
            key = body.get("key") or ""
            if any(c.get("key") == key for c in custom):
                CONFIG["custom_categories"] = [
                    c for c in custom if c.get("key") != key]
            elif any(c["key"] == key for c in CATEGORIES):
                hidden = CONFIG.setdefault("hidden_categories", [])
                if key not in hidden:
                    hidden.append(key)
            else:
                return self.send_json({"error": "分类不存在"}, 400)
            save_config(CONFIG)
            return self.send_json({"ok": True})
        if action == "restore":
            CONFIG["hidden_categories"] = []
            save_config(CONFIG)
            return self.send_json({"ok": True})
        return self.send_json({"error": "未知操作"}, 400)

    def handle_delete(self, body):
        """删除本地已下载的图片（只删保存目录内的文件）。"""
        root = os.path.abspath(CONFIG["save_dir"])
        deleted, deleted_rels = 0, set()
        for rel in body.get("files") or []:
            full = os.path.abspath(os.path.join(root, rel))
            if not full.startswith(root + os.sep):
                continue
            if os.path.isfile(full):
                try:
                    os.remove(full)
                    deleted += 1
                    deleted_rels.add(
                        os.path.relpath(full, root).replace(os.sep, "/"))
                except OSError:
                    pass
        if deleted_rels:
            index = load_hash_index(root)
            dead = {h for h, info in index["hashes"].items()
                    if info.get("rel") in deleted_rels}
            for h in dead:
                del index["hashes"][h]
            index["urls"] = {u: h for u, h in index["urls"].items()
                             if h not in dead}
            save_hash_index(root, index)
        return self.send_json({"ok": True, "deleted": deleted})

    def handle_upload(self, body):
        """把本地已下载的图片（全部或指定）上传到 OpenList。"""
        ol = CONFIG["openlist"]
        if not ol.get("enabled", True):
            return self.send_json({"error": "OpenList 已关闭"}, 400)
        if not (ol.get("url") and ol.get("username")):
            return self.send_json({"error": "未配置 OpenList"}, 400)
        files = list_local_files(CONFIG["save_dir"])
        wanted = set(body.get("files") or [])
        if wanted:
            files = [f for f in files if f["rel"] in wanted]
        if not files:
            return self.send_json({"error": "没有可上传的文件"}, 400)

        task = Task(f"上传到 OpenList × {len(files)}")
        task.total = len(files)
        task.upload_total = len(files)
        with TASKS_LOCK:
            TASKS.insert(0, task)
            del TASKS[20:]

        def work():
            try:
                client = OpenListClient(ol["url"], ol["username"],
                                        ol["password"])
                client.login()
                base_remote = ol.get("remote_dir", "/images").rstrip("/")
                for f in files:
                    task.wait_if_paused()
                    rel_dir = os.path.dirname(f["rel"])
                    remote_dir = base_remote + ("/" + rel_dir if rel_dir else "")
                    try:
                        client.ensure_dir(remote_dir)
                        _retry_upload(
                            client,
                            os.path.join(CONFIG["save_dir"], f["rel"]),
                            remote_dir,
                            max(0, min(int(body.get("retry_count") or 0), 50)),
                            task.log)
                        task.uploaded += 1
                        task.upload_done += 1
                        task.ok += 1
                        task.log(f"已上传 {f['rel']}")
                        if ol.get("delete_after_upload"):
                            os.remove(os.path.join(CONFIG["save_dir"],
                                                   f["rel"]))
                            mark_uploaded(CONFIG["save_dir"], f["rel"])
                            task.log(f"已删除本地 {f['rel']}")
                    except Exception as e:
                        task.failed += 1
                        task.upload_failed += 1
                        task.upload_done += 1
                        task.log(f"上传失败 {f['rel']} ({e})")
                    task.done += 1
                task.status = "done"
                task.log(f"上传完成：成功 {task.ok}，失败 {task.failed}")
            except Exception as e:
                task.status = "failed"
                task.log(f"OpenList 连接失败 ({e})")

        threading.Thread(target=work, daemon=True).start()
        return self.send_json({"ok": True, "task_id": task.id})


def scheduler_loop():
    """定时采集：每小时 / 每天 / 每周，按配置里保存的采集参数执行。"""
    import datetime
    while True:
        time.sleep(10)
        try:
            sched = CONFIG.get("schedule") or {}
            freq = sched.get("freq")
            body = sched.get("body")
            if not freq or not body:
                continue
            now = datetime.datetime.now()
            try:
                hh, mm = (int(x) for x in
                          (sched.get("time") or "08:00").split(":"))
            except ValueError:
                continue
            if freq == "hourly":
                when = now.replace(minute=mm, second=0, microsecond=0)
                marker = when.strftime("%Y-%m-%d %H")
            elif freq == "daily":
                when = now.replace(hour=hh, minute=mm, second=0,
                                   microsecond=0)
                marker = when.strftime("%Y-%m-%d")
            elif freq == "weekly":
                if now.weekday() != int(sched.get("weekday") or 0):
                    continue
                when = now.replace(hour=hh, minute=mm, second=0,
                                   microsecond=0)
                marker = when.strftime("%Y-%m-%d")
            else:
                continue
            # 到点后 2 分钟内触发一次（防错过整分钟）
            if not (0 <= (now - when).total_seconds() < 120):
                continue
            if sched.get("last_run") == marker:
                continue
            sched["last_run"] = marker
            save_config(CONFIG)
            opts, title, error = build_crawl_opts(body)
            if not error:
                start_task("定时" + title, opts, body)
        except Exception:
            pass


def resume_pending():
    """启动后恢复上次未完成的采集任务（断点续采）。"""
    time.sleep(3)
    try:
        with open(PENDING_PATH, "r", encoding="utf-8") as f:
            body = json.load(f)
    except (OSError, ValueError):
        return
    opts, title, error = build_crawl_opts(body)
    if not error:
        start_task("续采" + title, opts, body)


def main():
    ap = argparse.ArgumentParser(description="图片采集工具（Web UI）")
    ap.add_argument("--host", default="127.0.0.1",
                    help="监听地址（默认 127.0.0.1，局域网访问用 0.0.0.0）")
    ap.add_argument("--port", type=int, default=8765, help="端口（默认 8765）")
    args = ap.parse_args()
    os.makedirs(CONFIG["save_dir"], exist_ok=True)
    threading.Thread(target=scheduler_loop, daemon=True).start()
    threading.Thread(target=resume_pending, daemon=True).start()
    threading.Thread(target=tg_bot_loop, daemon=True).start()
    server = ThreadingHTTPServer((args.host, args.port), Handler)
    print(f"Alicloud采集工具已启动: http://{args.host}:{args.port}")
    print(f"保存目录: {CONFIG['save_dir']}")
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        print("\n已停止")


LOGIN_HTML = """<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>__SITE_NAME__ · 登录</title>
<style>body{font-family:system-ui,sans-serif;background:#14161a;color:#e8eaed;
display:flex;align-items:center;justify-content:center;height:100vh;margin:0}
.box{background:#1e2126;padding:32px;border-radius:12px;width:300px}
input{width:100%;padding:10px;margin:12px 0;border:1px solid #3a3f47;border-radius:8px;
background:#14161a;color:#e8eaed;box-sizing:border-box}
button{width:100%;padding:10px;border:0;border-radius:8px;background:#4f8cff;
color:#fff;font-size:15px;cursor:pointer}</style></head><body>
<div class="box"><h3 style="margin:0">__SITE_NAME__</h3>
<input id="un" placeholder="用户名" autocomplete="username">
<input type="password" id="pw" placeholder="密码" autocomplete="current-password">
<button onclick="login()">登录</button><p id="err" style="color:#ff7b72"></p></div>
<script>async function login(){const r=await fetch('/api/login',{method:'POST',
headers:{'Content-Type':'application/json'},
body:JSON.stringify({username:document.getElementById('un').value.trim(),
password:document.getElementById('pw').value})});
if(r.ok)location.reload();else document.getElementById('err').textContent='用户名或密码错误';}
['un','pw'].forEach(id=>document.getElementById(id).addEventListener('keydown',e=>{if(e.key==='Enter')login()}));
</script></body></html>"""

REGISTER_HTML = """<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>__SITE_NAME__ · 注册</title>
<style>body{font-family:system-ui,sans-serif;background:#14161a;color:#e8eaed;
display:flex;align-items:center;justify-content:center;height:100vh;margin:0}
.box{background:#1e2126;padding:32px;border-radius:12px;width:300px}
input{width:100%;padding:10px;margin:12px 0;border:1px solid #3a3f47;border-radius:8px;
background:#14161a;color:#e8eaed;box-sizing:border-box}
button{width:100%;padding:10px;border:0;border-radius:8px;background:#4f8cff;
color:#fff;font-size:15px;cursor:pointer}
.hint{font-size:12px;color:#7d8590}</style></head><body>
<div class="box"><h3 style="margin:0">__SITE_NAME__</h3>
<p class="hint">首次使用，请注册管理员账号</p>
<input id="un" placeholder="用户名" autocomplete="username">
<input type="password" id="pw" placeholder="密码（至少 6 位）" autocomplete="new-password">
<input type="password" id="pw2" placeholder="确认密码" autocomplete="new-password">
<button onclick="register()">注册并登录</button><p id="err" style="color:#ff7b72"></p></div>
<script>async function register(){
const pw=document.getElementById('pw').value;
if(pw!==document.getElementById('pw2').value){
document.getElementById('err').textContent='两次密码不一致';return}
const r=await fetch('/api/register',{method:'POST',
headers:{'Content-Type':'application/json'},
body:JSON.stringify({username:document.getElementById('un').value.trim(),
password:pw})});
if(r.ok)location.reload();
else{const d=await r.json().catch(()=>({}));
document.getElementById('err').textContent=d.error||'注册失败'}}
['un','pw','pw2'].forEach(id=>document.getElementById(id)
.addEventListener('keydown',e=>{if(e.key==='Enter')register()}));
</script></body></html>"""

UI_HTML = r"""<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>__SITE_NAME__</title>
<style>
*{box-sizing:border-box}body{font-family:system-ui,-apple-system,sans-serif;
background:#14161a;color:#e8eaed;margin:0;padding:20px}
.wrap{max-width:1080px;margin:0 auto}h1{font-size:22px;margin:4px 0 16px}
.grid{display:grid;grid-template-columns:1fr 1fr;gap:16px}
.sysBar{cursor:pointer;display:flex;justify-content:space-between;
align-items:center}
.sysBar b{font-size:15px;color:#9db4d8}
.sysArrow{color:#9aa3ad;transition:transform .2s}
.grid.sysOpen .sysArrow{transform:rotate(180deg)}
.grid .sysCard{display:none}
.grid.sysOpen .sysCard{display:block}
@media(max-width:820px){.grid{grid-template-columns:1fr}
body{padding:12px}h1{font-size:19px;margin-bottom:12px}
.card{padding:12px}.card h2{font-size:14px}
.row{flex-wrap:wrap}.row>div{flex:1 1 42%;min-width:130px}
input,select,textarea{font-size:16px;padding:10px}
button{padding:12px 16px;font-size:15px}
.chip{padding:8px 12px;font-size:13px}
.gallery{gap:8px}
.gallery figcaption{font-size:10px;padding:5px 6px}
.task{padding:12px}.logs{font-size:11px;max-height:110px}
.check{font-size:14px;padding:4px 0}}
@media(max-width:820px){.catRow{flex-wrap:nowrap;gap:6px}
.catRow>div{flex:1 1 0;min-width:0}
.catRow label{white-space:nowrap;overflow:hidden;text-overflow:ellipsis}}
@media(max-width:480px){.row>div{flex:1 1 100%}
.catRow>div{flex:1 1 0;min-width:0}
.gallery{grid-template-columns:repeat(auto-fill,minmax(min(var(--thumb-w,150px),42vw),1fr))}}
.card{background:#1e2126;border:1px solid #2c3038;border-radius:12px;padding:16px}
.card h2{font-size:15px;margin:0 0 12px;color:#9db4d8}
.chips{display:flex;flex-wrap:wrap;gap:8px;margin-bottom:12px}
.chip{padding:7px 14px;border:1px solid #3a3f47;border-radius:999px;cursor:pointer;
font-size:14px;background:#14161a}
.chip.on{background:#4f8cff;border-color:#4f8cff;color:#fff}
#crawlCard.locked .chips{opacity:.45;pointer-events:none}
#urlStatus{margin-top:6px;font-size:13px;line-height:1.9;word-break:break-all}
#urlStatus .uPending{color:#8a919c}
#urlStatus .uActive{color:#2ecc71;font-weight:600}
#urlStatus .uDone{color:#4f8cff}
#crawlCard.locked input:disabled,#crawlCard.locked select:disabled,#crawlCard.locked textarea:disabled,#crawlCard.locked button:disabled{opacity:.45;cursor:not-allowed}
label{display:block;font-size:12px;color:#9aa3ad;margin:10px 0 4px}
input,select,textarea{width:100%;padding:9px;border:1px solid #3a3f47;border-radius:8px;
background:#14161a;color:#e8eaed;font-size:14px}
.row{display:flex;gap:10px}.row>div{flex:1}
button{padding:10px 18px;border:0;border-radius:8px;background:#4f8cff;color:#fff;
font-size:14px;cursor:pointer;margin-top:14px}
button.ghost{background:#2c3038}button:active{opacity:.85}
.check{display:flex;align-items:center;gap:8px;font-size:13px;color:#c9d1d9;margin-top:12px}
.check input{width:auto}
.check input[type=checkbox]{appearance:none;-webkit-appearance:none;
width:40px;height:22px;border-radius:999px;background:#3a3f47;
position:relative;cursor:pointer;transition:background .2s;flex:0 0 auto;
margin:0}
.check input[type=checkbox]::after{content:'';position:absolute;top:3px;
left:3px;width:16px;height:16px;border-radius:50%;background:#e8eaed;
transition:left .2s}
.check input[type=checkbox]:checked{background:#4f8cff}
.check input[type=checkbox]:checked::after{left:21px}
.check input[type=checkbox]:disabled{opacity:.45;cursor:not-allowed}
.card .check{justify-content:space-between;flex-direction:row-reverse}
.mselPanel .check{justify-content:flex-start;flex-direction:row}
.task{background:#1e2126;border:1px solid #2c3038;border-radius:12px;padding:14px 16px;margin-top:12px}
.bar{height:8px;background:#2c3038;border-radius:99px;overflow:hidden;margin:8px 0}
.bar i{display:block;height:100%;background:#4f8cff;transition:width .4s}
.logs{font-family:ui-monospace,monospace;font-size:12px;color:#9aa3ad;
max-height:130px;overflow:auto;white-space:pre-wrap;margin-top:8px}
.badge{font-size:12px;padding:2px 8px;border-radius:99px;background:#2c3038}
.badge.run{background:#8a6d1a}.badge.done{background:#1d5c38}.badge.fail{background:#7a2b27}
.gallery{display:grid;grid-template-columns:repeat(auto-fill,minmax(var(--thumb-w,150px),1fr));gap:10px;margin-top:12px}
.gallery figure{margin:0;background:#1e2126;border:1px solid #2c3038;border-radius:10px;overflow:hidden;position:relative}
.gallery figure.sel{border-color:#4f8cff;box-shadow:0 0 0 2px #4f8cff inset}
.gallery .pick{position:absolute;top:6px;left:6px;width:18px;height:18px;z-index:2;cursor:pointer}
.gallery img{width:100%;height:var(--thumb-h,110px);object-fit:cover;display:block;background:#0d0f12}
.gallery figcaption{font-size:11px;color:#9aa3ad;padding:6px 8px;white-space:nowrap;
overflow:hidden;text-overflow:ellipsis}
.hint{font-size:12px;color:#7d8590;margin-top:8px;line-height:1.6}
.sec{font-size:14px;font-weight:600;color:#9db4d8;margin:18px 0 10px;padding-top:14px;border-top:1px solid #2c3038}
.sec:first-of-type{margin-top:4px;padding-top:0;border-top:0}
.msel{position:relative}
.mselBtn{width:100%;margin:0;padding:9px;text-align:left;background:#14161a;
border:1px solid #3a3f47;color:#e8eaed;font-size:14px;white-space:nowrap;
overflow:hidden;text-overflow:ellipsis}
.mselPanel{display:none;position:absolute;z-index:30;top:calc(100% + 4px);
left:0;right:0;background:#1c1f24;border:1px solid #3a3f47;border-radius:8px;
padding:4px 12px 10px;box-shadow:0 8px 24px rgba(0,0,0,.5)}
.mselPanel.open{display:flex;flex-wrap:wrap;gap:6px 14px}
.mselPanel .check{margin:4px 0;cursor:pointer;white-space:nowrap}
header{position:fixed;top:0;left:0;right:0;z-index:40;background:#14161a;
border-bottom:1px solid #2c3038;padding:12px 20px}
header h1{max-width:1080px;margin:0 auto}
header h1{margin:0}
footer{position:fixed;left:0;right:0;bottom:0;z-index:40;
background:#14161a;border-top:1px solid #2c3038;text-align:center;
color:#7d8590;font-size:12px;padding:10px 12px;line-height:1.6}
body{padding-top:76px;padding-bottom:64px}

body.light{background:#f4f6f8;color:#1c2128}
body.light header,body.light footer{background:#fff;border-color:#dde2e8}
body.light .card,body.light .task{background:#fff;border-color:#dde2e8}
body.light .card h2,body.light .sec,body.light .sysBar b{color:#2f5fb3}
body.light .sec{border-color:#e3e8ee}
body.light input,body.light select,body.light textarea,body.light .chip,
body.light .mselBtn{background:#fff;border-color:#c9d2dc;color:#1c2128}
body.light .chip.on{background:#4f8cff;border-color:#4f8cff;color:#fff}
body.light label,body.light .hint,body.light .gallery figcaption{color:#66707c}
body.light .check{color:#333a44}
body.light button.ghost{background:#e8edf2;color:#1c2128}
body.light .mselPanel{background:#fff;border-color:#c9d2dc;box-shadow:0 8px 24px rgba(0,0,0,.15)}
body.light .bar{background:#e3e8ee}
body.light .logs{background:#f4f6f8;color:#444c56}
body.light .gallery figure{background:#fff;border-color:#dde2e8}
body.light .gallery img{background:#eef1f4}
body.light #toast{background:#1c2128}
header{display:flex;align-items:center;justify-content:space-between}
#themeBtn{margin:0;padding:7px 14px}

.taskTabs{display:flex;gap:4px;flex-wrap:nowrap;overflow-x:auto}
.taskTab{margin:0;padding:8px 14px;background:#2c3038;color:#9aa3ad;border-radius:10px 10px 0 0;font-size:13px;max-width:220px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.taskTab.on{background:#1e2126;color:#e8eaed;border:1px solid #2c3038;border-bottom:0}
body.light .taskTab{background:#e8edf2;color:#66707c}
body.light .taskTab.on{background:#fff;color:#1c2128;border-color:#dde2e8}

.taskListBox{background:#1e2126;border:1px solid #2c3038;border-radius:12px;overflow:hidden}
body.light .taskListBox{background:#fff;border-color:#dde2e8}
.taskItem{display:flex;align-items:center;gap:10px;padding:11px 14px;border-bottom:1px solid #2c3038;cursor:pointer;font-size:14px}
body.light .taskItem{border-color:#eef1f4}
.taskItem:last-child{border-bottom:0}
.taskItem.on{background:#26324a}
body.light .taskItem.on{background:#eaf1fe}
#toast{position:fixed;bottom:64px;left:50%;transform:translateX(-50%);background:#2c3038;
color:#fff;padding:10px 18px;border-radius:8px;display:none;z-index:9}
</style></head><body><div class="wrap">
<header><h1>__SITE_NAME__</h1><button class="ghost" id="themeBtn" onclick="toggleTheme()">亮色</button></header>
<div class="grid">
  <div class="card" id="crawlCard" style="grid-column:1/-1">
    <div class="sec">分类管理</div>
    <div style="display:flex;gap:8px;align-items:center;margin-bottom:10px;flex-wrap:wrap">
      <button class="ghost" style="margin:0;padding:6px 14px" onclick="selectAllCats(true)">全选</button>
      <button class="ghost" style="margin:0;padding:6px 14px" onclick="selectAllCats(false)">清空</button>
      <button class="ghost" style="margin:0;padding:6px 14px" id="editCatsBtn" onclick="toggleEditCats()">编辑分类</button>
      <span class="hint" id="catHint" style="margin:0"></span>
    </div>
    <div class="chips" id="cats"></div>
    <div class="row catRow">
      <div><label>临时关键词</label>
        <input id="keyword" placeholder="如 sunset, girl, nature"></div>
      <div><label>每个分类数量（0=不限制）</label><input id="count" type="number" value="24" min="0" placeholder="不限制"></div>
      <div><label>排序</label><select id="sorting">
        <option value="">默认</option><option value="relevance">相关</option>
        <option value="toplist">热门</option><option value="random">随机</option>
        <option value="date_added">最新</option></select></div>
    </div>
    <div class="sec">图片设置</div>
    <div class="row">
      <div><label>最小大小（0=不限制）</label><div style="display:flex;gap:6px">
        <input id="minsize" type="number" value="0" min="0" step="any">
        <select id="minsizeUnit" style="width:76px;flex:0 0 auto">
          <option value="KB">KB</option><option value="MB">MB</option>
        </select></div></div>
      <div><label>最大大小（0=不限制）</label><div style="display:flex;gap:6px">
        <input id="maxsize" type="number" value="0" min="0" step="any">
        <select id="maxsizeUnit" style="width:76px;flex:0 0 auto">
          <option value="KB">KB</option><option value="MB" selected>MB</option>
        </select></div></div>
      <div class="msel"><label>图片格式</label><button type="button" class="mselBtn" onclick="toggleMsel(event,'extPanel')">不限 ▾</button><div class="mselPanel" id="extPanel"><label class="check"><input type="checkbox" class="extPick" value="jpg" onchange="mselLabel('extPanel')"> JPG</label><label class="check"><input type="checkbox" class="extPick" value="png" onchange="mselLabel('extPanel')"> PNG</label><label class="check"><input type="checkbox" class="extPick" value="webp" onchange="mselLabel('extPanel')"> WebP</label><label class="check"><input type="checkbox" class="extPick" value="gif" onchange="mselLabel('extPanel')"> GIF</label><label class="check"><input type="checkbox" class="extPick" value="avif" onchange="mselLabel('extPanel')"> AVIF</label><label class="check"><input type="checkbox" class="extPick" value="bmp" onchange="mselLabel('extPanel')"> BMP</label><label class="check"><input type="checkbox" class="extPick" value="svg" onchange="mselLabel('extPanel')"> SVG</label><label class="check"><input type="checkbox" class="extPick" value="ico" onchange="mselLabel('extPanel')"> ICO</label><label class="check"><input type="checkbox" class="extPick" value="tiff" onchange="mselLabel('extPanel')"> TIFF</label></div></div>
      <div class="msel"><label>画质</label><button type="button" class="mselBtn" onclick="toggleMsel(event,'resPanel')">不限 ▾</button><div class="mselPanel" id="resPanel"><label class="check"><input type="checkbox" class="resPick" value="1280x720" onchange="mselLabel('resPanel')"> HD 1280×720</label><label class="check"><input type="checkbox" class="resPick" value="1920x1080" onchange="mselLabel('resPanel')"> Full HD 1920×1080</label><label class="check"><input type="checkbox" class="resPick" value="2560x1440" onchange="mselLabel('resPanel')"> 2K 2560×1440</label><label class="check"><input type="checkbox" class="resPick" value="3840x2160" onchange="mselLabel('resPanel')"> 4K 3840×2160</label></div></div>
      <div class="msel"><label>图片方向</label><button type="button" class="mselBtn" onclick="toggleMsel(event,'orientPanel')">不限 ▾</button><div class="mselPanel" id="orientPanel"><label class="check"><input type="checkbox" class="orientPick" value="landscape" onchange="mselLabel('orientPanel')"> 横屏</label><label class="check"><input type="checkbox" class="orientPick" value="portrait" onchange="mselLabel('orientPanel')"> 竖屏</label></div></div>
    </div>
    <div class="sec">采集管理</div>
    <label>网址（每行一个）</label>
    <textarea id="url" rows="2" placeholder="https://example.com/gallery"></textarea>
    <div id="urlStatus"></div>
    <div class="row">
      <div><label>采集模式</label>
        <select id="depth">
          <option value="0">只采集当前页面</option>
          <option value="1">当前页面 + 子链接 1 层</option>
          <option value="2">当前页面 + 子链接 2 层</option>
          <option value="3">当前页面 + 子链接 3 层</option>
          <option value="all">整站所有页面（全部图片）</option></select></div>
      <div><label>多网址方式</label>
        <select id="urlMode">
          <option value="seq">轮流采集</option>
          <option value="par">同时采集</option></select></div>
      <div><label>失败重试次数</label><input id="retryCount" type="number" value="10" min="0" max="50"></div>
      <div><label>采集频率（如 300s/100次）</label><input id="freq" placeholder="300s/100次，空=不限"></div>
      <div><label>采集间隔（0=不限速）</label><div style="display:flex;gap:6px">
        <input id="interval" type="number" value="0" min="0" step="any">
        <select id="intervalUnit" style="width:76px;flex:0 0 auto">
          <option value="1">秒</option><option value="3600">时</option>
          <option value="86400">天</option>
        </select></div></div>
    </div>
    <div style="display:flex;gap:8px;align-items:center;margin-top:12px;flex-wrap:wrap">
      <label style="margin:0">定时采集</label>
      <label class="check" style="margin:0 0 0 auto">
        <input type="checkbox" id="schedEnabled"></label>
      <select id="schedFreq" style="width:auto;margin:0">
        <option value="hourly">每小时</option>
        <option value="daily" selected>每天</option>
        <option value="weekly">每周</option></select>
      <select id="schedWeekday" style="width:auto;margin:0">
        <option value="0">周一</option><option value="1">周二</option>
        <option value="2">周三</option><option value="3">周四</option>
        <option value="4">周五</option><option value="5">周六</option>
        <option value="6">周日</option></select>
      <select id="schedHour" style="width:auto;margin:0"><option value="00">00时</option><option value="01">01时</option><option value="02">02时</option><option value="03">03时</option><option value="04">04时</option><option value="05">05时</option><option value="06">06时</option><option value="07">07时</option><option value="08" selected>08时</option><option value="09">09时</option><option value="10">10时</option><option value="11">11时</option><option value="12">12时</option><option value="13">13时</option><option value="14">14时</option><option value="15">15时</option><option value="16">16时</option><option value="17">17时</option><option value="18">18时</option><option value="19">19时</option><option value="20">20时</option><option value="21">21时</option><option value="22">22时</option><option value="23">23时</option></select>
      <select id="schedMinute" style="width:auto;margin:0"><option value="00">00分</option><option value="01">01分</option><option value="02">02分</option><option value="03">03分</option><option value="04">04分</option><option value="05">05分</option><option value="06">06分</option><option value="07">07分</option><option value="08">08分</option><option value="09">09分</option><option value="10">10分</option><option value="11">11分</option><option value="12">12分</option><option value="13">13分</option><option value="14">14分</option><option value="15">15分</option><option value="16">16分</option><option value="17">17分</option><option value="18">18分</option><option value="19">19分</option><option value="20">20分</option><option value="21">21分</option><option value="22">22分</option><option value="23">23分</option><option value="24">24分</option><option value="25">25分</option><option value="26">26分</option><option value="27">27分</option><option value="28">28分</option><option value="29">29分</option><option value="30">30分</option><option value="31">31分</option><option value="32">32分</option><option value="33">33分</option><option value="34">34分</option><option value="35">35分</option><option value="36">36分</option><option value="37">37分</option><option value="38">38分</option><option value="39">39分</option><option value="40">40分</option><option value="41">41分</option><option value="42">42分</option><option value="43">43分</option><option value="44">44分</option><option value="45">45分</option><option value="46">46分</option><option value="47">47分</option><option value="48">48分</option><option value="49">49分</option><option value="50">50分</option><option value="51">51分</option><option value="52">52分</option><option value="53">53分</option><option value="54">54分</option><option value="55">55分</option><option value="56">56分</option><option value="57">57分</option><option value="58">58分</option><option value="59">59分</option></select>
      <button class="ghost" style="margin:0;padding:8px 16px" id="schedSave" onclick="saveSchedule()">保存定时</button>
      <span class="hint" id="schedHint" style="margin:0"></span>
    </div>
    <div style="display:flex;gap:8px;flex-wrap:nowrap;overflow-x:auto">
    <button id="startBtn" style="white-space:nowrap" onclick="crawl()">测试采集</button>
    <button class="ghost" id="queueBtn" style="white-space:nowrap" onclick="queueCrawl()">添加任务</button>
    <button id="saveEditBtn" style="display:none;white-space:nowrap" onclick="saveEdit()">保存编辑并继续</button>
    <button class="ghost" id="pauseBtn" style="white-space:nowrap" onclick="togglePauseLatest()">暂停采集</button>
    <button class="ghost" id="clearBtn" style="display:none;white-space:nowrap" onclick="clearSelected()">清空任务</button>
    <button class="ghost" id="deleteBtn" style="display:none;white-space:nowrap;color:#e74c3c" onclick="deleteSelected()">删除任务</button>
    </div>
    <div class="sec">任务列表</div>
    <div id="taskList"></div>
    <div class="sec">采集状态</div>
    <div id="tasks"><div class="hint">暂无任务</div></div>
  </div>
  <div class="card sysBar" style="grid-column:1/-1"
    onclick="document.querySelector('.grid').classList.toggle('sysOpen')">
    <b>系统设置</b><span class="sysArrow">▾</span></div>
  <div class="card sysCard"><h2>保存设置</h2>
    <label>本地保存目录</label><input id="saveDir">
    <label class="check"><input type="checkbox" id="subdir"> 按分类 / 网站分子目录保存</label>
    <label class="check"><input type="checkbox" id="dedupe"> 去重：跳过已下载图片（重启服务也有效）</label>
    <label>下载并发数（1-64，越大越快，也越容易被对方限流）</label>
    <input id="concurrency" type="number" value="8" min="1" max="64">
    <label>站点名称</label>
    <input id="siteName" placeholder="Alicloud采集工具">
    <label>UI 登录用户名</label>
    <input id="uiUsername" placeholder="admin">
    <label>UI 登录密码（公网暴露时建议设置）</label>
    <input id="uiPassword" type="password" placeholder="留空不修改">
    <button class="ghost" onclick="saveSettings()">保存设置</button>
    <button class="ghost" onclick="clearUiPassword()">清除 UI 密码</button>
    <div class="hint" id="configPathHint"></div>
  </div>
  <div class="card sysCard" id="olCard"><h2>OpenList 设置
    <label class="check" style="float:right;margin:0;font-weight:400">
    <input type="checkbox" id="olEnabled" checked onchange="toggleOpenList()"> 启用</label></h2>
    <label>OpenList 地址</label><input id="olUrl" placeholder="https://oplist.example.com">
    <div class="row">
      <div><label>账号</label><input id="olUser"></div>
      <div><label>密码</label><input id="olPass" type="password"></div>
    </div>
    <label>云盘远程目录</label><input id="olDir" placeholder="/images">
    <label class="check"><input type="checkbox" id="olDelete"> 上传成功后删除本地文件</label>
    <button class="ghost" onclick="testOpenList()">测试连接</button>
    <button class="ghost" onclick="saveSettings()">保存设置</button>
    <div class="hint">密码保存在服务器本地 config.json（明文，权限 600）。</div>
    <div class="sec">Telegram 设置
      <label class="check" style="float:right;margin:0;font-weight:400">
      <input type="checkbox" id="tgEnabled" onchange="toggleTelegram()"> 启用</label></div>
    <label>Bot Token（@BotFather 创建）</label>
    <input id="tgToken" type="password" placeholder="123456:ABC-DEF...">
    <label>Chat ID（给机器人发消息后用 @userinfobot 查询）</label>
    <input id="tgChatId" placeholder="123456789">
    <button class="ghost" id="tgTestBtn" onclick="testTelegram()">测试推送</button>
    <div class="hint">任务开始 / 暂停 / 完成 / 失败推送到 Telegram，可用按钮控制。</div>
  </div>
</div>
<h2 style="font-size:15px;color:#9db4d8;margin:22px 0 4px">已下载图片
  <button class="ghost" style="margin:0 0 0 10px;padding:5px 12px" onclick="loadFiles()">刷新</button>
  <select id="thumbSize" onchange="applyThumbSize(this.value)"
    style="width:auto;display:inline-block;margin-left:10px;padding:5px 8px;font-size:13px">
    <option value="s">图标：小</option><option value="m">图标：中</option>
    <option value="l">图标：大</option><option value="xl">图标：特大</option>
  </select></h2>
<div style="display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin-top:8px">
  <button class="ghost" style="margin:0;padding:6px 14px" onclick="selectAllFiles(true)">全选</button>
  <button class="ghost" style="margin:0;padding:6px 14px" onclick="selectAllFiles(false)">取消选择</button>
  <button id="uploadSelBtn" style="margin:0;padding:6px 14px" onclick="uploadSelected()">上传选中到 OpenList</button>
  <button class="ghost" style="margin:0;padding:6px 14px;color:#ff7b72" onclick="deleteSelected()">删除选中</button>
  <span class="hint" id="selHint" style="margin:0"></span>
</div>
<div class="gallery" id="gallery"></div>
<footer>
© <span id="year"></span> AlicloudImageScraper · <a href="https://github.com/gugetang/ImageScraper" target="_blank" title="GitHub 项目地址" style="color:#9db4d8;text-decoration:none"><svg viewBox="0 0 16 16" width="16" height="16" fill="currentColor" style="vertical-align:-3px"><path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27s1.36.09 2 .27c1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.01 8.01 0 0 0 16 8c0-4.42-3.58-8-8-8z"/></svg> GitHub</a>
</footer>
</div><div id="toast"></div>
<div id="addCatModal" style="display:none;position:fixed;inset:0;background:rgba(0,0,0,.6);
z-index:50;align-items:center;justify-content:center;padding:20px">
<div style="background:#1e2126;border:1px solid #2c313a;border-radius:12px;
max-width:380px;width:100%;padding:22px">
<h3 style="margin:0 0 12px;font-size:16px">添加分类</h3>
<label>分类名称</label>
<input id="newCatName" placeholder="如：樱花" style="margin-bottom:18px">
<div style="display:flex;gap:10px;justify-content:flex-end">
<button class="ghost" style="margin:0" onclick="closeAddCat()">取消</button>
<button style="margin:0" onclick="addCategory()">添加</button>
</div></div></div>
<div id="modal" style="display:none;position:fixed;inset:0;background:rgba(0,0,0,.6);
z-index:50;align-items:center;justify-content:center;padding:20px">
<div style="background:#1e2126;border:1px solid #2c313a;border-radius:12px;
max-width:380px;width:100%;padding:22px">
<h3 style="margin:0 0 10px;font-size:16px">清空痕迹</h3>
<p style="margin:0 0 18px;font-size:14px;line-height:1.6;color:#c8cdd4">
将清除任务记录和去重索引，之前下载过的图片可以重新采集。<br>
图片文件和设置不受影响。</p>
<div style="display:flex;gap:10px;justify-content:flex-end">
<button class="ghost" style="margin:0" onclick="closeModal()">取消</button>
<button style="margin:0;background:#ff7b72" onclick="confirmClearTraces()">确认清空</button>
</div></div></div>
<script>
let curCats=new Set(['scenery']);let allCats=[];let editCats=false;let hiddenCount=0;
function toast(m){const t=document.getElementById('toast');t.textContent=m;
t.style.display='block';setTimeout(()=>t.style.display='none',2600)}
async function api(path,body){const r=await fetch(path,body?{method:'POST',
headers:{'Content-Type':'application/json'},body:JSON.stringify(body)}:{});
return r.json()}
async function loadConfig(){const c=await api('/api/config');
document.getElementById('saveDir').value=c.save_dir;
document.getElementById('subdir').checked=c.subdir_by_category;
document.getElementById('concurrency').value=c.concurrency||8;
document.getElementById('dedupe').checked=c.dedupe!==false;
document.getElementById('olUrl').value=c.openlist.url||'';
document.getElementById('olUser').value=c.openlist.username||'';
document.getElementById('olPass').value=c.openlist.password||'';
document.getElementById('siteName').value=c.site_name||'Alicloud采集工具';
document.getElementById('uiUsername').value=c.ui_username||'admin';
const sc=c.schedule||{};
document.getElementById('schedEnabled').checked=!!sc.freq;
document.getElementById('schedFreq').value=sc.freq||'daily';
const _t=(sc.time||'08:00').split(':');
document.getElementById('schedHour').value=_t[0].padStart(2,'0');
document.getElementById('schedMinute').value=(_t[1]||'00').padStart(2,'0');
document.getElementById('schedWeekday').value=sc.weekday||0;
document.getElementById('schedHint').textContent=sc.freq?
'已开启：'+({hourly:'每小时',daily:'每天',weekly:'每周'}[sc.freq])+
(sc.freq==='weekly'?'周'+'一二三四五六日'[sc.weekday||0]:'')+
' '+sc.time+' 执行':'';
document.getElementById('uiPassword').placeholder=c.ui_password?'已设置，留空不修改':'未设置，填了保存即生效';
document.getElementById('olDir').value=c.openlist.remote_dir||'/images';
document.getElementById('olDelete').checked=c.openlist.delete_after_upload;
document.getElementById('olEnabled').checked=c.openlist.enabled!==false;
applyOlEnabled();
const tg=c.telegram||{};
document.getElementById('tgEnabled').checked=!!tg.enabled;
document.getElementById('tgToken').value=tg.bot_token||'';
document.getElementById('tgChatId').value=tg.chat_id||'';
applyTgEnabled();
allCats=c.categories;hiddenCount=(c.hidden_categories||[]).length;
applyPrefs(c.ui_prefs||{});
document.getElementById('configPathHint').textContent=
'配置文件：'+(c.config_path||'')+'（Docker 部署需把 /data 挂卷，更新容器才不丢设置）';
renderCats()}
function renderCats(){const box=document.getElementById('cats');box.innerHTML='';
allCats.forEach(cat=>{const d=document.createElement('div');
d.className='chip'+(curCats.has(cat.key)?' on':'');
d.textContent=cat.name;
if(editCats){const x=document.createElement('span');x.textContent=' ×';
x.style.cssText='color:#ff7b72;font-weight:bold';
x.title='删除这个分类';
x.onclick=e=>{e.stopPropagation();deleteCategory(cat)};
d.appendChild(x)}
d.onclick=()=>{if(curCats.has(cat.key))curCats.delete(cat.key);
else{curCats.add(cat.key);
if(document.getElementById('depth').value==='all')
document.getElementById('depth').value='0'}
renderCats()};box.appendChild(d)});
const add=document.createElement('div');add.className='chip';
add.style.borderStyle='dashed';add.textContent='+ 添加分类';
add.onclick=()=>{document.getElementById('addCatModal').style.display='flex';
document.getElementById('newCatName').focus()};
box.appendChild(add);
document.getElementById('catHint').textContent='已选 '+curCats.size+' / '+allCats.length+' 个分类';
document.getElementById('editCatsBtn').textContent=editCats?'完成编辑':'编辑分类'}
async function clearUiPassword(){
if(!confirm('清除 UI 登录密码？清除后打开页面不再需要密码'))return;
const r=await api('/api/config',{ui_password_clear:true});
toast(r.ok?'UI 密码已清除':'失败：'+(r.error||''));loadConfig()}
function toggleEditCats(){editCats=!editCats;renderCats()}
function selectAllCats(all){curCats=all?new Set(allCats.map(c=>c.key)):new Set();
if(all&&document.getElementById('depth').value==='all')
document.getElementById('depth').value='0';
renderCats()}
document.addEventListener('change',e=>{
if(e.target.id==='depth'&&e.target.value==='all'){
curCats.clear();renderCats()}});
function closeAddCat(){
document.getElementById('addCatModal').style.display='none'}
document.getElementById('addCatModal').addEventListener('click',e=>{
if(e.target.id==='addCatModal')closeAddCat()});
document.getElementById('newCatName').addEventListener('keydown',e=>{
if(e.key==='Enter')addCategory()});
async function addCategory(){
const name=document.getElementById('newCatName').value.trim();
if(!name){toast('请填分类名称');return}
const r=await api('/api/categories',{action:'add',name:name,q:name});
if(r.ok){toast('分类已添加');document.getElementById('newCatName').value='';
closeAddCat();curCats.add(r.key);loadConfig()}
else toast('失败：'+(r.error||''))}
async function deleteCategory(cat){
if(!confirm('删除分类「'+cat.name+'」？已下载图片不受影响'))return;
const r=await api('/api/categories',{action:'delete',key:cat.key});
if(r.ok){toast('已删除');curCats.delete(cat.key);loadConfig()}
else toast('失败：'+(r.error||''))}
async function saveSettings(){const r=await api('/api/config',{
save_dir:document.getElementById('saveDir').value,
subdir_by_category:document.getElementById('subdir').checked,
concurrency:+document.getElementById('concurrency').value||8,
dedupe:document.getElementById('dedupe').checked,
site_name:document.getElementById('siteName').value,
ui_username:document.getElementById('uiUsername').value,
ui_password:document.getElementById('uiPassword').value,
openlist:{enabled:document.getElementById('olEnabled').checked,
url:document.getElementById('olUrl').value,
username:document.getElementById('olUser').value,
password:document.getElementById('olPass').value,
remote_dir:document.getElementById('olDir').value,
delete_after_upload:document.getElementById('olDelete').checked},
telegram:{enabled:document.getElementById('tgEnabled').checked,
bot_token:document.getElementById('tgToken').value,
chat_id:document.getElementById('tgChatId').value}});
toast(r.ok?'设置已保存':'保存失败：'+(r.error||'未知错误'))}
function applyOlEnabled(){const on=document.getElementById('olEnabled').checked;
document.querySelectorAll('#olCard input,#olCard button').forEach(el=>{
if(el.id!=='olEnabled')el.disabled=!on});
document.getElementById('uploadSelBtn').disabled=!on;
document.getElementById('olCard').style.opacity=on?'':'0.55'}
async function toggleOpenList(){applyOlEnabled();
const r=await api('/api/config',{openlist:
{enabled:document.getElementById('olEnabled').checked}});
toast(r.ok?(document.getElementById('olEnabled').checked?
'OpenList 已启用':'OpenList 已关闭'):'保存失败')}
function applyTgEnabled(){const on=document.getElementById('tgEnabled').checked;
['tgToken','tgChatId','tgTestBtn'].forEach(id=>{
document.getElementById(id).disabled=!on})}
async function toggleTelegram(){applyTgEnabled();
const r=await api('/api/config',{telegram:
{enabled:document.getElementById('tgEnabled').checked}});
toast(r.ok?(document.getElementById('tgEnabled').checked?
'Telegram 推送已启用':'Telegram 推送已关闭'):'保存失败')}
async function testTelegram(){await saveSettings();
const r=await api('/api/telegram/test',{});
toast(r.ok?'测试推送已发送':'推送失败：'+(r.error||''))}
async function testOpenList(){await saveSettings();
const r=await api('/api/openlist/test',{});
toast(r.ok?'OpenList 连接成功':'连接失败：'+(r.error||''))}
function applyPrefs(p){
if(Array.isArray(p.categories))curCats=new Set(p.categories);
const set=(id,v)=>{if(v!==undefined&&v!==null)document.getElementById(id).value=v};
set('keyword',p.keyword);set('url',p.urls);set('count',p.count);
set('sorting',p.sorting);set('depth',p.depth);set('urlMode',p.url_mode);set('retryCount',p.retry_count);set('freq',p.freq);
set('minsize',p.minsize);set('interval',p.interval);set('minsizeUnit',p.minsize_unit);
set('intervalUnit',p.interval_unit);
set('maxsize',p.maxsize);set('maxsizeUnit',p.maxsize_unit);
if(p.ext)document.querySelectorAll('.extPick')
.forEach(x=>x.checked=String(p.ext).split(',').includes(x.value));
if(Array.isArray(p.resolutions))document.querySelectorAll('.resPick')
.forEach(x=>x.checked=p.resolutions.includes(x.value));
if(p.crawl_all)document.getElementById('depth').value='all';
if(Array.isArray(p.orientations))document.querySelectorAll('.orientPick')
.forEach(x=>x.checked=p.orientations.includes(x.value));
mselLabels()}
function collectPrefs(){return{categories:[...curCats],
keyword:document.getElementById('keyword').value,
urls:document.getElementById('url').value,
count:document.getElementById('count').value,
sorting:document.getElementById('sorting').value,
depth:document.getElementById('depth').value,
url_mode:document.getElementById('urlMode').value,
retry_count:document.getElementById('retryCount').value,
freq:document.getElementById('freq').value,
minsize:document.getElementById('minsize').value,
minsize_unit:document.getElementById('minsizeUnit').value,
maxsize:document.getElementById('maxsize').value,
maxsize_unit:document.getElementById('maxsizeUnit').value,
ext:pickedRes('extPick').join(','),
interval:document.getElementById('interval').value,
interval_unit:document.getElementById('intervalUnit').value,
resolutions:pickedRes('resPick'),
crawl_all:document.getElementById('depth').value==='all',
url_parallel:document.getElementById('urlMode').value==='par',
retry_count:+document.getElementById('retryCount').value||0,
freq:document.getElementById('freq').value.trim(),
orientations:pickedRes('orientPick'),
}}
let prefsTimer=null;
function savePrefs(){clearTimeout(prefsTimer);
prefsTimer=setTimeout(()=>api('/api/config',{ui_prefs:collectPrefs()}),600)}
document.addEventListener('change',e=>{
if(e.target.closest('.card'))savePrefs()});
function toggleMsel(e,id){e.stopPropagation();
document.querySelectorAll('.mselPanel').forEach(p=>{
if(p.id!==id)p.classList.remove('open')});
document.getElementById(id).classList.toggle('open')}
document.addEventListener('click',e=>{
if(!e.target.closest('.msel'))
document.querySelectorAll('.mselPanel.open')
.forEach(p=>p.classList.remove('open'))});
function mselLabel(id){const p=document.getElementById(id);
const names=[...p.querySelectorAll('input:checked')]
.map(x=>x.parentNode.textContent.trim());
const btn=p.previousElementSibling;
btn.textContent=(names.length?
names.map(n=>n.replace(/\s*\d+×\d+$/,'')).join('、'):'不限')+' ▾';
btn.title=names.length?names.join('、'):'不限'}
function mselLabels(){['extPanel','resPanel','orientPanel']
.forEach(mselLabel)}
function pickedRes(cls){return [...document.querySelectorAll('.'+cls+':checked')]
.map(x=>x.value)}
function minSizeKb(inputId,unitId){
const v=parseFloat(document.getElementById(inputId).value)||0;
return Math.round(document.getElementById(unitId).value==='MB'?v*1024:v)}
function fmtSize(kb){return kb>=1024?(kb/1024).toFixed(1)+'MB':kb+'KB'}
function crawlBody(){
const keyword=document.getElementById('keyword').value.trim();
const urls=document.getElementById('url').value.split('\n')
.map(s=>s.trim()).filter(Boolean);
return{keyword:keyword,urls:urls,body:{
categories:[...curCats],keyword:keyword,urls:urls,
count:document.getElementById('count').value===''?null:
+document.getElementById('count').value,
depth:document.getElementById('depth').value==='all'?0:
+document.getElementById('depth').value,
sorting:document.getElementById('sorting').value,
min_size_kb:minSizeKb('minsize','minsizeUnit'),
max_size_kb:minSizeKb('maxsize','maxsizeUnit'),
resolutions:pickedRes('resPick'),
ext:pickedRes('extPick').join(','),
crawl_all:document.getElementById('depth').value==='all',
orientations:pickedRes('orientPick'),
interval:(+document.getElementById('interval').value||0)*+document.getElementById('intervalUnit').value,
url_parallel:document.getElementById('urlMode').value==='par',
retry_count:+document.getElementById('retryCount').value||0,
freq:document.getElementById('freq').value.trim(),
}}}
async function crawl(){
const test=lastTasks.find(t=>t.body&&t.body.test_only&&
(t.status==='running'||t.status==='paused'));
if(test){taskControl(test.id,test.status==='paused'?'resume':'pause');return}
const{keyword,urls,body}=crawlBody();body.test_only=true;
if(!curCats.size&&!keyword&&!urls.length){
toast('请选择分类、填关键词或填网址');return}
const r=await api('/api/crawl',body);
toast(r.ok?'测试采集开始（不下载不上传）':'失败：'+(r.error||''));loadTasks()}
function clearDefaultForm(){
curCats=new Set();renderCats();
['keyword','url','count','freq'].forEach(i=>document.getElementById(i).value='');
document.querySelectorAll('.extPick,.resPick,.orientPick')
.forEach(x=>x.checked=false);mselLabels();savePrefs()}
async function queueCrawl(){
const{keyword,urls,body}=crawlBody();
if(!curCats.size&&!keyword&&!urls.length){
toast('请选择分类、填关键词或填网址');return}
const r=await api('/api/crawl',body);
toast(r.ok?'已添加任务，立即执行':'失败：'+(r.error||''));
if(r.ok)clearDefaultForm();loadTasks()}
async function saveSchedule(){
const freq=document.getElementById('schedEnabled').checked?
document.getElementById('schedFreq').value:'';
const{keyword,urls,body}=crawlBody();
if(freq&&!curCats.size&&!keyword&&!urls.length){
toast('先选分类、填关键词或网址，再保存定时');return}
const r=await api('/api/schedule',{freq:freq,
time:document.getElementById('schedHour').value+':'+document.getElementById('schedMinute').value,
weekday:+document.getElementById('schedWeekday').value,crawl:body});
toast(r.ok?(freq?'定时已保存，按当前采集设置执行':'定时已关闭')
:'失败：'+(r.error||''));loadConfig()}
function esc(s){return s.replace(/[&<>"]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]))}

let crawlLocked=null;
function lockCrawlSettings(lock){
  if(crawlLocked===lock)return;crawlLocked=lock;
  const card=document.getElementById('crawlCard');if(!card)return;
  card.classList.toggle('locked',lock);
  card.querySelectorAll('input,select,textarea,button').forEach(el=>{
    if(el.id==='pauseBtn'||el.id==='queueBtn'||el.id==='saveEditBtn'||el.id.startsWith('sched'))return;
    el.disabled=lock;});
  if(lock)document.querySelectorAll('.mselPanel.open').forEach(p=>p.classList.remove('open'));
}

function renderUrlStatus(act){
  const box=document.getElementById('urlStatus');if(!box)return;
  if(!act||!act.urls||!act.urls.length){box.innerHTML='';return}
  box.innerHTML=act.urls.map(u=>{
    const cls=u.state==='active'?'uActive':u.state==='done'?'uDone':'uPending';
    const tag=u.state==='active'?'● 正在采集中':u.state==='done'?'✓ 已采集':'○ 待采集';
    return `<div class="${cls}">${tag} ${esc(u.url)}</div>`}).join('');
}
let lastTasks=[];let editingTaskId=null;let selectedTaskId=null;
async function selectTask(id){selectedTaskId=id;
if(id===null){editingTaskId=null;
document.getElementById('saveEditBtn').style.display='none';loadTasks();return}
const t=lastTasks.find(x=>x.id===id);
if(t&&(t.status==='running'||t.status==='paused')){await editTask(id,false)}
else if(t){fillFormFromBody(t.body||{});editingTaskId=null;
document.getElementById('saveEditBtn').style.display='none'}
loadTasks()}
async function cancelSelected(){if(!selectedTaskId)return;taskControl(selectedTaskId,'cancel')}
async function clearSelected(){if(!selectedTaskId)return;
const r=await api('/api/task-control',{id:selectedTaskId,action:'clear'});
toast(r.ok?'已清空任务':'失败：'+(r.error||''));loadTasks()}
async function deleteSelected(){if(!selectedTaskId){toast('没有选中任务');return}
deleteTask(selectedTaskId)}
async function deleteTask(id){
const r=await api('/api/task-control',{id,action:'delete'});
toast(r.ok?'任务已删除':'失败：'+(r.error||''));
if(selectedTaskId===id)selectedTaskId=null;loadTasks()}
async function loadTasks(){const tasks=await api('/api/tasks');lastTasks=tasks;
const box=document.getElementById('tasks');
const listBox=document.getElementById('taskList');
const act=tasks.find(x=>x.status==='running'||x.status==='paused');
lockCrawlSettings(!!act&&act.status==='running'&&!editingTaskId);
renderUrlStatus(act);
const sel=tasks.find(t=>t.id===selectedTaskId);
document.getElementById('pauseBtn').textContent=
sel&&sel.status==='paused'?'继续任务':'暂停任务';
document.getElementById('pauseBtn').style.display=selectedTaskId?'':'none';
document.getElementById('startBtn').style.display=selectedTaskId?'none':'';
const test=tasks.find(t=>t.body&&t.body.test_only&&
(t.status==='running'||t.status==='paused'));
document.getElementById('startBtn').textContent=
test?(test.status==='paused'?'继续测试':'暂停测试'):'测试采集';
document.getElementById('queueBtn').style.display=selectedTaskId?'none':'';
document.getElementById('clearBtn').style.display=selectedTaskId?'':'none';
document.getElementById('deleteBtn').style.display=selectedTaskId?'':'none';
const dotOf=t=>t.status==='running'?'#2ecc71':t.status==='paused'?'#f1c40f':
t.status==='done'?'#4f8cff':t.status==='cancelled'?'#8a919c':'#e74c3c';
const badgeOf=t=>t.status==='running'?'<span class="badge run">进行中</span>':
t.status==='paused'?'<span class="badge">已暂停</span>':
t.status==='cancelled'?'<span class="badge">已取消</span>':
t.status==='done'?'<span class="badge done">完成</span>':'<span class="badge fail">失败</span>';
listBox.innerHTML='<div class="taskListBox">'
+`<div class="taskItem${selectedTaskId===null?' on':''}" onclick="selectTask(null)"><span style="color:#4f8cff">●</span><span style="flex:1">默认任务</span></div>`
+tasks.map(t=>`<div class="taskItem${t.id===selectedTaskId?' on':''}" onclick="selectTask(${t.id})"><span style="color:${dotOf(t)}">●</span><span style="flex:1">${esc(t.title)}</span>${badgeOf(t)}</div>`).join('')
+'</div>';
if(!tasks.length){box.innerHTML='<div class="hint">暂无任务</div>';return}
const t=sel||tasks[0];
const tabs=tasks.map(x=>`<button class="taskTab${x.id===t.id?' on':''}" onclick="selectTask(${x.id})"><span style="color:${dotOf(x)}">●</span> ${esc(x.title)}</button>`).join('');
const pct=t.total?Math.round(t.done/t.total*100):0;
box.innerHTML=`<div class="taskTabs">${tabs}</div><div class="task" style="margin-top:0;border-radius:0 12px 12px 12px">
<div style="display:flex;justify-content:space-between"><b>${esc(t.title)}</b>${badgeOf(t)}</div>
${t.current&&(t.status==='running'||t.status==='paused')?`<div class="hint" style="color:#2ecc71">${esc(t.current)}</div>`:''}
<div class="bar"><i style="width:${pct}%"></i></div>
<div style="font-size:12px;color:#9aa3ad">采集 ${t.total} · <span style="color:#f1c40f">去重 ${t.deduped||0}</span> · 跳过 ${t.skipped}</div>
<div style="font-size:12px;color:#9aa3ad">下载 ${t.done}/${t.total} · <span style="color:#2ecc71">成功 ${t.ok}</span> · <span style="color:#e74c3c">失败 ${t.failed}</span> · 重试 ${t.retrying||0}</div>
<div style="font-size:12px;color:#9aa3ad">上传 ${t.upload_done||0}/${t.upload_total||0} · <span style="color:#2ecc71">成功 ${t.uploaded}</span> · <span style="color:#f1c40f">跳过 ${t.upload_skipped||0}</span> · <span style="color:#e74c3c">失败 ${t.upload_failed||0}</span> · 本地删除 ${t.deleted||0} · ${t.created_at}</div>
<div class="logs">${esc(t.logs.join('\n'))}</div></div>`}

function fillFormFromBody(b){
curCats=new Set(b.categories||[]);renderCats();
const set=(i,v)=>{if(v!==undefined&&v!==null)document.getElementById(i).value=v};
set('keyword',b.keyword||'');set('url',(b.urls||[]).join('\n'));
set('count',b.count===null||b.count===undefined?'':b.count);
set('sorting',b.sorting||'');set('depth',b.crawl_all?'all':(b.depth||0));
set('urlMode',b.url_parallel?'par':'seq');
set('retryCount',b.retry_count===undefined?10:b.retry_count);
set('freq',b.freq||'');
set('minsize',b.min_size_kb?Math.round(b.min_size_kb/1024*100)/100:0);set('minsizeUnit','MB');
set('maxsize',b.max_size_kb?Math.round(b.max_size_kb/1024*100)/100:0);set('maxsizeUnit','MB');
set('interval',b.interval||0);set('intervalUnit','1');
document.querySelectorAll('.extPick').forEach(x=>x.checked=String(b.ext||'').split(',').includes(x.value));
document.querySelectorAll('.resPick').forEach(x=>x.checked=(b.resolutions||[]).includes(x.value));
document.querySelectorAll('.orientPick').forEach(x=>x.checked=(b.orientations||[]).includes(x.value));
mselLabels()}
async function editTask(id,scroll=true){
const t=lastTasks.find(x=>x.id===id);if(!t)return;
if(t.status==='running')await api('/api/task-control',{id,action:'pause'});
editingTaskId=id;selectedTaskId=id;
fillFormFromBody(t.body||{});
document.getElementById('saveEditBtn').style.display='';
lockCrawlSettings(false);
if(scroll)window.scrollTo({top:0,behavior:'smooth'});
toast('任务已暂停，编辑后点「保存编辑并继续」');loadTasks()}
async function saveEdit(){
if(!editingTaskId)return;
const{body}=crawlBody();
const r=await api('/api/task-control',{id:editingTaskId,action:'resume',crawl:body});
toast(r.ok?'已保存，继续采集':'失败：'+(r.error||''));
editingTaskId=null;
document.getElementById('saveEditBtn').style.display='none';
loadTasks()}
async function togglePauseLatest(){
const tasks=await api('/api/tasks');
const t=tasks.find(x=>x.status==='running'||x.status==='paused');
if(!t){toast('没有正在采集的任务');return}
taskControl(t.id,t.status==='paused'?'resume':'pause')}
async function taskControl(id,action){
const payload={id,action};if(action==='resume')payload.crawl=crawlBody().body;
const r=await api('/api/task-control',payload);
toast(r.ok?(action==='pause'?'已暂停':action==='cancel'?'已取消':'已继续'):'失败：'+(r.error||''));
loadTasks()}
function clearTraces(){
document.getElementById('modal').style.display='flex'}
function closeModal(){
document.getElementById('modal').style.display='none'}
document.getElementById('modal').addEventListener('click',e=>{
if(e.target.id==='modal')closeModal()});
async function confirmClearTraces(){
closeModal();
const r=await api('/api/clear-traces',{});
toast(r.ok?'痕迹已清空':'失败：'+(r.error||''));loadTasks()}
let selectedFiles=new Set();let galleryFiles=[];
function updateSelHint(){document.getElementById('selHint').textContent=
selectedFiles.size?'已选 '+selectedFiles.size+' 张':''}
function togglePick(rel,box){box.checked?selectedFiles.add(rel):selectedFiles.delete(rel);
box.closest('figure').classList.toggle('sel',box.checked);updateSelHint()}
function selectAllFiles(all){selectedFiles=all?new Set(galleryFiles.map(f=>f.rel)):new Set();
document.querySelectorAll('#gallery figure').forEach(fig=>{
const rel=fig.dataset.rel;const on=selectedFiles.has(rel);
fig.classList.toggle('sel',on);fig.querySelector('.pick').checked=on});
updateSelHint()}
async function uploadSelected(){if(!selectedFiles.size){toast('先勾选图片');return}
const r=await api('/api/upload',{files:[...selectedFiles],retry_count:+document.getElementById('retryCount').value||0});
toast(r.ok?'上传任务已开始':'失败：'+(r.error||''));loadTasks()}
async function deleteSelected(){if(!selectedFiles.size){toast('先勾选图片');return}
if(!confirm('确定删除选中的 '+selectedFiles.size+' 张本地图片？'))return;
const r=await api('/api/delete',{files:[...selectedFiles]});
selectedFiles.clear();updateSelHint();loadFiles();
toast('已删除 '+(r.deleted||0)+' 张')}
async function loadFiles(){const files=await api('/api/files');galleryFiles=files;
const alive=new Set(files.map(f=>f.rel));
selectedFiles=new Set([...selectedFiles].filter(r=>alive.has(r)));
document.getElementById('gallery').innerHTML=files.map(f=>
`<figure data-rel="${esc(f.rel)}" class="${selectedFiles.has(f.rel)?'sel':''}">
<input type="checkbox" class="pick" ${selectedFiles.has(f.rel)?'checked':''}
onchange="togglePick('${esc(f.rel).replace(/'/g,"\\'")}',this)">
<a href="/files/${encodeURIComponent(f.rel)}" target="_blank">
<img loading="lazy" src="/files/${encodeURIComponent(f.rel)}"></a>
<figcaption title="${esc(f.rel)}">${esc(f.rel)} · ${fmtSize(f.size_kb)}</figcaption></figure>`
).join('')||'<div class="hint">还没有图片</div>';updateSelHint()}
function applyThumbSize(v){const sizes={s:[100,72],m:[150,110],l:[220,160],xl:[320,230]};
const s=sizes[v]||sizes.m;const g=document.getElementById('gallery');
g.style.setProperty('--thumb-w',s[0]+'px');g.style.setProperty('--thumb-h',s[1]+'px');
try{localStorage.setItem('thumbSize',v)}catch(e){}}
(function(){let v='m';try{v=localStorage.getItem('thumbSize')||'m'}catch(e){}
document.getElementById('thumbSize').value=v;applyThumbSize(v)})();
document.getElementById('year').textContent=new Date().getFullYear();

function applyTheme(t){document.body.classList.toggle('light',t==='light');
document.getElementById('themeBtn').textContent=t==='light'?'暗色':'亮色';
try{localStorage.setItem('theme',t)}catch(e){}}
function toggleTheme(){applyTheme(document.body.classList.contains('light')?'dark':'light')}
(function(){let t='dark';try{t=localStorage.getItem('theme')||'dark'}catch(e){}
applyTheme(t)})();
loadConfig();loadTasks();loadFiles();
setInterval(()=>{loadTasks()},1000);
setInterval(()=>{loadFiles()},15000);
</script></body></html>"""

if __name__ == "__main__":
    main()
