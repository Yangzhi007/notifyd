# notifyd

自建通知服务，Go 写的，思路跟 Gotify 一样：**一个应用一个令牌，往一个 HTTP 接口 POST 就能收到推送**。

跟前面那版 Python 实现比，这版是**一个静态二进制**：零第三方依赖、不用 SQLite、不用 Python、不用装任何东西，镜像走 `scratch`，最终体积 15 MB 上下。

## 功能

- 推送接口 `POST /message`，请求头 `X-Gotify-Key`，请求体与 Gotify 兼容
- 网页端 SSE 长连接，消息一到就冒出来，不用刷新
- 三级令牌：应用令牌只推、客户端令牌只读、管理令牌管配置
- 中文界面，能装到手机主屏幕（PWA），后台也能弹通知
- 手机推送（Web Push）用标准库实现，VAPID + RFC 8291 加密，不引第三方包
- 优先级 0–10 着色、按应用筛选、搜索、点击跳转、消息保留期、条数上限

## Docker 部署

```bash
cp .env.example .env        # 可选
docker compose up -d --build
```

跑起来后：

```bash
docker compose ps                     # STATUS 出现 healthy 就是好了
docker compose logs -f --tail=50
```

浏览器打开 `http://NAS地址:8080`，管理令牌在 `data/admin_token.txt`（或者你 `.env` 里写的那串）。

**容器形态**

| 项 | 值 |
|---|---|
| 基础镜像 | 构建用 `golang:1.26-alpine`，运行用 `scratch`，镜像里只有二进制和根证书 |
| 端口 | 容器内固定 8080，宿主机由 `NOTIFY_PORT` 控制 |
| 数据 | `/data` 挂载到 `./data`，三个文件：`journal.ndjson`、`admin_token.txt`、`vapid.pem` |
| 时区 | 镜像内置 tzdata，默认 `TZ=Asia/Shanghai`，消息时间按这个时区显示 |
| 健康检查 | 二进制自带 `-healthcheck`，镜像里不需要 shell 和 curl |
| 重启 | `unless-stopped` |
| 构建联网 | **零依赖，`go build` 全程不下载模块**，只要拉到基础镜像就能构建 |

国内拉不动 Docker Hub，就在 `.env` 里换前缀：

```ini
BASE_IMAGE=docker.m.daocloud.io/golang:1.26-alpine
```

## 不用 Docker

```bash
go build -o notifyd .
./notifyd -listen :8080 -data ./data
```

Windows 上 `go build -o notifyd.exe .` 双击也行，参数一样。交叉编译到 NAS：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o notifyd .
```

常见参数：`-listen`、`-data`、`-admin-token`、`-retention`（保留天数）、`-max-messages`（内存上限）、`-push-disabled`。

## 第一次用

1. 用管理令牌登录网页
2. 设置 → 应用 → 新建（比如「群晖」），复制令牌
3. 推一条：

```bash
curl -X POST http://NAS地址:8080/message \
  -H "X-Gotify-Key: 应用令牌" \
  -H "Content-Type: application/json" \
  -d '{"title":"备份完成","message":"rsync 已同步 24GB","priority":5}'
```

表单和 URL 参数也认，图省事的写法：

```bash
curl -X POST "http://NAS地址:8080/message?token=应用令牌&title=构建完成&message=耗时4分12秒"
```

4. 手机、平板各建一个客户端令牌（设置 → 令牌），那种令牌只能读不能推。

## 接口

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| POST | `/message` | 应用令牌 | 推送，兼容 Gotify |
| GET | `/api/messages` | 客户端 | 列表，支持 `limit` `app_id` `q` `min_priority` `before_id` `after_id` |
| DELETE | `/api/messages/{id}` | 任意 | 删一条 |
| DELETE | `/api/messages` | 管理 | 清空 |
| GET | `/api/stream?token=` | 客户端 | SSE 实时流 |
| GET/POST | `/api/apps` | 管理 | 应用管理 |
| GET/POST | `/api/clients` | 管理 | 只读令牌 |
| POST | `/api/push/subscribe` | 客户端 | 订阅浏览器推送 |
| GET | `/api/health` | 公开 | 健康检查 |

令牌放 `X-Gotify-Key`，也接受 `Authorization: Bearer` 和 `?token=`。

## 手机推送

默认开启，密钥首次启动自动生成到 `data/vapid.pem`，不用你配。

手机浏览器打开网页 → 添加到主屏幕 → 从图标进入 → 设置 → 通知 → 订阅推送。
iOS 要 16.4 以上，且必须从主屏幕图标进，Safari 直接开网页收不到。

不想用就把 `.env` 里 `PUSH_DISABLED=1`，或者启动加 `-push-disabled`。

## 数据怎么存的

不引数据库，一个追加写的日志文件 `journal.ndjson`，每行一条记录（应用、令牌、消息、订阅），进程重启按行回放。消息删除、清空也只是追加一条标记，记录数膨胀到一定比例会自动压成快照。

好处是：断电最多丢最后一行、备份就是拷目录、想查数据直接 `tail` 文件。上限由 `-max-messages` 控制，超了丢最旧的。

## 反代注意

`/api/stream` 是长连接，Lucky / Nginx 反代必须关缓冲、拉长超时：

```nginx
location /api/stream {
    proxy_pass http://127.0.0.1:8080;
    proxy_buffering off;
    proxy_read_timeout 600s;
}
```

## 自检

```bash
go test ./...          # 里面有一条用 RFC 8291 官方测试向量校验 Web Push 加密
docker compose exec notifyd /notifyd -healthcheck && echo ok
```

## 和 Gotify 的差别

Gotify 有成熟的安卓客户端和完整用户体系，适合多人共用。这个项目是给「一个人、几台机器、要能跟自己的脚本死磕」的场景：没有账号系统，三个令牌说完；没有数据库；网页就是客户端；单个二进制，扔哪都能跑。

## 目录

```
main.go           启动、参数、健康检查
server.go         路由、鉴权、SSE、静态页面
store.go          日志式存储
webpush.go        VAPID + RFC 8291 加密
webpush_test.go   RFC 测试向量
web/index.html    网页端（单文件，中文）
web/sw.js         推送用的 Service Worker
examples/         接入示例
```