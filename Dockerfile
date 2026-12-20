FROM golang:alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /imagescraper .

FROM alpine:latest
RUN apk add --no-cache ca-certificates tesseract-ocr tesseract-ocr-data-chi_sim tesseract-ocr-data-eng
WORKDIR /app
COPY --from=build /imagescraper /app/imagescraper

# 配置和图片都放 /data，挂卷持久化
ENV IMAGE_SCRAPER_CONFIG=/data/config.json \
    IMAGE_SCRAPER_SAVE_DIR=/data/images

EXPOSE 8765
VOLUME ["/data"]

CMD ["/app/imagescraper", "--host", "0.0.0.0", "--port", "8765"]
