#!/bin/sh
set -eu

image=ghcr.io/bigapuyo98-crypto/sub2api:latest
configured=$(docker compose "$@" config --format json sub2api | jq -er '.services.sub2api.image')
if [ "$configured" != "$image" ]; then
    printf 'sub2api: Compose 镜像不是 %s，停止自动更新\n' "$image" >&2
    exit 1
fi

docker pull --quiet "$image"
running=$(docker container inspect --format '{{.Image}}' sub2api)
latest=$(docker image inspect --format '{{.Id}}' "$image")
if [ "$running" = "$latest" ]; then
    printf '%s sub2api: unchanged %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$running"
    exit 0
fi

printf '%s sub2api: updating %s -> %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$running" "$latest"
exec docker compose "$@" up -d --no-deps --no-build --pull never --wait --wait-timeout 240 sub2api
