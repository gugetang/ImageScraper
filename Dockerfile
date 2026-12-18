FROM python:3.12-alpine

WORKDIR /app
COPY image_scraper_ui.py image_scraper.py ./

# 配置和图片都放 /data，挂卷持久化
ENV IMAGE_SCRAPER_CONFIG=/data/config.json \
    IMAGE_SCRAPER_SAVE_DIR=/data/images

EXPOSE 8765
VOLUME ["/data"]

CMD ["python3", "image_scraper_ui.py", "--host", "0.0.0.0", "--port", "8765"]
