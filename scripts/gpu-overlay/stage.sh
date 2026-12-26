#!/usr/bin/env bash
# stage.sh <out-dir> [amd64|arm64]: assembles the bundle install.sh puts into a tenant image (D93):
# Mokka's released image at its pinned digest (its /usr/local bin and lib), Mokka's own GPU
# profiles at the pinned k8s-test-infra commit (checked against their sha256), dctwin-gpu built
# from this repository for the architecture, the stand-in driver's source and the unit. Writes
# <out-dir>/bundle/ and <out-dir>/dctwin-gpu-overlay-<arch>.tar.gz.
#
#   MOKKA_DIR=/path  an extracted image's /usr/local (bin/, lib/) instead of pulling it
#   ENGINE=podman    the container engine (default: docker, else podman)
set -euo pipefail
OUT=${1:?usage: stage.sh <out-dir> [amd64|arm64]}
ARCH=${2:-amd64}
HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)
# internal/mokka's Mokka and MokkaCommit
MOKKA_IMAGE=ghcr.io/nvidia/nvml-mock@sha256:9583cc6e9ce53ff54bda4f34072fd64460364c907a4af17419fffec36dac6238
MOKKA_COMMIT=e2950d58bdace638f3a522005978cc278ffa95d7
MOKKA_PROFILES=https://raw.githubusercontent.com/NVIDIA/k8s-test-infra/$MOKKA_COMMIT/deployments/nvml-mock/helm/nvml-mock/profiles
declare -A SHA=(
	[h100]=5121352b0b340ef19bdacdbb8322b268d7121f3b70c3690b717c6cab458840b2
	[a100]=ec8a84f1e39816dd2d7630b6a30c723f759f2b3a79bef56eca6adc380d1e420f
	[b200]=bfa5f1bbbad7043702f8c7067abedcef50dd41df46d970f0d3afe0675f53c068
	[gb200]=24cac9573912fc707ef86b09f911877fd790fcbbac374f71354256643eff8616
	[gb300]=1d791ab115d5c7613ea8533b55ce97bd0a3f53a80db5c1cf63002b80213b12f2
)
B=$OUT/bundle
rm -rf "$B" && mkdir -p "$B/bin" "$B/profiles" "$B/nvidia-stub" "$B/mlx5-stub"
if [ -z "${MOKKA_DIR:-}" ]; then
	ENGINE=${ENGINE:-$(command -v docker || command -v podman)}
	MOKKA_DIR=$OUT/mokka-$ARCH
	if [ ! -x "$MOKKA_DIR/bin/node-agent" ]; then
		$ENGINE image inspect "$MOKKA_IMAGE" >/dev/null 2>&1 || $ENGINE pull -q --platform "linux/$ARCH" "$MOKKA_IMAGE" >/dev/null
		rm -rf "$MOKKA_DIR" && mkdir -p "$MOKKA_DIR"
		c=$($ENGINE create --platform "linux/$ARCH" "$MOKKA_IMAGE" true)
		$ENGINE cp "$c:/usr/local/bin" "$MOKKA_DIR/bin"
		$ENGINE cp "$c:/usr/local/lib" "$MOKKA_DIR/lib"
		$ENGINE rm "$c" >/dev/null
	fi
fi
mkdir -p "$B/mokka/bin" "$B/mokka/lib"
cp "$MOKKA_DIR"/bin/{node-agent,nvml-mock-ctl,nvidia-smi} "$B/mokka/bin/"
cp -P "$MOKKA_DIR"/lib/libnvidia-ml.so.* "$MOKKA_DIR"/lib/libcuda.so.* "$B/mokka/lib/"
for p in "${!SHA[@]}"; do
	f=$B/profiles/$p.yaml
	curl -fsSL "$MOKKA_PROFILES/$p.yaml" -o "$f"
	echo "${SHA[$p]}  $f" | sha256sum -c - >/dev/null || { echo "stage.sh: $p.yaml does not match its pinned sha256" >&2; exit 1; }
done
(cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH go build -trimpath -o "$B/bin/dctwin-gpu" ./cmd/dctwin-gpu)
cp "$HERE"/nvidia-stub/{Kbuild,nvidia_stub.c} "$B/nvidia-stub/"
cp "$HERE"/mlx5-stub/{Kbuild,mlx5_stub.c} "$B/mlx5-stub/"
cp "$HERE/dctwin-gpu.service" "$HERE/dctwin-ib.service" "$HERE/dctwin-ib" "$HERE/60-rdma-persistent-naming.rules" "$HERE/initramfs-hook-dctwin-mlx5" "$HERE/install.sh" "$B/"
rev=$(cd "$REPO" && git rev-parse --short HEAD 2>/dev/null || echo unknown)
cat >"$B/PROVENANCE" <<P
dc-twin GPU layer (D93), staged $(date -u +%FT%TZ) from dc-twin $rev for $ARCH
Mokka: $MOKKA_IMAGE (k8s-test-infra $MOKKA_COMMIT); profiles: ${!SHA[*]} at that commit
nvidia-smi: NVIDIA's, from Mokka's image; dcgmi: dctwin-gpu's stand-in (impersonated); nvidia.ko: the twin's stand-in driver
mlx5_core.ko: the twin's stand-in HCA driver (D106); dctwin-ib describes its ports from fw_cfg
P
tar -C "$B" -czf "$OUT/dctwin-gpu-overlay-$ARCH.tar.gz" .
echo "stage.sh: $OUT/dctwin-gpu-overlay-$ARCH.tar.gz"
