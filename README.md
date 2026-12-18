# 图片爬取工具

两个版本，都是纯 Python 标准库，无需安装依赖（Python 3.8+）。

## Web UI 版（推荐）

```bash
python3 image_scraper_ui.py                 # 本机访问 http://127.0.0.1:8765
python3 image_scraper_ui.py --host 0.0.0.0  # 服务器/局域网访问
```

功能：
- **分类爬取**：美女 / 风景 / 动漫 / 动物 / 汽车 / 城市 / 太空 / 精选壁纸，也可自定义关键词。数据源 Wallhaven → Openverse → Wikimedia Commons 自动兜底。
- **网址爬取**：输入任意网页，抓页面图片（懒加载、srcset、CSS 背景图），可跟随同域名链接爬多层。
- **本地保存**：保存目录在 UI 里设置，可按分类/网站分子目录。
- **OpenList 上传**：在 UI 里填 OpenList 地址、账号、密码、云盘目录；可设爬取后自动上传，也可一键上传全部已下载图片。远程目录不存在会自动创建，子目录结构会同步过去。
- **管理界面**：任务进度和日志、已下载图片画廊。

配置保存在同目录 `config.json`（OpenList 密码明文，文件权限自动设为 600）。
公网暴露时请在 UI 设置里填访问密码，或放在反向代理后面加认证。

### 服务器常驻运行（systemd 示例）

```ini
# /etc/systemd/system/image-scraper.service
[Unit]
Description=Image Scraper UI
After=network.target

[Service]
WorkingDirectory=/opt/image-scraper
ExecStart=/usr/bin/python3 /opt/image-scraper/image_scraper_ui.py --host 127.0.0.1 --port 8765
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

然后用 1Panel/OpenResty 反代一个域名到 127.0.0.1:8765 即可。

## 命令行版

```bash
python3 image_scraper.py <网址> [-o 目录] [-d 深度] [--min-size KB] [--ext jpg,png] [--max N]
```
