#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "Usage: $0 [--build] <DEPLOY_DIR>" >&2
}

BUILD=false
DEPLOY_DIR=""

for arg in "$@"; do
  case "$arg" in
    --build)
      BUILD=true
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    -*)
      echo "Unknown option: $arg" >&2
      usage
      exit 1
      ;;
    *)
      if [ -n "$DEPLOY_DIR" ]; then
        echo "Error: unexpected argument: $arg" >&2
        usage
        exit 1
      fi
      DEPLOY_DIR="$arg"
      ;;
  esac
done

if [ -z "${DEPLOY_DIR// }" ]; then
  usage
  exit 1
fi

ARCH="${ARCH:-amd64}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
LINUX_BIN="$REPO_ROOT/bin/phototracker-linux-${ARCH}"

if [ "$BUILD" = true ]; then
  npm --prefix "$REPO_ROOT/web" run build
  (cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -o "bin/phototracker-linux-${ARCH}" ./cmd/phototracker)
fi

if [ ! -f "$LINUX_BIN" ]; then
  echo "Error: expected Linux binary not found: $LINUX_BIN" >&2
  echo "Run 'make build-linux ARCH=${ARCH}' or pass '--build' to this script." >&2
  exit 1
fi

mkdir -p \
  "$DEPLOY_DIR/app" \
  "$DEPLOY_DIR/data" \
  "$DEPLOY_DIR/tools/linux"

tmp_bin="$DEPLOY_DIR/app/phototracker.tmp.$$"
cp "$LINUX_BIN" "$tmp_bin"
chmod +x "$tmp_bin"
mv -f "$tmp_bin" "$DEPLOY_DIR/app/phototracker"

cat <<'EOF' > "$DEPLOY_DIR/start.sh"
#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

# Load optional Linux-specific overrides without clobbering process env vars.
if [ -f "$SCRIPT_DIR/.env.linux" ]; then
  declare -A _env_overrides=()
  while IFS= read -r raw_line || [ -n "$raw_line" ]; do
    line="${raw_line%$'\r'}"
    line="${line#"${line%%[![:space:]]*}"}"
    case "$line" in
      ''|\#*) continue ;;
    esac
    if [[ "$line" == export[[:space:]]* ]]; then
      line="${line#export}"
      line="${line#"${line%%[![:space:]]*}"}"
    fi
    if [[ "$line" =~ ^([A-Za-z_][A-Za-z0-9_]*)[[:space:]]*=(.*)$ ]]; then
      key="${BASH_REMATCH[1]}"
      val="${BASH_REMATCH[2]}"
      val="${val#"${val%%[![:space:]]*}"}"
      val="${val%"${val##*[![:space:]]}"}"
      if [[ "$val" =~ ^\"(.*)\"$ ]]; then
        val="${BASH_REMATCH[1]}"
      elif [[ "$val" =~ ^\'(.*)\'$ ]]; then
        val="${BASH_REMATCH[1]}"
      elif [[ "$val" == *" #"* ]]; then
        val="${val%% #*}"
        val="${val%"${val##*[![:space:]]}"}"
      fi
      _env_overrides["$key"]="$val"
    fi
  done < "$SCRIPT_DIR/.env.linux"
  if [ "${#_env_overrides[@]}" -gt 0 ]; then
    for key in "${!_env_overrides[@]}"; do
      if [ -z "${!key+x}" ]; then
        export "$key=${_env_overrides[$key]}"
      fi
    done
  fi
  unset _env_overrides
fi

# Expose optional local media tools (exiftool, ffmpeg, heif-convert).
# Prepend generic tools/ first, then tools/linux/ so OS-specific binaries win.
if [ -d "$SCRIPT_DIR/tools" ]; then
  export PATH="$SCRIPT_DIR/tools:$PATH"
fi
if [ -d "$SCRIPT_DIR/tools/linux" ]; then
  export PATH="$SCRIPT_DIR/tools/linux:$PATH"
fi

APP_PORT="${PORT:-}"
if [ -z "$APP_PORT" ] && [ -f "$SCRIPT_DIR/.env" ]; then
  APP_PORT="$(sed -n 's/^[[:space:]]*\(export[[:space:]]\{1,\}\)\{0,1\}PORT[[:space:]]*=[[:space:]]*\([^#[:space:]]*\).*$/\2/p' "$SCRIPT_DIR/.env" | tail -n 1 | tr -d '\r"'"'"'')"
fi
APP_PORT="${APP_PORT:-8080}"

BIN_PATH="$SCRIPT_DIR/app/phototracker"
if [ ! -x "$BIN_PATH" ]; then
  echo "Error: '$BIN_PATH' is missing or not executable." >&2
  exit 1
fi

echo "Starting Photo View Tracker at http://127.0.0.1:${APP_PORT}"
echo "Press Ctrl+C to stop cleanly (checkpoints SQLite WAL)."

if [ -z "${NO_BROWSER:-}" ] && { [ -n "${DISPLAY:-}" ] || [ -n "${WAYLAND_DISPLAY:-}" ]; } && command -v xdg-open >/dev/null 2>&1; then
  (sleep 1 && xdg-open "http://127.0.0.1:${APP_PORT}") >/dev/null 2>&1 &
fi

exec "$BIN_PATH"
EOF
chmod +x "$DEPLOY_DIR/start.sh"

# Never overwrite an existing .env file.
if [ ! -e "$DEPLOY_DIR/.env" ]; then
  cat <<'EOF' > "$DEPLOY_DIR/.env"
# Photo View Tracker Portable Configuration
# Shared by Windows (start.bat) and Linux (start.sh).
# To override OS-specific absolute photo paths, create .env.windows or .env.linux
# next to this file (for example: LIBRARY_PATH=X:\MyPhotos or LIBRARY_PATH=/mnt/x/MyPhotos).

LIBRARY_PATH=./library
DB_PATH=./data/photos.db
CACHE_PATH=./data/cache

HOST=127.0.0.1
PORT=8080
AUTH_DISABLED=true

LOG_FORMAT=text
LOG_LEVEL=info
EOF
fi

echo "Deployed Linux bundle to: $DEPLOY_DIR"
