# DUALSTREAM-HTTPFLV

与常见“只缓存主流、等待主流下一个关键帧”的 HTTP-FLV 服务不同，
本项目可同时接收一条主流和一条短 GOP 辅助流。
**观众接入时，服务先从辅助流的近期关键帧起播，
等主流关键帧到来后切回主流，从而缩短起播等待时间。
在合适的编码、网络和播放器配置下，
**端到端（采集到播放）延迟可达到约 600 ms**；
实际延迟还取决于采集帧率、编码速度、GOP、网络抖动和播放器缓冲。

本仓库提供 Go 实现的 RTMP 接收服务和 HTTP-FLV 分发服务。
视频帧在内存中按 GOP 缓存；主流与辅助流独立编码时，
服务在切换关键帧前发送对应的 AVC 序列头，
使两路帧能够在同一条 FLV 播放连接中切换。

注意：只推主流也可以正常播放。

## 功能与边界

- RTMP 推流端口：`1397`；HTTP-FLV 播放端口：`1398`。
- 支持 `chan0` 至 `chan10` 共 11 个通道；每个通道的辅助流名称为 `chanN-auxiliary`。
- 支持普通播放和双流播放；双流播放请求发起时辅助流尚未就绪，会从主流最近的关键帧起播。
- 当前面向 H.264/AVC 视频；HTTP-FLV 输出不包含音频，也不进行转码、鉴权、录制或 TLS 终止。
- 同一通道的主流和辅助流应使用相同的分辨率、帧率与时间基，并尽量同时开始推送；每个流名只安排一个推流端。辅助流建议使用较短 GOP，通常也可使用较低码率。

## 快速启动

需要 Go 1.23 或更新版本；推流示例需要 FFmpeg，播放示例需要 FFplay。

```bash
go run .
```

也可以构建二进制，或使用 Docker启动：

```bash
go build -o dualstream-httpflv .
./dualstream-httpflv
```

```bash
# 使用docker build 然后启动
docker build -t dualstream-httpflv .
docker run --rm -p 1397:1397 -p 1398:1398 dualstream-httpflv
```

服务目前监听 `0.0.0.0:1397` 与 `0.0.0.0:1398`。以下命令假设 FFmpeg、播放器与服务运行在同一台机器；跨机器使用时，把 `127.0.0.1` 换成服务器可访问的 IP 或域名，并开放两个端口。

| 用途 | 地址（以通道 0 为例） |
| --- | --- |
| 主流 RTMP 推流 | `rtmp://127.0.0.1:1397/live/chan0` |
| 辅助流 RTMP 推流 | `rtmp://127.0.0.1:1397/live/chan0-auxiliary` |
| 普通 HTTP-FLV 播放 | `http://127.0.0.1:1398/play0.flv` |
| 双流 HTTP-FLV 播放 | `http://127.0.0.1:1398/dual/play0.flv` |

将地址中的 `0` 替换为 `0` 至 `10` 即可使用其他通道。建议启动推流、等待首个关键帧进入缓冲区后再打开播放地址；主流尚未就绪时播放请求返回 HTTP 503，可稍后重试。

## 从视频文件推流

下面以 30 fps 的视频文件为例，输出编码为 H.264。`-re` 让 FFmpeg 按文件原始时间速率读取；示例中的 `-an` 表示不推音频，因为当前播放链路只输出视频。

### 只推主流

```bash
ffmpeg -re -i distort-demo-2.mp4 \
  -map 0:v:0 -an \
  -c:v libx264 -preset veryfast -tune zerolatency \
  -profile:v main -level:v 4.1 \
  -b:v 4M -minrate 4M -maxrate 4M -bufsize 4M \
  -g 75 -keyint_min 75 -sc_threshold 0 -bf 0 \
  -fps_mode passthrough -flvflags no_duration_filesize \
  -f flv rtmp://127.0.0.1:1397/live/chan0
```

此时用 `/play0.flv` 播放。也可以请求 `/dual/play0.flv`；没有可用辅助流时，它会从主流关键帧起播。

### 同时推主流与辅助流

一条 FFmpeg 命令从同一输入拆出两路视频，便于保持帧率与时间基一致。主流 GOP 为 75 帧；辅助流 GOP 为 5 帧。在 30 fps 下，分别约为 2.5 秒和 167 ms。辅助流示例使用 800 kbit/s；如果需要与既有推流配置完全一致，可以把它改为 4M。

```bash
ffmpeg -re -i distort-demo-2.mp4 \
  -filter_complex "[0:v]split=2[vmain][vaux]" \
  -map "[vmain]" -an \
  -c:v libx264 -preset veryfast -tune zerolatency \
  -profile:v main -level:v 4.1 \
  -b:v 4M -minrate 4M -maxrate 4M -bufsize 4M \
  -g 75 -keyint_min 75 -sc_threshold 0 -bf 0 \
  -fps_mode passthrough -flvflags no_duration_filesize \
  -f flv rtmp://127.0.0.1:1397/live/chan0 \
  -map "[vaux]" -an \
  -c:v libx264 -preset veryfast -tune zerolatency \
  -profile:v main -level:v 4.1 \
  -b:v 800k -minrate 800k -maxrate 800k -bufsize 800k \
  -g 5 -keyint_min 5 -sc_threshold 0 -bf 0 \
  -fps_mode passthrough -flvflags no_duration_filesize \
  -f flv rtmp://127.0.0.1:1397/live/chan0-auxiliary
```

双流播放使用 `/dual/play0.flv`。普通播放地址始终只从主流关键帧起播。

## 捕获桌面推流

以下命令以 Linux/X11 桌面、1920×1080、30 fps 为例。将 `:0.0` 改成实际的 X11 显示地址；也可以改用 `"$DISPLAY"`。桌面抓取通常是实时输入，因此不需要 `-re`。

### 只推主流

```bash
ffmpeg -f x11grab -framerate 30 -video_size 1920x1080 -i :0.0 \
  -an -c:v libx264 -preset veryfast -tune zerolatency \
  -profile:v main -level:v 4.1 \
  -b:v 4M -minrate 4M -maxrate 4M -bufsize 4M \
  -g 75 -keyint_min 75 -sc_threshold 0 -bf 0 \
  -fps_mode passthrough -flvflags no_duration_filesize \
  -f flv rtmp://127.0.0.1:1397/live/chan0
```

### 同时推主流与辅助流

```bash
ffmpeg -f x11grab -framerate 30 -video_size 1920x1080 -i :0.0 \
  -filter_complex "[0:v]split=2[vmain][vaux]" \
  -map "[vmain]" -an \
  -c:v libx264 -preset veryfast -tune zerolatency \
  -profile:v main -level:v 4.1 \
  -b:v 4M -minrate 4M -maxrate 4M -bufsize 4M \
  -g 75 -keyint_min 75 -sc_threshold 0 -bf 0 \
  -fps_mode passthrough -flvflags no_duration_filesize \
  -f flv rtmp://127.0.0.1:1397/live/chan0 \
  -map "[vaux]" -an \
  -c:v libx264 -preset veryfast -tune zerolatency \
  -profile:v main -level:v 4.1 \
  -b:v 800k -minrate 800k -maxrate 800k -bufsize 800k \
  -g 5 -keyint_min 5 -sc_threshold 0 -bf 0 \
  -fps_mode passthrough -flvflags no_duration_filesize \
  -f flv rtmp://127.0.0.1:1397/live/chan0-auxiliary
```

macOS 可先用 `ffmpeg -f avfoundation -list_devices true -i ""` 查找屏幕设备，再把上述命令的输入部分换成 `-f avfoundation -framerate 30 -i "设备编号:none"`。Windows 可换成 `-f gdigrab -framerate 30 -i desktop`。其余编码参数与输出地址保持一致；采集设备的可用性取决于本机 FFmpeg 构建和系统授权。

## 播放与调低缓冲

使用 FFplay 验证双流播放：

```bash
ffplay -fflags nobuffer -flags low_delay -framedrop \
  -analyzeduration 0 -probesize 32768 \
  http://127.0.0.1:1398/dual/play0.flv
```

只推主流时，把 URL 换为 `http://127.0.0.1:1398/play0.flv`  。 浏览器通常不能直接播放 FLV，需使用支持 HTTP-FLV 的 JavaScript 播放器(如：Jessibuca.js/flv.js)；其缓冲策略也会影响端到端延迟。要测量真实 E2E 延迟，应在采集画面中显示时间，并确保采集端和播放端时钟同步。

## 开发与项目结构

```text
main.go             服务入口
internal/amf0/      RTMP 命令使用的 AMF0 编解码
internal/rtmp/      RTMP 握手、Chunk 与消息封装
internal/session/   单个 RTMP 推流会话
internal/flv/       FLV 封装与 H.264 参数集重映射
internal/server/    RTMP 接收、帧缓冲、HTTP-FLV 分发
```

本地检查：

```bash
go test ./...
go test -race ./...
go vet ./...
```

GitHub Actions 在每次 push 和 pull request 时检查格式、运行 `go vet` 与 race 测试，并构建 Go 二进制和 Docker 镜像。项目采用 [GPL-3.0 许可证](LICENSE)。
