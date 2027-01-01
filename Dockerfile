# GoalOS Docker 镜像 — ghcr.io
# 多阶段构建：编译 daemon/CLI/插件并按最终 Linux 字节签名 → 最小运行时
FROM golang:1.25-alpine AS builder
WORKDIR /build
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false -ldflags="-s -w" -o goalos-daemon ./cmd/goalos/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false -ldflags="-s -w" -o goalos ./cmd/goalos-cli/
RUN mkdir -p bin/plugins/capability/shell-executor bin/plugins/capability/websearch
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false -ldflags="-s -w" -o bin/plugins/capability/shell-executor/plugin-shell ./cmd/plugin-shell
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false -ldflags="-s -w" -o bin/plugins/capability/websearch/plugin-websearch ./cmd/plugin-websearch
RUN set -eu; for manifest in plugins/*/*/plugin.json; do \
      [ -f "$manifest" ] || { echo "no source plugin manifests found" >&2; exit 1; }; \
      rel=${manifest#plugins/}; dest="bin/plugins/$rel"; \
      mkdir -p "$(dirname "$dest")"; cp "$manifest" "$dest"; \
    done
RUN go run scripts/update_plugin_signatures.go -root bin/plugins

FROM alpine:3.21
# bubblewrap 是 Linux pluginrunner 的强制 OS 沙箱承载；缺失时插件 fail-closed，绝不裸跑回退。
RUN apk add --no-cache ca-certificates curl bubblewrap
WORKDIR /app
COPY --from=builder /build/goalos-daemon /build/goalos /usr/local/bin/
COPY --from=builder /build/bin/plugins /app/plugins
COPY scripts/docker_entrypoint.sh /usr/local/bin/goalos-docker-entrypoint
RUN mkdir -p /root/.goalos/config /root/Goals \
    && chmod 0555 /usr/local/bin/goalos-docker-entrypoint
ENV GOALOS_PORT=18920
EXPOSE 18920
VOLUME ["/root/.goalos", "/root/Goals"]
HEALTHCHECK --interval=10s --timeout=3s CMD curl -f http://localhost:${GOALOS_PORT}/api/health || exit 1
ENTRYPOINT ["goalos-docker-entrypoint"]
