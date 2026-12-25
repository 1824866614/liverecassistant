# 直播回放弹幕录制助手 Docker版

面向极空间 NAS（Z4 Pro / N305 / x86_64）或其他 x86_64 Docker 环境的抖音/B站直播录制工具。
只做四件事：**监控直播间 → 录制原画流 → 抓取并烧录弹幕 → 压制成品并保留原素材**。不做自动投稿/上传。

## 目录结构

```
liverecassistant/
├── Dockerfile
├── docker-compose.yml
├── main.go            # HTTP 服务 + 内嵌 Web 界面
├── config.go          # config.yaml 配置结构、默认值、字段校验
├── douyin.go          # 抖音状态探测 + 拉流地址解析（tWid + 直播间页面）
├── bilibili.go        # B 站状态探测 + 弹幕连接
├── danmaku.go         # 弹幕采集、过滤、JSONL 落盘、ASS 生成
├── douyin_danmaku.go  # 抖音弹幕 websocket（含重连退避 / UA 轮换）
├── record.go          # 开播监控、ffmpeg 分段录制、会话收尾
├── encode.go          # ffprobe 探测、硬件编码探测、无损合并、烧录压制
├── engine.go          # 任务调度、并发控制、磁盘保护、历史记录
├── debug.go           # /api/debug/* 调试接口
├── memory.go          # Go 运行时内存参数
├── migrate.go         # 旧版录像目录迁移
├── util.go            # 日志、版本号、工具函数
├── ui/index.html      # 内置 Web 控制台（添加房间、参数、日志、历史）
└── fonts/             # 内置字体（Noto Emoji 单色，弹幕表情渲染用）
```

## 功能与实现

| 功能 | 实现 |
|---|---|
| 开播监控轮询（poll_interval） | 按平台独立节拍、同平台多房间轮流探测；失败线性退避（上限 5 分钟），成功即清零 |
| 抖音房间探测/拉流 | `douyin.go`：请求 `https://live.douyin.com/<id>` 页面解析状态/房间号/主播名，从 `web_stream_url.flv_pull_url` 取原画 FLV；页面失败时用 enter 接口兜底，再失败走强制 IPv6 页面 |
| 弹幕抓取 | 使用 `github.com/jwwsjlm/douyinLive/v2` 库解析 protobuf 弹幕；B站走自有弹幕连接 |
| 弹幕 ASS | `BuildASS`：横屏 1920x1080 / 竖屏 1080x1920 基准，`\move` 横向滚动，按 `danmaku.*` 字段控制字号/透明度/留白/屏蔽词/防重叠 |
| 录制 TS 分段 → 压制 MP4 | ffmpeg `-c copy` 分段录制 → concat 无损合并 → 烧录 ASS 压制 `<主播>_<日期时间>_encoded.mp4` |
| 分辨率 / 水印 / 时间戳 / CRF / 预设 / 最大码率 | `encoding.*` 配置；横竖屏自动判断 |
| 保留原素材 | 会话目录保留原始 `.ts`、`.ass`、`danmaku.jsonl`、`meta.json`；`encoding.keep_source` 控制 |
| 磁盘保护（disk_space_limit） | 低于阈值不开始录制 |
| Intel 核显硬编 | 自动探测 `h264_qsv` / `h264_vaapi`，失败时自动回退 libx264 |
| 自动投稿 / 上传 / 会员 | 不做 |

## 部署

### 1. 用 Compose 直接跑（推荐）

把源码目录复制到极空间某个可写目录（例如 `/docker/liverecassistant`），在该目录创建 `docker-compose.yml`（同仓库已提供），执行：

```bash
cd /docker/liverecassistant
docker compose up -d --build
```

访问 `http://<极空间IP>:18080` 打开控制台。

说明：
- 镜像名 `liverecassistant:latest`（Docker 要求镜像名全小写），容器名 `LiveRecAssistant`。
- `devices: /dev/dri` 是 Intel 核显透传，极空间的 Docker 界面可能需要在“高级设置”里勾选 GPU/核显映射；如果勾选后容器起不来，把这两行删掉即可，程序会自动回退 CPU 编码。
- 录像目录默认在容器内 `/data/recordings`，对应宿主机 `./data/recordings`。要改到极空间其他盘：改 `docker-compose.yml` 的 `volumes` 映射，或在 Web 界面把“录制根目录”改成容器内挂载点（如 `/recordings`）。
- 8GB 内存下建议：`max_concurrent: 2~3`，`codec: auto`（有核显用硬编），`preset: fast`。

### 2. 手动 docker 命令

```bash
docker build -t liverecassistant:latest ./liverecassistant
docker run -d --name LiveRecAssistant --restart unless-stopped \
  -p 18080:18080 \
  -v /your/nas/path/liverecassistant:/data \
  --device /dev/dri:/dev/dri \
  -e TZ=Asia/Shanghai \
  liverecassistant:latest
```

### 3. 无法在极空间上直接 build 时

在任意 x86_64 Linux / WSL 机器上构建并导出镜像：

```bash
docker build -t liverecassistant:latest ./liverecassistant
docker save liverecassistant:latest -o 直播回放弹幕录制助手.tar
```

把 `直播回放弹幕录制助手.tar` 上传到极空间，在 Docker 界面“镜像 → 导入”里选择该 tar，再用上面 compose 或手动命令运行。

## 使用

1. 打开 `http://<NAS IP>:18080`。
2. 在“添加直播间”填入 `https://live.douyin.com/<抖音号>` 或 `https://live.bilibili.com/<房间号>`（纯数字默认当抖音房间号），点添加。
3. 首次“检查”可验证房间是否在线与主播名。
4. “设置”里按需调整：清晰度、弹幕字号/透明度/滚动时长/占屏比例/屏蔽词、压制参数（CRF、预设、分辨率、水印、时间戳、是否保留原素材）、可选 Cookie（部分 19+/高人气房间需要登录态）。
5. 主播开播后自动开始录制，下播后自动压制；历史记录分「录制历史」「压制历史」，前者打开原素材、后者打开成品。

## 录像目录约定

录像目录尽量浅，录像目录内**只放 .ts / .mp4 / .ass 三种文件**，日志与元数据统一放在 `/data/sessions/`（不在录像目录里）：

```
/data/recordings/
└── <主播名>/
    ├── 原始素材/
    │   ├── <主播>_<YYYY-MM-DD_HH-MM-SS>.ts     # 原素材（多分段下播后自动无损合并成这一个文件）
    │   └── <主播>_<YYYY-MM-DD_HH-MM-SS>.ass    # 弹幕字幕（和原 .ts 同目录、同名）
    ├── 压制成品/
    │   └── <主播>_<YYYY-MM-DD_HH-MM-SS>_encoded.mp4  # 弹幕已烧录的成品
    └── 暂存分段/                                # 录制中临时分段，录完合并后清空

/data/sessions/<主播名>/<YYYY-MM-DD>/<HH-MM-SS>/
    ├── meta.json        # 会话元数据（时长、弹幕数、大小、编码器、状态）
    └── danmaku.jsonl    # 弹幕事件流（t 为相对开播秒数）
```

启动时会自动把旧版目录（`<HH-MM-SS>/source.ts` 等）迁移为新结构，幂等可重复执行。

## 实现要点

1. **开播探测**：`poll_interval` 秒轮询一次页面，从页面内嵌 JSON 提取 `id_str/status/title/user_count_str`，status==2 即开播；从 `web_stream_url.flv_pull_url` 按 `FULL_HD1 → HD1 → SD1 → SD2 → LD1` 优先级取流地址（对应 `video_quality: OD/HD/SD`）。
2. **流地址刷新**：抖音 FLV 地址约 45 分钟过期，录制按 `split_duration` 切段（`0` = 不按时间分段，靠断流/停滞检测兜底），每段结束后重新探测房间并取新地址；下播则结束会话。
3. **分段录制**：`ffmpeg -c copy -f mpegts`，带 `Referer/User-Agent`，连续 25 秒无数据增长视为断流切段；每 30 秒复查开播状态，下播即停。
4. **弹幕采集**：订阅 `WebcastChatMessage / EmojiChatMessage / GiftMessage / MemberMessage`，按 `danmaku.*` 配置过滤（屏蔽词、重复字符、纯表情、短消息、每秒上限、用户冷却），写入 `danmaku.jsonl`。
5. **ASS 生成**：`PlayResX: 1920 / PlayResY: 1080`（竖屏 1080x1920），`Style: Default` 映射 `font/font_size/bold/opacity`、`Style: _Timestamp` 对应 `enable_timestamp`；`\move(x1,y,x2,y)` 横向滚动，按 `top_margin/max_screen_ratio/duration/line_spacing` 计算轨道并做防重叠。竖屏按短边 1080 基准等比放大字号。
6. **压制**：`scale+pad` 到目标分辨率，`drawtext` 水印，`ass=` 烧录弹幕，`libx264 -crf -preset -pix_fmt yuv420p`（或 QSV/VAAPI），音频 `aac 192k`，`-movflags +faststart`。
7. **原素材保留**：`encoding.keep_source` 默认 true；无论是否压制，原素材、弹幕源文件、ASS 都保留。
8. **空壳/异常**：会话总大小 < 100KB 直接清理不压制；录制不到数据时不入压队列。
9. **优雅退出**：SIGTERM 时停止所有会话和编码，等待 ffmpeg 收尾后退出，避免产生半截 MP4。

## 已知限制

- `danmaku.show_gifts/show_enter/show_online_count` 字段已保留但默认关闭（默认只烧普通聊天弹幕）。
- `smart_pruning` 等高级弹幕清理策略未实现，只提供常用过滤项。
- 抖音页面结构与风控随时可能变化；如果“检查”返回风控页/未提取到流地址，请在界面填写 Cookie 或换网络出口。
- Docker 镜像中默认字体为 `Noto Sans CJK SC`，字号与观感按 1920 基准设定。
- Web 控制台没有任何登录鉴权，**只在内网使用**，不要把 18080 暴露到公网。

## 本地验证

```bash
# 依赖：ffmpeg、fonts-noto-cjk、Go 1.25.7
go vet ./...
go test ./...        # 覆盖 ASS/压制流水线、分段合并、引擎全流程（模拟直播流+模拟弹幕）
go build -trimpath -ldflags="-s -w" -o liverecassistant .
```

已验证内容：
- 15 秒合成流（854x480）录制 → 下播 → 生成 56 条 ASS → 压制 1920x1080 MP4，原素材与弹幕文件保留，meta 与历史记录写入正确。
- 多分段录制 → concat 合并 → 压制，原始分段保留在 `parts/`。
- HTTP API（状态/配置读写/添加房间/检查房间/日志/历史）与 Web 页面返回正常。

---

## 支持与赞助

<p align="center">
  <img src="coffee_cartoon.png" alt="一杯拉花咖啡（卡通插画）" width="180" loading="lazy">
</p>

<p align="center">
  如果你觉得本文帮到了你，可以请作者喝杯咖啡。
</p>

<table>
  <tr>
    <td align="center"><b>支付宝</b></td>
    <td align="center"><b>微信打赏</b></td>
  </tr>
  <tr>
    <td align="center"><img src="qr_alipay_clean.png" alt="支付宝收款码" width="140" loading="lazy"></td>
    <td align="center"><img src="qr_wechat_clean.png" alt="微信打赏码" width="140" loading="lazy"></td>
  </tr>
</table>
