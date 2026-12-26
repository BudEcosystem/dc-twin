#!/bin/sh
# install.sh <bundle>: puts dc-twin's GPU layer (D93) into a Debian or Ubuntu tenant image, as
# root, on the image's own running system (a first boot under the twin, or an image-build VM).
# What a machine with this layer shows, on a twin `vm` host whose QEMU has the dctwin-gpu device
# (D92), is the model's GPUs; on any other machine, nothing (the unit's condition is the twin's
# fw_cfg file).
#
#   - Mokka (nvml-mock, NVIDIA k8s-test-infra v0.5.0): its node agent, nvml-mock-ctl, the mock
#     libnvidia-ml/libcuda and NVIDIA's nvidia-smi, from its released image (stage.sh). The node
#     agent runs as dctwin-gpu.service and stages the driver tree as the nvml-mock DaemonSet does
#     (compat/fleet-intelligence's recipe); its profile is rendered at every boot by dctwin-gpu
#     from what the twin hands the machine through fw_cfg, over Mokka's own profile of the
#     product.
#   - nvidia-smi and dcgmi in /usr/bin, where a driver and DCGM install them (an ordinary user's
#     PATH: M14 D61's finding): NVIDIA's nvidia-smi, and dctwin-gpu as the dcgmi stand-in.
#   - nvidia.ko: the stand-in driver (nvidia-stub/), built here for the running kernel and loaded
#     by its PCI alias when the twin's GPUs are present; nouveau is blacklisted, as a driver
#     install does. A kernel without headers in the archive, or Secure Boot refusing an unsigned
#     module, leaves it out: the script says so, and nvidia-smi still answers, but a tool that
#     needs the driver bound (NICo's scout) finds no GPU.
#   - mlx5_core.ko: the stand-in HCA driver (mlx5-stub/, D106), built likewise, under updates/
#     so it takes the distribution's place; it registers the twin's ConnectX functions as RDMA
#     devices mlx5_<n>, kept by that name (a NAME_KERNEL udev rule, as DOCA-OFED has), and
#     dctwin-ib.service writes each port's GUID, LID, SM LID and state from fw_cfg, so ibstat
#     reads the fabric's view. rdma-core's diagnostics (infiniband-diags) are installed with it.
#
# <bundle> is what stage.sh assembles: bin/dctwin-gpu, mokka/bin/{node-agent,nvml-mock-ctl,
# nvidia-smi}, mokka/lib/*.so.*, profiles/*.yaml, nvidia-stub/, mlx5-stub/, dctwin-gpu.service,
# dctwin-ib.service, dctwin-ib, 60-rdma-persistent-naming.rules, initramfs-hook-dctwin-mlx5,
# PROVENANCE.
set -eu
B=${1:?usage: install.sh <bundle>}
arch=$(dpkg --print-architecture 2>/dev/null || uname -m)
case "$arch" in amd64|x86_64) multi=x86_64-linux-gnu ;; arm64|aarch64) multi=aarch64-linux-gnu ;; *) echo "install.sh: $arch is not supported" >&2; exit 1 ;; esac

install -m 0755 "$B/mokka/bin/node-agent" "$B/mokka/bin/nvml-mock-ctl" "$B/mokka/bin/nvidia-smi" "$B/bin/dctwin-gpu" /usr/local/bin/
# the node agent stages /usr/local/lib/{libnvidia-ml,libcuda}.so.*.*.* (its image's path) into the tree
for f in "$B"/mokka/lib/libnvidia-ml.so.*.*.* "$B"/mokka/lib/libcuda.so.*.*.*; do
	case $f in *.h) ;; *) install -m 0644 "$f" /usr/local/lib/ ;; esac # the image's headers are not libraries
done
install -d /usr/local/share/dctwin-gpu/profiles /etc/nvml-mock
install -m 0644 "$B"/profiles/*.yaml /usr/local/share/dctwin-gpu/profiles/
ln -sfn /usr/local/bin/nvidia-smi /usr/bin/nvidia-smi
ln -sfn /usr/local/bin/dctwin-gpu /usr/bin/dcgmi
# every process loads the tree's library, whose config.yaml and overrides.yaml are the twin's
echo /var/lib/nvml-mock/driver/usr/lib64 >/etc/ld.so.conf.d/00-nvml-mock.conf
for l in libnvidia-ml.so.1 libcuda.so.1; do ln -sfn "/var/lib/nvml-mock/driver/usr/lib64/$l" "/usr/lib/$multi/$l"; done
install -m 0644 "$B/dctwin-gpu.service" /etc/systemd/system/dctwin-gpu.service
printf 'blacklist nouveau\noptions nouveau modeset=0\nblacklist nvidiafb\n' >/etc/modprobe.d/dctwin-gpu-blacklist-nouveau.conf
echo qemu_fw_cfg >/etc/modules-load.d/dctwin-gpu.conf

rel=$(uname -r)
apt_get() { # packages: installed when the archive has them; a refresh of the index first if need be
	DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "$@" >/dev/null 2>&1 ||
		{ apt-get update -qq >/dev/null 2>&1 && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "$@" >/dev/null 2>&1; }
}
# the kernel's reader of fw_cfg, where the twin hands the GPUs over: Ubuntu ships it in
# linux-modules-extra, which cloud images leave out
fwcfg="present"
if ! modinfo qemu_fw_cfg >/dev/null 2>&1 && [ ! -d /sys/firmware/qemu_fw_cfg ]; then
	apt_get "linux-modules-extra-$rel" || true
	modinfo qemu_fw_cfg >/dev/null 2>&1 || fwcfg="absent: no qemu_fw_cfg module for $rel (the layer stays idle)"
fi

# the stand-in driver, for the running kernel
kmod="absent"
[ -d "/lib/modules/$rel/build" ] || apt_get "linux-headers-$rel" || true
{ command -v make && command -v gcc; } >/dev/null 2>&1 || apt_get make gcc || true
if [ -d "/lib/modules/$rel/build" ]; then
	ver=$(sed -n 's/^ *driver_version: *"\{0,1\}\([0-9.]*\)"\{0,1\} *$/\1/p' "$B/profiles/h100.yaml" | head -1)
	b=$(mktemp -d)
	cp "$B/nvidia-stub/Kbuild" "$B/nvidia-stub/nvidia_stub.c" "$b/"
	if make -s -C "/lib/modules/$rel/build" M="$b" NV_STUB_VERSION="${ver:-0}" modules >"$b/build.log" 2>&1; then
		install -D -m 0644 "$b/nvidia.ko" "/lib/modules/$rel/updates/dctwin/nvidia.ko"
		depmod -a "$rel"
		kmod="built for $rel ($(sha256sum "/lib/modules/$rel/updates/dctwin/nvidia.ko" | cut -c1-16)…), version ${ver:-0}"
	else
		kmod="absent: the build failed: $(tail -3 "$b/build.log" | tr '\n' ' ')"
	fi
	rm -rf "$b"
else
	kmod="absent: no build tree for $rel"
fi
# the stand-in HCA driver and what describes its ports (D106); it needs the kernel's RDMA core,
# which Ubuntu ships in linux-modules-extra, as it does qemu_fw_cfg
modinfo ib_core >/dev/null 2>&1 || apt_get "linux-modules-extra-$rel" || true
hca="absent: no build tree for $rel"
if [ -d "/lib/modules/$rel/build" ]; then
	b=$(mktemp -d)
	cp "$B/mlx5-stub/Kbuild" "$B/mlx5-stub/mlx5_stub.c" "$b/"
	if make -s -C "/lib/modules/$rel/build" M="$b" modules >"$b/build.log" 2>&1; then
		install -D -m 0644 "$b/mlx5_core.ko" "/lib/modules/$rel/updates/dctwin/mlx5_core.ko"
		depmod -a "$rel"
		hca="built for $rel ($(sha256sum "/lib/modules/$rel/updates/dctwin/mlx5_core.ko" | cut -c1-16)…)"
		modinfo ib_core >/dev/null 2>&1 || hca="$hca, but $rel has no ib_core (linux-modules-extra-$rel): it cannot load"
	else
		hca="absent: the build failed: $(tail -3 "$b/build.log" | tr '\n' ' ')"
	fi
	rm -rf "$b"
fi
apt_get infiniband-diags rdma-core || true
install -m 0755 "$B/dctwin-ib" /usr/local/sbin/dctwin-ib
install -m 0644 "$B/dctwin-ib.service" /etc/systemd/system/dctwin-ib.service
install -m 0644 "$B/60-rdma-persistent-naming.rules" /etc/udev/rules.d/60-rdma-persistent-naming.rules
# the initramfs loads network drivers before the root's updates/ is there: it carries the stand-in
if [ -d /etc/initramfs-tools/hooks ] && [ -f "/lib/modules/$rel/updates/dctwin/mlx5_core.ko" ]; then
	install -m 0755 "$B/initramfs-hook-dctwin-mlx5" /etc/initramfs-tools/hooks/dctwin-mlx5
	update-initramfs -u -k "$rel" >/dev/null 2>&1 || hca="$hca; the initramfs was not rebuilt (the real driver may claim the functions at boot)"
fi
{ cat "$B/PROVENANCE"; echo "nvidia.ko: $kmod"; echo "mlx5_core.ko: $hca"; echo "qemu_fw_cfg: $fwcfg"; echo "installed: $(date -u +%FT%TZ) on $rel"; } >/etc/dctwin-gpu-overlay
systemctl daemon-reload
systemctl enable dctwin-gpu.service dctwin-ib.service >/dev/null 2>&1
echo "install.sh: dc-twin GPU layer installed; nvidia.ko $kmod; mlx5_core.ko $hca"
