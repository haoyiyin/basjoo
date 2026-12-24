#!/usr/bin/env bash
# Build the embedded widget SDK, the Vite SPA and the single pure-Go binary.
# Zero Python dependency.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
WIDGET_DIR="$ROOT_DIR/widget"
FRONTEND_DIR="$ROOT_DIR/frontend-nextjs"
WIDGET_BUNDLE="$WIDGET_DIR/dist/basjoo-widget.min.js"
STATIC_TARGET="$ROOT_DIR/internal/web/static/sdk.js"
SPA_TARGET="$ROOT_DIR/internal/web/spa"
OUT_DIR="$ROOT_DIR"

usage() {
  printf 'Usage: %s [--out <dir>]\n' "$0"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --out)
      [[ $# -ge 2 ]] || { usage >&2; exit 2; }
      OUT_DIR="$2"
      shift 2
      ;;
    --out=*)
      OUT_DIR="${1#--out=}"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      printf 'Unknown argument: %s\n' "$1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"
OUTPUT_BIN="$OUT_DIR/basjoo"

printf '==> Building widget bundle\n'
npm --prefix "$WIDGET_DIR" run build

if [[ ! -f "$WIDGET_BUNDLE" ]]; then
  printf 'Built widget bundle not found: %s\n' "$WIDGET_BUNDLE" >&2
  exit 1
fi

printf '==> Syncing widget bundle to internal/web/static/sdk.js\n'
mkdir -p "$(dirname "$STATIC_TARGET")"
cp "$WIDGET_BUNDLE" "$STATIC_TARGET"
if ! cmp -s "$WIDGET_BUNDLE" "$STATIC_TARGET"; then
  printf 'Widget sync verification failed: %s does not match %s\n' "$STATIC_TARGET" "$WIDGET_BUNDLE" >&2
  exit 1
fi

printf '==> Building frontend SPA\n'
npm --prefix "$FRONTEND_DIR" run build

if [[ ! -d "$FRONTEND_DIR/dist" ]]; then
  printf 'Built frontend directory not found: %s\n' "$FRONTEND_DIR/dist" >&2
  exit 1
fi

printf '==> Syncing frontend SPA to internal/web/spa\n'
mkdir -p "$SPA_TARGET"
# Replace generated assets but preserve the tracked .gitkeep placeholder.
find "$SPA_TARGET" -mindepth 1 ! -name '.gitkeep' -exec rm -rf {} +
[[ -f "$SPA_TARGET/.gitkeep" ]] || : > "$SPA_TARGET/.gitkeep"
cp -R "$FRONTEND_DIR/dist/." "$SPA_TARGET/"

printf '==> Building single Go binary\n'
(
  cd "$ROOT_DIR"
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$OUTPUT_BIN" ./cmd/basjoo
)

printf '==> Release build complete\n'
printf 'Binary: %s\n' "$OUTPUT_BIN"
printf 'Widget: %s\n' "$STATIC_TARGET"
printf 'SPA:    %s\n' "$SPA_TARGET"
