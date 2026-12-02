FROM golang:1.26-trixie AS build
WORKDIR /src

COPY apps/api/go.mod apps/api/go.sum ./
RUN go mod download

COPY apps/api/cmd ./cmd
COPY apps/api/internal ./internal
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/dreamreel ./cmd/worker

FROM debian:trixie-slim AS runtime
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 dreamreel \
    && useradd --uid 10001 --gid 10001 --no-create-home dreamreel
WORKDIR /app
COPY --chmod=0444 apps/api/configs/docker.yaml /app/config.yaml

FROM runtime AS worker
COPY --from=build /out/worker /usr/local/bin/worker
USER dreamreel
EXPOSE 9091
CMD ["worker", "-config", "/app/config.yaml"]

FROM runtime AS api
RUN apt-get update \
    && apt-get install -y --no-install-recommends ffmpeg \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -o dreamreel -g dreamreel /app/uploads
COPY --from=build /out/dreamreel /usr/local/bin/dreamreel
USER dreamreel
EXPOSE 8080
CMD ["dreamreel", "-config", "/app/config.yaml"]
