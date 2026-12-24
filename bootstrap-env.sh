#!/bin/sh
# Bootstrap a permissive project .env for zero-config deployments.
# Pure POSIX sh: no python3 dependency.
set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
PROJECT_ROOT=${BASJOO_PROJECT_ROOT:-$SCRIPT_DIR}

ENV_PATH="$PROJECT_ROOT/.env"
EXAMPLE_PATH="$PROJECT_ROOT/.env.example"

if [ -f "$ENV_PATH" ]; then
  :
elif [ -f "$EXAMPLE_PATH" ]; then
  cp "$EXAMPLE_PATH" "$ENV_PATH"
else
  : > "$ENV_PATH"
fi

get_value() {
  key=$1
  file=$2
  [ -f "$file" ] || return 0
  awk -v key="$key" '
    BEGIN { found = 0 }
    {
      line = $0
      sub(/^[ \t]+/, "", line)
      if (!found && index(line, key "=") == 1) {
        value = substr(line, length(key) + 2)
        sub(/^[ \t]+/, "", value)
        sub(/[ \t\r]+$/, "", value)
        result = value
        found = 1
      }
    }
    END { printf "%s", result }
  ' "$file"
}

upsert_value() {
  key=$1
  value=$2
  file=$3
  tmp="${file}.tmp.$$"
  if [ -f "$file" ]; then
    awk -v key="$key" -v value="$value" '
      BEGIN { done = 0 }
      {
        line = $0
        trimmed = line
        sub(/^[ \t]+/, "", trimmed)
        if (!done && index(trimmed, key "=") == 1) {
          print key "=" value
          done = 1
        } else {
          print line
        }
      }
      END {
        if (!done) {
          print key "=" value
        }
      }
    ' "$file" > "$tmp"
  else
    printf '%s=%s\n' "$key" "$value" > "$tmp"
  fi
  mv "$tmp" "$file"
}

apply_default() {
  key=$1
  default=$2
  force=${3:-0}
  current=$(get_value "$key" "$ENV_PATH")
  if [ "$force" = "1" ] || [ -z "$current" ]; then
    upsert_value "$key" "$default" "$ENV_PATH"
  fi
}

needs_generation() {
  normalized=$(printf '%s' "$1" | tr -d '[:space:]')
  case "$normalized" in
    ""|change-me-in-production|your-secret-key-change-in-production|dev-secret-key)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

generate_urlsafe_secret() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' | tr -d '\n'
  else
    dd if=/dev/urandom bs=32 count=1 2>/dev/null | base64 | tr '+/' '-_' | tr -d '=' | tr -d '\n'
  fi
}

generate_fernet_key() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -base64 32 | tr '+/' '-_' | tr -d '\n'
  else
    dd if=/dev/urandom bs=32 count=1 2>/dev/null | base64 | tr '+/' '-_' | tr -d '\n'
  fi
}

# Zero-config defaults. CORS defaults are forced permissive; everything else
# only fills a missing or empty value.
apply_default ALLOWED_ORIGINS '*' 1
apply_default ALLOWED_METHODS 'GET,POST,PUT,DELETE,OPTIONS'
apply_default ALLOWED_HEADERS 'Content-Type,Authorization,X-Requested-With,Accept' 1
apply_default SECRET_KEY_FILE '/app/data/.secret_key'
apply_default ENCRYPTION_KEY_FILE '/app/data/.encryption_key'

current_secret=$(get_value SECRET_KEY "$ENV_PATH")
if needs_generation "$current_secret"; then
  upsert_value SECRET_KEY "$(generate_urlsafe_secret)" "$ENV_PATH"
fi

current_encryption=$(get_value ENCRYPTION_KEY "$ENV_PATH")
if needs_generation "$current_encryption"; then
  upsert_value ENCRYPTION_KEY "$(generate_fernet_key)" "$ENV_PATH"
fi

printf 'Prepared %s\n' "$ENV_PATH"
