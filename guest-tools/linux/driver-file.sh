#!/bin/sh
# SPDX-License-Identifier: MIT
# Services one file of the installed NVIDIA guest driver (the Linux twin of windows/driver-file.ps1).
#   driver-file.sh replace <installed-path> <source-file>
#   driver-file.sh revert  <installed-path>
#   driver-file.sh saved       prints the installed path of every saved original of the installed driver version
#   driver-file.sh status
#   driver-file.sh version     prints the installed NVIDIA driver version (driver-files.sh uses it): the version in the
#                              name of the 64-bit libcuda the loader finds (libcuda.so.1 -> libcuda.so.<version>), so
#                              it is known also when the nvidia module does not load (a new kernel without DKMS); else
#                              /sys/module/nvidia/version, else nvidia-smi
# The original is saved once under /var/lib/geforce-sriov/driver-file/<driver version>/<installed path>, with
# <installed path>.sha256 beside it, and a later replace never overwrites it. The installed path is absolute, so two
# files of one name in different folders (the 64-bit and the 32-bit libcuda) each have their own saved original.
# Exit codes: 0 done, 1 failed (the file is the original again, or the message says that putting it back failed), 2 usage or missing input.
# GS_DRIVER_VERSION and GS_STATE_DIR override the driver version and the storage folder, GS_SYSMOD /sys/module (tests).
set -u
PATH=$PATH:/usr/sbin:/sbin   # ldconfig is in /sbin, also when root's PATH lacks it (Debian's su)

die() { echo "driver-file: $1" >&2; exit "${2:-1}"; }
usage() { die "usage: $0 replace <installed-path> <source-file> | revert <installed-path> | saved | status | version" 2; }

state=${GS_STATE_DIR:-/var/lib/geforce-sriov/driver-file}

sha() { sha256sum -- "$1" | cut -d' ' -f1; }

driver_version() {   # GS_DRIVER_VERSION set and empty stands for no installed driver
	if [ "${GS_DRIVER_VERSION+set}" ]; then
		v=$GS_DRIVER_VERSION
	else
		v=$(ldconfig -p 2>/dev/null | awk '$1 == "libcuda.so.1" && /x86-64/ { sub(/^.*=>[ \t]*/, ""); print; exit }')
		[ -n "$v" ] && v=$(readlink -f -- "$v") && v=${v##*/libcuda.so.}
		case $v in [0-9]*.[0-9]*) case $v in *[!0-9.]*) v= ;; esac ;; *) v= ;; esac
		[ -z "$v" ] && [ -r "${GS_SYSMOD:-/sys/module}/nvidia/version" ] && v=$(tr -d '[:space:]' <"${GS_SYSMOD:-/sys/module}/nvidia/version")
		if [ -z "$v" ] && command -v nvidia-smi >/dev/null 2>&1; then
			v=$(nvidia-smi --query-gpu=driver_version --format=csv,noheader 2>/dev/null | sed -n '1{s/[[:space:]]//g;p;}')
		fi
	fi
	[ -n "$v" ] || die "cannot read the NVIDIA driver version (libcuda.so.1, /sys/module/nvidia/version, nvidia-smi)" 2
	printf '%s\n' "$v"
}

# put <source> <destination>: copy to a temp name beside the destination, then rename over it.
# Mode and owner of an existing destination are kept.
put() {
	dir=$(dirname -- "$2")
	base=$(basename -- "$2")
	tmp=$(mktemp -- "$dir/.$base.gs-new.XXXXXX" 2>/dev/null) || tmp="$dir/.$base.gs-new.$$"
	cp -- "$1" "$tmp" || { rm -f -- "$tmp"; return 1; }
	if [ -e "$2" ]; then
		chmod --reference="$2" -- "$tmp" 2>/dev/null || true
		chown --reference="$2" -- "$tmp" 2>/dev/null || true
	fi
	mv -f -- "$tmp" "$2" || { rm -f -- "$tmp"; return 1; }
}

# put_verified <source> <destination> <expected sha>
put_verified() {
	put "$1" "$2" || return 1
	[ "$(sha "$2")" = "$3" ]
}

cmd_replace() {
	[ $# -eq 2 ] || usage
	installed=$1 source=$2
	case $installed in /*) ;; *) die "not an absolute path: $installed" 2 ;; esac
	[ -f "$installed" ] || die "not a file: $installed" 2
	[ -f "$source" ] || die "not a file: $source" 2
	saved=$state/$(driver_version)$installed || exit $?
	want=$(sha "$source")
	# before the save: a file that already is the source is never kept as the original
	[ "$(sha "$installed")" = "$want" ] && { echo "$installed already has sha256=$want"; return 0; }
	mkdir -p -- "$(dirname -- "$saved")" || die "cannot create $(dirname -- "$saved")"
	if [ ! -e "$saved" ]; then   # the hash first, the copy last: a saved original without its .sha256 never exists
		sha "$installed" >"$saved.sha256" && cp -p -- "$installed" "$saved.part" && mv -f -- "$saved.part" "$saved" ||
			die "cannot save the original to $saved"
	fi
	orig=$(cut -d' ' -f1 <"$saved.sha256" 2>/dev/null)
	[ -n "$orig" ] && [ "$(sha "$saved")" = "$orig" ] ||
		die "the saved original $saved is damaged (hash differs); nothing was changed"
	if ! put_verified "$source" "$installed" "$want"; then
		# A write the system refused (a file made immutable, a read-only folder) left the file as it was: nothing to put back.
		[ "$(sha "$installed" 2>/dev/null)" = "$orig" ] &&
			die "replacing $installed with $source failed; the file was not changed and still is the original"
		put_verified "$saved" "$installed" "$orig" ||
			die "replacing $installed with $source failed, and putting back its original from $saved failed too; run: sh $0 revert $installed"
		die "replacing $installed with $source failed; its original was put back"
	fi
	echo "replaced $installed sha256=$want"
}

cmd_revert() {
	[ $# -eq 1 ] || usage
	installed=$1
	saved=$state/$(driver_version)$installed || exit $?
	[ -f "$saved" ] && [ -f "$saved.sha256" ] || die "no saved original of $installed for this driver version" 2
	orig=$(cut -d' ' -f1 <"$saved.sha256")
	[ "$(sha "$saved")" = "$orig" ] || die "the saved original $saved is damaged (hash differs)"
	put_verified "$saved" "$installed" "$orig" || die "restored $installed does not match the saved original"
	echo "reverted $installed sha256=$orig"
}

# each_saved: "<driver version><installed path>" of every saved original, sorted.
each_saved() {
	[ -d "$state" ] || return 0
	(cd -- "$state" && find . -type f -name '*.sha256') | sed 's|^\./||; s|\.sha256$||' | sort
}

cmd_saved() {
	[ $# -eq 0 ] || usage
	ver=$(driver_version) || exit $?
	each_saved | while IFS= read -r rel; do
		[ "${rel%%/*}" = "$ver" ] && printf '/%s\n' "${rel#*/}"
	done
	return 0
}

cmd_status() {
	[ $# -eq 0 ] || usage
	each_saved | while IFS= read -r rel; do
		ver=${rel%%/*}
		path=/${rel#*/}
		orig=$(cut -d' ' -f1 <"$state/$rel.sha256" 2>/dev/null)
		if [ -f "$path" ]; then
			cur=$(sha "$path")
			if [ "$cur" = "$orig" ]; then st=original; else st=replaced; fi
		else
			cur=-
			st=missing
		fi
		echo "$ver $path $st original=$orig current=$cur"
	done
}

[ $# -ge 1 ] || usage
op=$1
shift
case $op in
replace) cmd_replace "$@" ;;
revert) cmd_revert "$@" ;;
saved) cmd_saved "$@" ;;
status) cmd_status "$@" ;;
version) [ $# -eq 0 ] || usage; driver_version ;;
*) usage ;;
esac
