#!/bin/sh
set -eu

updater=$(dirname "$0")/../daily-image-update.sh
tmp=$(mktemp -d)
trap 'rm -f "$tmp/docker" "$tmp/calls"; rmdir "$tmp"' EXIT
export PATH="$tmp:$PATH" CALLS="$tmp/calls" IMAGE=ghcr.io/bigapuyo98-crypto/sub2api:latest
cat > "$tmp/docker" <<'SH'
#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$CALLS"
case "$*" in
  'compose -p fixture config --format json sub2api') printf '{"services":{"sub2api":{"image":"%s"}}}\n' "${CONFIG_IMAGE:-$IMAGE}" ;;
  "pull --quiet $IMAGE") exit "${PULL_EXIT:-0}" ;;
  'container inspect --format {{.Image}} sub2api') echo old-id ;;
  "image inspect --format {{.Id}} $IMAGE") echo "$CANDIDATE" ;;
  'compose -p fixture up -d --no-deps --no-build --pull never --wait --wait-timeout 240 sub2api') exit 0 ;;
  *) exit 64 ;;
esac
SH
chmod 700 "$tmp/docker"
export CANDIDATE=old-id
sh "$updater" -p fixture
! grep -q ' up ' "$CALLS" || exit 1
export CANDIDATE=new-id
sh "$updater" -p fixture
[ "$(grep -c ' up ' "$CALLS")" = 1 ]
: > "$CALLS"
if PULL_EXIT=1 sh "$updater" -p fixture; then exit 1; fi
! grep -q ' up ' "$CALLS" || exit 1
: > "$CALLS"
if CONFIG_IMAGE=wrong/image:latest sh "$updater" -p fixture; then exit 1; fi
! grep -Eq '^pull | up ' "$CALLS" || exit 1
printf 'daily-image-update: 4 cases passed\n'
