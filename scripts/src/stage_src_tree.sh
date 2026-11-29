#!/bin/bash
# Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
#
# Move a DOCA 3.6+ driver source directory to the path the driver build reads
# (NVIDIA_NIC_DRIVER_PATH) and normalise it to hold SRPMS/ (RPM) or SOURCES/ (Debian).
# That is the layout doca-kernel-support is given: the entrypoint archives this directory
# for the tool at run time.
#
# Two source layouts are accepted:
#   nested  <dir>/SRPMS/*.src.rpm or <dir>/SOURCES/*.orig.tar.*   (published MLNX_OFED_SRC-<doca>-<build>)
#   flat    <dir>/*.src.rpm or <dir>/*.orig.tar.*                 (earlier DOCA_BASE_SRC-<doca>-<build>)
#
# Usage: stage_src_tree.sh <src-dir> <target-dir> <rpm|deb>

set -euo pipefail

if [ "$#" -ne 3 ]; then
    echo "usage: $(basename "$0") <src-dir> <target-dir> <rpm|deb>" >&2
    exit 1
fi

SRC_DIR="$1"
TARGET_DIR="$2"
FLAVOR="$3"

case "${FLAVOR}" in
    rpm)
        SOURCES_SUBDIR="SRPMS"
        SOURCES_GLOB="*.src.rpm"
        # Sanity anchor: without the kernel sources there is nothing to build
        KERNEL_PKG_GLOB="mlnx-ofa_kernel-*.src.rpm"
        ;;
    deb)
        SOURCES_SUBDIR="SOURCES"
        SOURCES_GLOB="*.orig.tar.*"
        KERNEL_PKG_GLOB="mlnx-ofed-kernel_*.orig.tar.*"
        ;;
    *)
        echo "error: flavor must be 'rpm' or 'deb', got '${FLAVOR}'" >&2
        exit 1
        ;;
esac

if [ ! -d "${SRC_DIR}" ]; then
    echo "error: source directory '${SRC_DIR}' does not exist" >&2
    exit 1
fi

same_dir=false
if [ "$(readlink -f "${SRC_DIR}")" = "$(readlink -f "${TARGET_DIR}")" ]; then
    same_dir=true
fi

echo "Staging ${FLAVOR} source tree: ${SRC_DIR} -> ${TARGET_DIR}"

shopt -s nullglob
flat_sources=("${SRC_DIR}"/${SOURCES_GLOB})
shopt -u nullglob

if [ -d "${SRC_DIR}/${SOURCES_SUBDIR}" ]; then
    # Nested layout: the packages already sit in the sub-directory the build reads
    echo "Detected nested layout (${SOURCES_SUBDIR}/)"
    if [ "${same_dir}" = false ]; then
        mkdir -p "${TARGET_DIR}"
        shopt -s dotglob nullglob
        mv "${SRC_DIR}"/* "${TARGET_DIR}/"
        shopt -u dotglob nullglob
    fi
elif [ "${#flat_sources[@]}" -gt 0 ]; then
    echo "Detected flat layout"
    mkdir -p "${TARGET_DIR}/${SOURCES_SUBDIR}"
    mv "${flat_sources[@]}" "${TARGET_DIR}/${SOURCES_SUBDIR}/"
else
    echo "error: no ${SOURCES_SUBDIR}/ directory and no ${SOURCES_GLOB} found in '${SRC_DIR}'" >&2
    exit 1
fi

shopt -s nullglob
sources=("${TARGET_DIR}/${SOURCES_SUBDIR}"/${SOURCES_GLOB})
kernel_pkg=("${TARGET_DIR}/${SOURCES_SUBDIR}"/${KERNEL_PKG_GLOB})
shopt -u nullglob

if [ "${#sources[@]}" -eq 0 ]; then
    echo "error: no ${SOURCES_GLOB} found in '${TARGET_DIR}/${SOURCES_SUBDIR}'" >&2
    exit 1
fi

if [ "${#kernel_pkg[@]}" -eq 0 ]; then
    echo "error: no ${KERNEL_PKG_GLOB} found in '${TARGET_DIR}/${SOURCES_SUBDIR}'" >&2
    exit 1
fi

echo "${#sources[@]} source package(s) in ${SOURCES_SUBDIR}/"

# Only remove the extracted archive directory once its contents have been claimed
if [ "${same_dir}" = false ]; then
    rmdir "${SRC_DIR}" 2>/dev/null || echo "note: '${SRC_DIR}' not empty, leaving in place"
fi

echo "Staged source tree at ${TARGET_DIR}:"
ls -la "${TARGET_DIR}"
