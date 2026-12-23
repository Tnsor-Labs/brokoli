#!/usr/bin/env bash
# Runs AWS Emulator (https://docs.aws.amazon.com/emulator/) for the tests
# that need S3 to answer as AWS does, and prints the environment they read:
#
#   eval "$(scripts/aws-emulator.sh start)"
#   go test ./engine -run '^TestS3File'
#   scripts/aws-emulator.sh stop
#
# There is no ready-made image. The package is pinned by its checksum, taken
# once from a file whose AWS signature was verified. To move to another
# version, verify its .sig first:
# https://docs.aws.amazon.com/emulator/latest/userguide/getting-started-linux.html
set -euo pipefail

version=1.0.1371
sha256=feb6248bbd30bfbd6a2b889472b68fe2ae73104dd0d8d023d97470346bca98ac
port=9297
dir="${BROKOLI_AWS_EMULATOR_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/brokoli-aws-emulator}"

start() {
  if [ "$(uname -sm)" != "Linux x86_64" ]; then
    echo "this script runs the Linux x86_64 package only" >&2
    exit 1
  fi
  if [ ! -x "$dir/$version/opt/aws-emulator/bin/aws-emulator" ]; then
    mkdir -p "$dir"
    curl -fsSL --retry 3 -o "$dir/package.deb" \
      "https://downloads.aws.com/aws-emulator/packages/aws-emulator/LTS/aws-emulator_${version}-1_amd64.deb"
    echo "$sha256  $dir/package.deb" | sha256sum --check --quiet >&2
    dpkg-deb -x "$dir/package.deb" "$dir/$version"
    rm "$dir/package.deb"
  fi
  # Telemetry is on unless it is turned off. Its state, with a certificate
  # and credentials of its own, stays out of ~/.aws.
  HOME="$dir/state" EMULATOR_TELEMETRY=off nohup \
    "$dir/$version/opt/aws-emulator/bin/aws-emulator" --port "$port" --telemetry off \
    >"$dir/log" 2>&1 </dev/null &
  echo $! >"$dir/pid"

  local state="$dir/state/.aws/emulator/$port"
  for _ in $(seq 1 60); do
    if curl -fs --cacert "$state/ca.pem" "https://127.0.0.1:$port/__admin/health" >/dev/null 2>&1; then
      setting() { sed -nE "s/^$1 *= *//p" "$state/emulator_credentials" | head -1; }
      echo "export BROKOLI_TEST_S3_ENDPOINT=https://127.0.0.1:$port"
      echo "export BROKOLI_TEST_S3_ACCESS_KEY=$(setting aws_access_key_id)"
      echo "export BROKOLI_TEST_S3_SECRET_KEY=$(setting aws_secret_access_key)"
      echo "export BROKOLI_TEST_S3_CONDITIONS=true"
      echo "export BROKOLI_OUTBOUND_ALLOW_LOOPBACK=true"
      echo "export SSL_CERT_FILE=$state/ca.pem"
      return
    fi
    sleep 0.5
  done
  echo "AWS Emulator did not start:" >&2
  cat "$dir/log" >&2
  exit 1
}

case "${1:-}" in
  start) start ;;
  stop) kill "$(cat "$dir/pid")" && rm "$dir/pid" ;;
  *) echo "usage: $0 start|stop" >&2; exit 2 ;;
esac
