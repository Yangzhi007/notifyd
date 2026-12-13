#!/bin/sh
# 容器挂了就推通知，只需要 curl
# 用法：NOTIFY=http://127.0.0.1:8080 TOKEN=应用令牌 sh docker-events.sh

NOTIFY="${NOTIFY:-http://127.0.0.1:8080}"
TOKEN="${TOKEN:?请设置 TOKEN 环境变量}"

docker events --filter 'type=container' --filter 'event=die' --format '{{json .}}' |
while read -r line; do
  name=$(echo "$line" | sed -n 's/.*"name":"\([^"]*\)".*/\1/p')
  [ -z "$name" ] && name="unknown"
  [ "$name" = "notifyd" ] && continue   # 自己挂了推不出去
  curl -sS -X POST "$NOTIFY/message" \
    -H "X-Gotify-Key: $TOKEN" \
    -H "Content-Type: application/json" \
    -d "{\"title\":\"容器退出：$name\",\"message\":\"docker ps -a 看退出码\",\"priority\":8}" \
    >/dev/null
done