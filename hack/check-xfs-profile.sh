#!/bin/sh
# Formats a file with the base image's own mkfs.xfs, the way the driver formats a volume, and fails when the result has
# an XFS feature Linux 5.15 does not know: a node with an older kernel than the feature cannot mount such a volume.
# The base takes the newest xfsprogs at every build, so its defaults change without a change here (ankra-6utn1y).
#
#   $1  a base image archive for this machine's architecture (apko build --arch host)
set -eu

archive="${1:?usage: check-xfs-profile.sh <base image archive>}"
known="V5 NLINK DIRV2 ATTR ATTR2 ALIGN DALIGN LOGV2 EXTFLG MOREBITS LAZYSBCOUNT PROJID32BIT CRC FTYPE FINOBT \
SPARSE_INODES REFLINK INOBTCNT BIGTIME"
profile="$(sed -n 's/^const xfsFormatProfile = "\(.*\)"$/\1/p' "$(dirname "$0")/../internal/driver/host.go")"
if [ -z "${profile}" ]; then
	echo "check-xfs-profile.sh: internal/driver/host.go has no xfsFormatProfile" >&2
	exit 1
fi

check_directory="$(mktemp -d)"
trap 'rm -rf "${check_directory}"' EXIT
root="${check_directory}/root"
mkdir -p "${check_directory}/archive" "${root}"
tar -xf "${archive}" -C "${check_directory}/archive"
for layer in "${check_directory}"/archive/*.tar.gz; do
	# Without dev/: an unprivileged step may not make device files.
	tar --no-same-owner --exclude='dev/*' -xzf "${layer}" -C "${root}"
done

# The image's tools need its own C library, and nothing here may run a container.
loader="$(find "${root}/usr/lib" -name 'ld-linux-*.so.*' | head -n 1)"
image_tool() {
	tool="$1"
	shift
	"${loader}" --library-path "${root}/usr/lib" "${root}/usr/bin/${tool}" "$@"
}

disk="${check_directory}/disk"
image_tool mkfs.xfs -q -c "options=${root}${profile}" -d "file=1,name=${disk},size=1g"
features="$(image_tool xfs_db -f -r -c version "${disk}" | sed 's/^.*= //' | tr ',' ' ')"
if [ -z "${features}" ]; then
	echo "check-xfs-profile.sh: xfs_db reported no features" >&2
	exit 1
fi
unknown=""
for feature in ${features}; do
	case " ${known} " in
	*" ${feature} "*) ;;
	*) unknown="${unknown} ${feature}" ;;
	esac
done
if [ -n "${unknown}" ]; then
	echo "check-xfs-profile.sh: ${profile} formats with features Linux 5.15 does not know:${unknown}" >&2
	exit 1
fi
echo "xfs: $(image_tool mkfs.xfs -V) formats with ${features}"
