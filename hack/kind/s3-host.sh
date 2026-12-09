#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Runs SeaweedFS (S3 on 8333) as a plain Docker container on the "kind"
# network, OUTSIDE any kind cluster, so its data outlives the cluster: the
# restore drill (test/e2e/restore_test.go) deletes the cluster and restores
# into a new one from what this store holds. Data is in the Docker volume
# <name>-data. The S3 port is also published on 127.0.0.1:${KIND_S3_HOST_PORT:-18333}
# for the test. Prints the container's address on the kind network.
#
#   hack/kind/s3-host.sh [name]        # default ployd-s3
#   docker rm -f ployd-s3 && docker volume rm ployd-s3-data   # clean up
set -euo pipefail

name=${1:-ployd-s3}
version=${SEAWEEDFS_VERSION:-4.57}
port=${KIND_S3_HOST_PORT:-18333}

docker network inspect kind >/dev/null 2>&1 || {
  echo "s3-host: the docker network \"kind\" does not exist; create the kind cluster first" >&2
  exit 1
}
if ! docker inspect "$name" >/dev/null 2>&1; then
  docker run -d --name "$name" --network kind --restart unless-stopped \
    -p "127.0.0.1:$port:8333" -v "$name-data:/data" \
    "chrislusf/seaweedfs:$version" server -dir=/data -s3 -s3.port=8333 \
    -master.volumeSizeLimitMB=64 -volume.max=0 >/dev/null
fi
docker start "$name" >/dev/null
for i in $(seq 60); do
  code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/") || code=000
  [[ $code != 000 ]] && break
  [[ $i == 60 ]] && { echo "s3-host: $name does not answer on 127.0.0.1:$port" >&2; docker logs --tail 50 "$name" >&2; exit 1; }
  sleep 1
done
docker inspect -f '{{with index .NetworkSettings.Networks "kind"}}{{.IPAddress}}{{end}}' "$name"
