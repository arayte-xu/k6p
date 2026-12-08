# 单镜像多二进制：控制面与 Agent 共用同一个运行时，靠 entrypoint 区分。
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

# k6 官方镜像自带静态二进制，直接取过来，避免在 runtime 里再做一次网络安装。
FROM grafana/k6:0.54.0 AS k6

FROM alpine:3.20
RUN adduser -D -u 10001 k6p \
 && mkdir -p /data && chown k6p /data

COPY --from=k6 /usr/bin/k6 /usr/local/bin/k6
COPY --from=build /out/k6p-server /usr/local/bin/k6p-server
COPY --from=build /out/k6p-agent  /usr/local/bin/k6p-agent
COPY --from=build /out/k6p        /usr/local/bin/k6p

ENV K6_BIN=/usr/local/bin/k6
WORKDIR /data
USER k6p

EXPOSE 8080 9090
ENTRYPOINT ["k6p-server"]