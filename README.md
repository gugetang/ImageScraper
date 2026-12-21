# 图片爬取工具

默认关键词爬取（美女 / cosplay / 汉服 / 泳装 / 风景 / 动漫 / 星空 / 夜景 / 手机壁纸等 30 个）、网址爬取，
保存到本地指定目录，支持通过 OpenList 上传到云盘，带 Web UI 管理。
Go 纯标准库实现，单二进制，无第三方依赖。

## 功能

- **整合爬取**：关键词、网址在一个面板里任意组合，同一任务一起爬、跨来源去重。其中默认关键词共 30 个（美女、帅哥、cosplay、汉服、泳装、风景、动漫、游戏、电影、动物、猫咪、狗狗、汽车、摩托、飞机、城市、夜景、建筑、太空、星空、海洋、森林、花卉、美食、运动、科技、抽象、极简、手机壁纸、精选壁纸）可多选/全选，点关键词末尾「+ 添加关键词」填一个词即可添加（名称与搜索词同用该词，保存在配置里并自动选中），点「编辑关键词」可删除关键词（内置的也能删），数据源 Bing → Google → Wallhaven → Openverse → Wikimedia Commons 按序自动兜底（面板「数据源」chips 可多选只用其中几个，默认全选，选择随任务与参数保存；某源无结果/被风控自动换下一个）；数量是每个默认关键词的数量，各默认关键词分子目录保存
- **网址来源**：输入任意网页抓图片（懒加载 `data-src`、srcset 高清图、CSS 背景图），可跟随同域名链接爬多层；可一次填多个网址（每行一个），按网站分子目录保存；网址框在标签区上方，填网址点「提取标签」抓当前页一级标签（同站子链接，自动过滤导航/登录等），标签区切换显示提取的标签（点「返回默认关键词」切回内置默认关键词），勾选标签（或点醒目「全选」一键选当前页面+全部标签）后点「添加任务」只采集选中的，未选中的不访问，一个都不选则只采当前页面；不点提取则按默认关键词采集（网址+选中的默认关键词照常）；「采集测试」只做测试不提取标签；选中标签的图片按 `站点域名/标签名/` 文件夹保存，该标签下子链接页面的图片也归入同一标签文件夹，「当前页面」则直接存 `站点域名/` 下；一级标签每页最多返回 1000 个（超过会显示总数），标签区内联固定显示前 24 个，超过点「展开全部」弹窗查看全部（弹窗内可搜索过滤、全选/全不选），全选包含未显示的全部标签，单任务最多采集 1100 个网址；任务标题只显示首站+网址数，容器更新/重启后运行中任务自动继续，采集阶段已采网址跳过、已发现图片数带回
- **清晰度过滤**：HD 1280×720 / Full HD 1920×1080 / 2K 2560×1440 / 4K 3840×2160 四档可多选（图片按能达到的最高档归类，长边×短边横竖图都算；不选=不限；选了档位时尺寸未知的图片不放行，Wikimedia 选档时下载原图），默认关键词和网址爬取都支持；最小/最大文件大小可按 KB / MB 设置，画廊里大小自动以 KB / MB 显示
- **本地保存**：保存目录在 UI 里设置，可按默认关键词 / 网站分子目录，自动去重、并发下载（并发数 1-64 可调）、带 Referer 防盗链
- **持久去重**：保存目录下维护哈希索引（`.image_hashes.json`），已下载图片重启服务、隔天再爬都自动跳过（URL 命中连请求都不发，内容相同也跳过）；已有图片自动扫描建索引；手动删除的图片允许重新下载，上传后删本地的不再重复爬；可在设置里关闭
- **OpenList 上传**：填 OpenList 地址、账号、密码、云盘目录；勾选「采集后自动上传」才会在采集后自动上传（默认关），也可手动勾选图片上传；远程目录不存在会自动创建，子目录结构同步过去；可勾选「上传成功后删除本地文件」省服务器硬盘（默认不删，上传只是复制一份）
- **Web UI 管理**：任务卡片三段独立进度条（采集进度：已发现/目标，目标未知时不定进度动画；下载进度；上传进度）实时刷新，封禁/重试等待显示倒计时；已下载图片画廊跟随任务标签切换并跟随采集状态自动更新（图标大小小/中/大/特大可调，图片可多选/全选，批量上传选中或删除选中）；系统设置在页眉右上角
- **任务与定时**：手动/定时/恢复任务可同时采集（立即并行开始，用户暂停的保持暂停）；下载与采集抓取共用系统设置「并发数」作为全局上限、多任务共享，上传全局上限 3，不会每任务各开一份打满带宽；定时支持每小时（指定分钟）/每天/每周，错过计划窗口自动补跑一次（每小时本小时内、每天/每周 12 小时内）；暂停可改参数继续并追加新来源，普通继续不重复采集；取消立即中断正在进行的下载/上传请求；404/410 不重试，403/429 按封禁等待，5xx/网络错误指数退避
- **数量与限速**：每词数量 0/空=不限制（单任务总量上限 20000，各来源分别限额、网址图不被默认关键词图截掉）；采集间隔/频率只对真正发请求的图片生效，已下载跳过的不消耗额度
- **关键词数据源**：Bing 图片（`images/async` 接口取原图 murl，自动翻页）、Google 图片（搜索页内嵌数据取原图，排除缩略图域名；Google 风控较严，服务器 IP 常弹 consent/验证，失败自动换源）、Wallhaven（壁纸站 API）、Openverse（开放授权图库聚合）、Wikimedia Commons（维基图库）。预设默认关键词时 Bing/Google 用对应搜索词搜索。Bing/Google 原图来自各站，下载走任务代理与 Referer，仍受鉴黄/带字删除/清晰度过滤
- **代理**：系统设置里配协议/IP/端口（支持 IPv6 与账号密码，密码掩码回填、留空保留已存）；采集面板勾选「使用代理」按任务生效，勾选状态会记住、编辑任务自动回填

## 部署方式

### 方式一：直接运行（本机 / 临时使用）

```bash
git clone https://github.com/gugetang/ImageScraper.git
cd ImageScraper
go build -o imagescraper .
./imagescraper                 # 打开 http://127.0.0.1:8765
./imagescraper --host 0.0.0.0  # 局域网其他设备也能访问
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
ExecStart=/opt/ImageScraper/imagescraper --host 127.0.0.1 --port 8765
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
- OpenList 密码、Telegram token 在 `config.json` 里明文存储，文件权限自动设为 600，注意别把这个文件传到公开仓库（`.gitignore` 已排除）；设置页把密码框清空保存即可清除已存密码/token。保存目录、代理地址保存时校验。
- 环境变量（可选）：
  - `IMAGE_SCRAPER_CONFIG`：配置文件路径
  - `IMAGE_SCRAPER_SAVE_DIR`：默认图片保存目录（UI 里改过之后以配置文件为准）
- **安全**：首次打开需注册管理员（未注册时除注册外接口一律 401）；UI 密码以 PBKDF2-HMAC-SHA256 哈希存储（旧明文登录后自动升级），会话 7 天过期，改密/改用户名/清除密码会吊销全部会话；登录失败限流、CSRF 同源校验、爬取目标禁止内网地址（SSRF 防护）。清除密码后进入待注册状态，任何人可重新注册，公网部署慎用。Telegram 群聊控制建议填「允许控制的用户 ID」。

## 鉴黄 / 带字删除 / 自动分类 / 随机 ID（默认关）

系统设置「鉴黄 / 带字删除 / 分类 / 随机 ID」卡片里四组开关，默认全部关闭，不影响原有采集：

- **鉴黄过滤**：开启后每张图下载完成、落盘前，以 `multipart/form-data` 字段名 `image` POST 到「鉴黄服务地址」，服务返回 JSON 分数（`porn`/`hentai`/`sexy`/`neutral`/`drawing`，0-1，也兼容 `{"scores":{...}}` 嵌套）。`porn + hentai >= 阈值`（默认 0.7）判定露点，删除不保存不上传，任务状态计 `鉴黄删除`；`sexy` 不计入，泳装/比基尼保留。服务超时（15 秒）或失败时放行并记日志，不卡任务；请求并发上限 4。
- **识别字体删除（OCR）**：开启后每张图在鉴黄之后、落盘前用镜像内置 `tesseract`（`-l eng+chi_sim --psm 11`）识别文字，jpg/png 先缩到最长边 800 再识别；识别文本中字母/数字/汉字/假名/谚文字符数 `>= 最小字数`（默认 8）判定带字/水印，删除不保存不上传，任务状态计 `带字删除`。webp/avif/gif 原样喂 tesseract；无 tesseract、超时（30 秒）或识别失败时放行并记日志，不卡任务；识别并发上限 2。非 Docker 部署需自行安装 tesseract 及 eng/chi_sim 语言包。
- **自动分类上传**：开启后按任务的「分类」模式（每词数量旁二选一，默认**按关键词**；点「提取标签」切到网址一级标签时自动切**按标签**，点「返回默认关键词」切回按关键词，也可手动切换）决定上传路径，任务状态按分类计数、日志逐张记录。**按关键词**：预设关键词用其英文 Key 作分类、中文名作标签（如 `beauty/美女`），自由关键词用关键词作分类、来源站作标签，网址图走 AI 识别（固定九类 `random/beauty/scenery/portrait/anime/wallpaper/nature/cosplay/other`，配 AI 接口地址+模型后调 OpenAI 兼容 `chat/completions`，图片 base64 data URL，只回一个分类词；地址可填 `.../v1` 基础地址或完整 `.../chat/completions`，Key 可选），未配 AI 或识别失败归 `other`、标签为一级标签。**按标签**：分类为该图标签（网址图一级标签、关键词图关键词名），标签为来源站主名，路径 `云盘目录/{标签}/{网站}/文件名`，不调 AI。同时开启自动上传时路径为 `云盘目录/{category}/{tag}/文件名`；「上传路径模板」可自定义，占位符 `{remote_dir}`/`{category}`/`{tag}`/`{host}`，留空用默认路径。
- **随机 ID 文件名**：开启后保存/上传文件名改为 6 位字母数字混合随机 ID + 原扩展名，冲突自动换一个；内容 hash 去重不受文件名影响。

配置保存在 `config.json` 的 `filter` 段（`nsfw_enabled`/`nsfw_api_url`/`nsfw_threshold`/`ocr_enabled`/`ocr_min_chars`/`classify_enabled`/`upload_path_template`/`ai_api_url`/`ai_api_key`/`ai_model`/`random_id_enabled`）；AI Key 在设置接口脱敏回显、明文存本地配置文件（权限 600）。

作者：Alilang
