#!/usr/bin/env bash
# Installs Nix in a disposable x86-64 machine where everything runs as root, such as
# the VM of a check: no daemon, no build users and no shell profile.
set -euo pipefail

version=2.36.1
sha256=f2e2db957cdd61d1553e1080e984044413cf46c714ce06ba2e2cc9b84297e678

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# The path is the one in https://releases.nixos.org/nix/nix-VERSION/install.
curl -fsSL --retry 3 -o "$work/nix.tar.xz" \
  "https://releases.nixos.org/nix/nix-$version/nix-$version-x86_64-linux.tar.xz"
echo "$sha256  $work/nix.tar.xz" | sha256sum -c - >&2
tar -xJf "$work/nix.tar.xz" -C "$work" --strip-components=1

mkdir -p /nix/store /nix/var/nix /etc/nix
cp -a "$work"/store/* /nix/store/
nix=$(echo /nix/store/*-nix-"$version"/bin)
"$nix/nix-store" --load-db <"$work/.reginfo"
ln -sf "$nix"/* /usr/local/bin/

# The test VMs ask for kvm, but QEMU emulates the processor where there is none.
cat >/etc/nix/nix.conf <<CONF
build-users-group =
experimental-features = nix-command flakes
extra-system-features = kvm nixos-test
CONF
