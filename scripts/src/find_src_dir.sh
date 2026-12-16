#!/bin/bash
# Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
#
# Locate the DOCA 3.6+ driver source directory among the top-level entries of an extracted
# source archive and print its path.
#
# The directory is recognised by its content, not by its name, because the published
# archives have used several names (MLNX_OFED_SRC-<doca>-<build>, DOCA_KERNEL_SRC-<version>,
# DOCA_BASE_SRC-<doca>-<build>). A candidate is a top-level directory that
#   - holds source packages: SRPMS/ or *.src.rpm (rpm), SOURCES/ or *.orig.tar.* (deb), and
#   - does not ship install.pl. A directory that does is a pre-3.6 MLNX_OFED source tree,
#     which needs no staging.
#
# Prints nothing and exits 0 when there is no candidate. Exits 1 when several match.
#
# Usage: find_src_dir.sh <root-dir> <rpm|deb>

set -euo pipefail

if [ "$#" -ne 2 ]; then
    echo "usage: $(basename "$0") <root-dir> <rpm|deb>" >&2
    exit 1
fi

ROOT_DIR="$1"
FLAVOR="$2"

case "${FLAVOR}" in
    rpm) SOURCES_SUBDIR="SRPMS"; FLAT_GLOB="*.src.rpm" ;;
    deb) SOURCES_SUBDIR="SOURCES"; FLAT_GLOB="*.orig.tar.*" ;;
    *)
        echo "error: flavor must be 'rpm' or 'deb', got '${FLAVOR}'" >&2
        exit 1
        ;;
esac

if [ ! -d "${ROOT_DIR}" ]; then
    echo "error: directory '${ROOT_DIR}' does not exist" >&2
    exit 1
fi

shopt -s nullglob
candidates=()
for dir in "${ROOT_DIR}"/*/; do
    dir="${dir%/}"
    [ -e "${dir}/install.pl" ] && continue
    flat=("${dir}"/${FLAT_GLOB})
    if [ -d "${dir}/${SOURCES_SUBDIR}" ] || [ "${#flat[@]}" -gt 0 ]; then
        candidates+=("${dir}")
    fi
done
shopt -u nullglob

if [ "${#candidates[@]}" -gt 1 ]; then
    echo "error: found several driver source directories in '${ROOT_DIR}': ${candidates[*]}" >&2
    exit 1
fi

if [ "${#candidates[@]}" -eq 1 ]; then
    printf '%s\n' "${candidates[0]}"
fi
