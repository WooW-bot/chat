# PaiChat 公开直播 CDN 旁路转推（开发：SRS → 生产：腾讯云 / 阿里云直播）

## 架构
```
主播手机 (LiveKit 摄像头推流)
   → LiveKit Egress (RTMP 旁路转推)
      → 开发环境：自建 Docker SRS (rtmp://localhost:1935/live/<meetingID>)
      → 生产环境：腾讯云直播 / 阿里云直播 (替换为对应推流域名即可)
         → HLS (.m3u8)
            → 观众手机 (LiveCoursePlayerPage 现有 HLS 播放器)
```

## 1. 本地启动 SRS
```bash
docker compose -f chat/live/docker-compose.srs.yml up -d srs
```
端口说明：
- `1935`：RTMP 推流端口
- `18080`：HLS (`.m3u8`) / HTTP-FLV 播放端口（避开本机 `8080` 占用）
- `1985`：SRS HTTP 管理 API

## 2. 用 ffmpeg 快速验证 SRS 链路（无需先起 Egress）
```bash
docker exec -it paichat-srs ./objs/ffmpeg/bin/ffmpeg \
  -re -f lavfi -i testsrc=size=1280x720:rate=30 \
  -f lavfi -i sine=frequency=1000:sample_rate=44100 \
  -c:v libx264 -pix_fmt yuv420p -profile:v baseline -preset veryfast -tune zerolatency -g 60 \
  -c:a aac -f flv rtmp://127.0.0.1:1935/live/test
```
然后在 PaiChat「音视频 → 发起 → 公开直播」里填：
```
http://<你的局域网IP>:18080/live/test.m3u8
```

## 3. 启动 LiveKit Egress（自动旁路转推）
```bash
docker compose -f chat/live/docker-compose.srs.yml --profile egress up -d
```
> 切换生产云直播时，只需把推流前缀换成腾讯云/阿里云的 RTMP 域名，把播放前缀换成对应的 HLS CDN 域名（App 端零改动）。
