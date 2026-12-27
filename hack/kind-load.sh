#!/usr/bin/env bash
# Loads local images into a kind node: kind-load.sh <cluster> <image>...
#
# `kind load docker-image` imports every platform listed in an image index.
# With Docker's containerd image store (the default on recent Docker and on
# Colima) an index usually has only the local platform on disk, and the import
# fails with "content digest not found". In that case the image is streamed
# into the node's containerd, which then imports the node's platform only.
set -euo pipefail

cluster=$1; shift
for image in "$@"; do
  if kind load docker-image "$image" --name "$cluster" > /dev/null 2>&1; then
    echo "loaded ${image} (kind load)"
    continue
  fi
  for node in $(kind get nodes --name "$cluster"); do
    docker save "$image" | docker exec -i "$node" \
      ctr --namespace=k8s.io images import --snapshotter=overlayfs - > /dev/null
  done
  echo "loaded ${image} (containerd import)"
done
