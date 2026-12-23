#!/bin/sh
# Compiles Greet.java, uploads it as a task bundle, and runs the pipeline.
# See ../README.md.
set -eu
cd "$(dirname "$0")"

server=${BROKOLI_SERVER:-http://localhost:8080}
build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT

post() { # post <path> <file> <content type>
	curl --fail-with-body --silent --show-error -X POST "$server/api/$1" \
		-H "Authorization: Bearer ${BROKOLI_TOKEN:-}" -H "Content-Type: $3" --data-binary "@$2"
	echo
}

javac --release 17 -d "$build/classes" Greet.java
digest=$(brokoli bundle jvm --name greet --classes "$build/classes" \
	--entrypoint 'Greet#greet' --out "$build/greet.tar.gz" | sed -n 's/^digest: //p')
post "task-bundles-v2/$digest" "$build/greet.tar.gz" application/gzip

sed "s/BUNDLE_DIGEST/$digest/" pipeline.json >"$build/pipeline.json"
post pipelines "$build/pipeline.json" application/json

brokoli run hello-world-java --server "$server" --api-key "${BROKOLI_TOKEN:-}" --follow
