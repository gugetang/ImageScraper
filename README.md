# 图片爬取工具

分类爬取（美女 / 风景 / 动漫 / 动物 / 汽车 / 城市 / 太空 / 精选壁纸）、网址爬取，
保存到本地指定目录，支持通过 OpenList 上传到云盘，带 Web UI 管理。
纯 Python 标准库，无需安装任何依赖（Python 3.8+）。

## 功能

- **整合爬取**：分类、关键词、网址在一个面板里任意组合，同一任务一起爬、跨来源去重。其中分类：24 个分类（美女、帅哥、风景、动漫、游戏、电影、动物、猫咪、狗狗、汽车、摩托、飞机、城市、建筑、太空、海洋、森林、花卉、美食、运动、科技、抽象、极简、精选壁纸）可多选/全选，点「编辑分类」可添加分类（名称 + 英文搜索词，保存在配置里）、删除分类（内置的也能删，可恢复），或自定义关键词，数据源 Wallhaven → Openverse → Wikimedia Commons 自动兜底；数量是每个分类的数量，各分类分子目录保存
- **网址来源**：输入任意网页抓图片（懒加载 `data-src`、srcset 高清图、CSS 背景图），可跟随同域名链接爬多层；可一次填多个网址（每行一个），按网站分子目录保存
- **清晰度过滤**：HD 1280×720 / Full HD 1920×1080 / 2K 2560×1440 / 4K 3840×2160 四档可多选（图片按能达到的最高档归类，长边×短边横竖图都算；不选=不限），分类和网址爬取都支持；最小文件大小可按 KB / MB 设置，画廊里大小自动以 KB / MB 显示
- **本地保存**：保存目录在 UI 里设置，可按分类 / 网站分子目录，自动去重、并发下载（并发数 1-64 可调）、带 Referer 防盗链
- **持久去重**：保存目录下维护哈希索引（`.image_hashes.json`），已下载图片重启服务、隔天再爬都自动跳过（URL 命中连请求都不发，内容相同也跳过）；已有图片自动扫描建索引；手动删除的图片允许重新下载，上传后删本地的不再重复爬；可在设置里关闭
- **OpenList 上传**：填 OpenList 地址、账号、密码、云盘目录；可设爬取后自动上传，也可一键上传全部已下载图片；远程目录不存在会自动创建，子目录结构同步过去；可勾选「上传成功后删除本地文件」省服务器硬盘（默认不删，上传只是复制一份）
- **Web UI 管理**：任务进度和日志、已下载图片画廊（图标大小小/中/大/特大可调，图片可多选/全选，批量上传选中或删除选中）、设置管理

## 部署方式

### 方式一：直接运行（本机 / 临时使用）

```bash
git clone https://github.com/gugetang/ImageScraper.git
cd ImageScraper
python3 image_scraper_ui.py                 # 打开 http://127.0.0.1:8765
python3 image_scraper_ui.py --host 0.0.0.0  # 局域网其他设备也能访问
```

### 方式二：服务器常驻（systemd + 反向代理）

适合长期跑在 VPS 上，配合 1Panel / OpenResty / Nginx 反代一个域名。

```bash
# 1. 放到 /opt/ImageScraper
git clone https://github.com/gugetang/ImageScraper.git /opt/ImageScraper

# 2. 写 systemd 服务
cat > /etc/systemd/system/image-scraper.service <<'EOF'
[Unit]
Description=Image Scraper UI
After=network.target

[Service]
WorkingDirectory=/opt/ImageScraper
ExecStart=/usr/bin/python3 /opt/ImageScraper/image_scraper_ui.py --host 127.0.0.1 --port 8765
Restart=on-failure

[Install]
WantedBy=multi-user.target
EOF

# 3. 启动并设开机自启
systemctl daemon-reload
systemctl enable --now image-scraper
systemctl status image-scraper        # 看状态
journalctl -u image-scraper -f        # 看日志
```

然后在 1Panel 里建一个网站，反向代理到 `http://127.0.0.1:8765`，绑定域名并开 HTTPS 即可。
只监听 127.0.0.1 时外部无法直连，必须走反代，相对安全。

更新代码：`cd /opt/ImageScraper && git pull && systemctl restart image-scraper`

### 方式三：Docker / Docker Compose

镜像已发布到 GHCR，仓库自带 `docker-compose.yml`，不用自己构建，
配置和图片持久化在 `./data` 目录。

```yaml
services:
  ImageScraper:
    image: ghcr.io/gugetang/imagescraper:latest
    container_name: ImageScraper
    restart: unless-stopped
    init: true
    ports:
      - "8765:8765"
    volumes:
      - ./data:/data
```

```bash
docker compose up -d             # 拉镜像启动，打开 http://服务器IP:8765
docker compose pull && docker compose up -d   # 更新到最新镜像
docker compose logs -f           # 看日志
docker compose down              # 停止（./data 里的数据保留）
```

在 1Panel 里部署：在「容器 → 编排」里新建编排，把上面的 compose 内容粘进去创建即可；
再建网站反代到 `127.0.0.1:8765`。
如果只想走反代、不暴露端口，把端口改成 `127.0.0.1:8765:8765`。

想自己构建镜像也可以：`docker build -t image-scraper .` 后把 compose 里的
`image:` 换成本地镜像名。

## 配置说明

- 配置保存在 `config.json`（默认在脚本同目录；Docker 部署在数据卷 `/data/config.json`），
  在 Web UI 里改保存目录、OpenList、自动上传等，保存后自动写入。
- OpenList 密码在 `config.json` 里明文存储，文件权限自动设为 600，注意别把这个文件传到公开仓库（`.gitignore` 已排除）。
- 环境变量（可选）：
  - `IMAGE_SCRAPER_CONFIG`：配置文件路径
  - `IMAGE_SCRAPER_SAVE_DIR`：默认图片保存目录（UI 里改过之后以配置文件为准）
- **安全**：公网暴露时请在 UI 设置里填访问密码，或只监听 127.0.0.1 走反向代理并加认证。

## 命令行版

不需要 UI 时用命令行版抓单个网页：

```bash
python3 image_scraper.py <网址> [-o 目录] [-d 深度] [--min-size KB] [--ext jpg,png,webp] [--max N]
# 示例：python3 image_scraper.py https://example.com/gallery -o ./imgs -d 2 --min-size 20
```
