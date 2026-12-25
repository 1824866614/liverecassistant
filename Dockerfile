# syntax=docker/dockerfile:1

FROM golang:1.25-bookworm AS builder
ENV GOPROXY=https://goproxy.cn,direct
ENV GOFLAGS=-mod=mod
ENV GOTOOLCHAIN=auto
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/liverecassistant .

FROM debian:bookworm-slim
ENV DEBIAN_FRONTEND=noninteractive
# 需要 non-free 组件才有 Intel 核显的 VAAPI 驱动（iHD），QSV 依赖 libmfx。
RUN sed -i 's|deb.debian.org|mirrors.aliyun.com|g; s|Components: main$|Components: main non-free non-free-firmware|g' /etc/apt/sources.list.d/debian.sources \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      ffmpeg fonts-noto-cjk tzdata ca-certificates curl \
      intel-media-va-driver i965-va-driver libmfx-gen1.2 vainfo \
 && rm -rf /var/lib/apt/lists/*
ENV TZ=Asia/Shanghai
# 内置单色 emoji 字体（Noto Emoji，1,512 个 emoji 码位，含肤色修饰/国旗/emoji 15-16 新增）。
# 必须是单色轮廓字体：容器内 libass 0.17 不支持彩色位图 emoji（Noto Color Emoji 会继续显示方块）。
# 装在标准字体目录 /usr/share/fonts 下，libass 的 fontconfig 缺字回退会自动命中，无需在配置里改字体名。
COPY fonts/NotoEmoji-Regular.ttf /usr/share/fonts/truetype/noto-emoji/
RUN fc-cache -f >/dev/null 2>&1 || true
COPY --from=builder /out/liverecassistant /usr/local/bin/liverecassistant
VOLUME ["/data"]
EXPOSE 18080
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD curl -fsS -o /dev/null http://127.0.0.1:18080/api/status || exit 1
ENTRYPOINT ["/usr/local/bin/liverecassistant"]
CMD ["-data", "/data"]
