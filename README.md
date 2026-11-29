[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](http://www.apache.org/licenses/LICENSE-2.0)
[![Coverage Status](https://coveralls.io/repos/github/Mellanox/doca-driver-build/badge.svg)](https://coveralls.io/github/Mellanox/doca-driver-build)
[![Go Report Card](https://goreportcard.com/badge/github.com/Mellanox/doca-driver-build/entrypoint)](https://goreportcard.com/report/github.com/Mellanox/doca-driver-build/entrypoint)

# Precompiled Container Build Instructions for NVIDIA NIC Drivers

This document provides instructions on how to build container with NVIDIA NIC drivers, precompiled for **specific kernel version**.

Doca-driver container is designed to build and install NVIDIA NIC drivers as part of [NVIDIA Network Operator](https://github.com/Mellanox/network-operator?tab=readme-ov-file#nvidia-network-operator) solution.

> **Supported DOCA versions:** DOCA 3.6 and later. The sources are the `DOCA_BASE_SRC-*` archives, and the Dockerfiles refuse an earlier `D_DOCA_VERSION` with an explicit error. To build DOCA 3.5 or earlier, use the corresponding release branch.


## Prerequisites

Before you begin, ensure that you have the following prerequisites:

**Common**:
1. Docker (Ubuntu) / Podman (RH) installed on your build system.
2. Web access to NVIDIA NIC drivers sources[^1].


**RHEL**:
1. Active subscription and login credentials for `registry.redhat.io`[^2].

**RHCOS**:
1. `oc` CLI tool [^3].
2. OpenShift pull secret [^4].

**SLES**:
1. Active subscription.

**Rocky**:
1. No subscription required. Kernel headers and build tools come from the public Rocky repositories (`dl.rockylinux.org`), and base images come from `quay.io/rockylinux/rockylinux`.

## Dockerfile Overview

To build the precompiled container, the Dockerfile is constructed in a multistage fashion.  
This approach is used to optimize the resulting container image size and reduce the number of dependencies included in the final image.  

The Dockerfile consists of the following stages:

1. **Base Image Update**: The base image is updated and common requirements are installed. This stage sets up the basic environment for the subsequent stages.

2. **Download Driver Sources**: This stage downloads the Mellanox OFED driver sources to the specified path. It prepares the necessary files for the driver build process.

3. **Build Driver**: The driver is built using the downloaded sources and installed on the container. This stage ensures that the driver is compiled and configured correctly for the target system.

4. **Install precompiled driver**: Finally, the precompiled driver is installed on clean container. This stage sets up the environment to run the NVIDIA NIC drivers on the target system.

>[!IMPORTANT]
>For proper Network Operator functionality container tag name must be in following pattern:
>**doca<doca_version>-<driver_ver>-<container_ver>-<kernel_ver-os-arch>**
>For example: doca2.9.1-24.10-1.1.4.0-0-5.15.0-25-generic-ubuntu22.04-amd64

## Common _mandatory_ build parameters
Before building the container, you need to provide following parameters as `build-arg` for container build:
1. `D_OS`: The Linux distribution (e.g., ubuntu22.04 / rhel9.2 / rocky9.8)
2. `D_ARCH`: Compiled Architecture
3. `D_BASE_IMAGE`: Base container image (e.g., ubuntu:22.04)
4. `D_KERNEL_VER`: The target kernel version (e.g., 5.15.0-25-generic / 5.14.0-284.32.1.el9_2.x86_64)
5. `D_DOCA_VERSION`: The NVIDIA DOCA version (e.g., 2.9.1)
6. `D_OFED_VERSION`: NVIDIA NIC drivers version (e.g., 24.10-1.1.4.0)

>[!IMPORTANT]
> NVIDIA NIC driver sources are bundled as part of NVIDIA DOCA package. Both the DOCA package version and its corresponding NIC driver (MLNX_OFED)
> version need to be specified to fetch the correct driver sources when building the driver container. check [^5] for more information.

>[!NOTE]
> DOCA 3.6 deprecated `install.pl`. The driver is built with NVIDIA's `doca-kernel-support`
> tool (package `doca-extra`), which the Dockerfiles install from the DOCA repository and
> the entrypoint runs at run time. The tool takes the driver sources as an archive of source
> packages (`SRPMS/` for RPM distributions, `SOURCES/` for Debian), not as an installer tree.
> The sources are published at `https://linux.mellanox.com/public/repo/doca/<doca>/SOURCES/mlnx_ofed/`.
> RPM archives (RHEL, Rocky and SLES) are named `MLNX_OFED_SRC-<doca>-<build>.tgz`, for example
> `MLNX_OFED_SRC-3.6.1-014000.tgz`. Debian archives (Ubuntu) insert `debian-`:
> `MLNX_OFED_SRC-debian-<doca>-<build>.tgz`, for example
> `MLNX_OFED_SRC-debian-3.6.1-014000.tgz`.
> Each archive holds a single top-level directory (`MLNX_OFED_SRC-<doca>-<build>/`) with
> `SRPMS/` (RPM) or `SOURCES/` (Debian) and no `install.pl`.
> The Dockerfiles build that name from `D_DOCA_VERSION` and the numeric build suffix of
> `D_OFED_VERSION` (`26.10-014000` selects build `014000`). Pass `D_OFED_URL_PATH` only
> for a local archive or a different URL. The source directory is found by its content, not
> its name, so `MLNX_OFED_SRC-*`, `DOCA_KERNEL_SRC-*` and the earlier `DOCA_BASE_SRC-*` layouts
> (flat, or with `SRPMS/` / `SOURCES/`) are all accepted. If the public name is not found, the
> earlier `DOCA_BASE_SRC-<doca>-<build>.tar.gz` name is tried.
> See [docs/doca-kernel-support.md](docs/doca-kernel-support.md) for how the build works and how to run it by hand.
> DOCA 3.5 and earlier (`install.pl` and the `MLNX_OFED_SRC-*` archives that bundle it) are no
> longer supported on this branch; use the corresponding release branch.

>[!IMPORTANT]
> Check desired NVIDIA NIC drivers sources[^1] availability for designated container OS, only versions available on download page can be utilized  

## RHEL _specific_ build parameters
1. `D_BASE_IMAGE`: DriverToolKit container image
>[!IMPORTANT]
>DTK (DriverToolKit) is tightly coupled with specific kernel versions, verify match between kernel version to compile drivers for, versus DTK image.

2. `D_FINAL_BASE_IMAGE`: Final container image, to install compiled driver

## RHCOS _specific_ build parameters
1. `D_BASE_IMAGE`: DriverToolKit container image
>[!IMPORTANT]
>DTK (DriverToolKit) is tightly coupled with specific kernel version for an OpenShift release.

In order to get the specific DTK container image for a specific OpenShift release, run:
```bash
oc adm release info <OCP_VERSION> --image-for=driver-toolkit
```

For example, for OpenShift 4.16.0:
```bash
# oc adm release info 4.16.0 --image-for=driver-toolkit
quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:dde3cd6a75d865a476aa7e1cab6fa8d97742401e87e0d514f3042c3a881e301f
```

Then pull the DTK image locally using your pull-secret:
```bash
podman pull --authfile=/path/to/pull-secret.txt docker://quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:dde3cd6a75d865a476aa7e1cab6fa8d97742401e87e0d514f3042c3a881e301f
```

2. `D_FINAL_BASE_IMAGE`: Final container image, to install compiled driver

## Rocky _specific_ build parameters
Rocky builds use `Rocky_Dockerfile` and do not need a DriverToolKit image or an RHSM entitlement. `kernel-devel` for `D_KERNEL_VER` is installed from the Rocky repositories.

1. `D_OS`: Must be `rocky<major>.<minor>`, e.g. `rocky9.8`. The base stage pins the Rocky repositories to this minor, falling back to `/vault/` if the minor is no longer current.
2. `D_BASE_IMAGE`: Rocky base image with the same minor as `D_OS`, e.g. `quay.io/rockylinux/rockylinux:9.8`. Rocky's `mirrorlist` always tracks the latest minor, so the Dockerfile re-pins the repositories to `D_OS`.
3. `D_FINAL_BASE_IMAGE`: Final container image, to install compiled driver. Use the same minor as `D_OS`.

>[!NOTE]
>On macOS (Apple Silicon) build for x86_64 with `--platform linux/amd64`. The build runs under emulation and is slower.

## Examples

**RHEL example**:
```bash
# podman build \  
    --build-arg D_OS=rhel9.2 \  
    --build-arg D_ARCH=x86_64 \  
    --build-arg D_KERNEL_VER=5.14.0-284.32.1.el9_2.x86_64 \ 
    --build-arg D_DOCA_VERSION=2.9.1 \ 
    --build-arg D_OFED_VERSION=24.10-1.1.4.0 \ 
    --build-arg D_BASE_IMAGE="registry.redhat.io/openshift4/driver-toolkit-rhel9:v4.13.0-202309112001.p0.gd719bdc.assembly.stream" \  
    --build-arg D_FINAL_BASE_IMAGE=registry.access.redhat.com/ubi9/ubi:latest \  
    --tag doca2.9.1-24.10-1.1.4.0-0-5.14.0-284.32.1.el9_2-rhel9.2-amd64 \
    -f RHEL_Dockerfile \  
    --target precompiled .
```

**RHCOS example**:
```bash
# podman build \
    --build-arg D_OS=rhcos4.16 \ 
    --build-arg D_ARCH=x86_64 \ 
    --build-arg D_KERNEL_VER=5.14.0-427.22.1.el9_4.x86_64 \ 
    --build-arg D_DOCA_VERSION=2.9.1 \ 
    --build-arg D_OFED_VERSION=24.10-1.1.4.0 \ 
    --build-arg D_BASE_IMAGE="quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:dde3cd6a75d865a476aa7e1cab6fa8d97742401e87e0d514f3042c3a881e301f" \ 
    --build-arg D_FINAL_BASE_IMAGE=registry.access.redhat.com/ubi9/ubi:9.4 \ 
    --tag doca2.9.1-24.10-1.1.4.0-0-5.14.0-427.22.1.el9_4.x86_64-rhcos4.16-amd64 \
    -f RHEL_Dockerfile \ 
    --target precompiled .
```

**Ubuntu example**:
```bash
# docker build \  
    --build-arg D_OS=ubuntu22.04 \  
    --build-arg D_ARCH=x86_64 \  
    --build-arg D_BASE_IMAGE=ubuntu:22.04 \  
    --build-arg D_KERNEL_VER=5.15.0-25-generic \  
    --build-arg D_DOCA_VERSION=2.9.1 \ 
    --build-arg D_OFED_VERSION=24.10-1.1.4.0 \ 
    --tag doca2.9.1-24.10-1.1.4.0-0-5.15.0-25-generic-ubuntu22.04-amd64 \
    -f Ubuntu_Dockerfile \  
    --target precompiled .
```

**Ubuntu example (DOCA 3.6.1)**:
```bash
# docker build \
    --build-arg D_OS=ubuntu24.04 \
    --build-arg D_ARCH=x86_64 \
    --build-arg D_BASE_IMAGE=ubuntu:24.04 \
    --build-arg D_KERNEL_VER=6.8.0-147-generic \
    --build-arg D_DOCA_VERSION=3.6.1 \
    --build-arg D_OFED_VERSION=26.10-014000 \
    --tag doca3.6.1-26.10-014000-0-6.8.0-147-generic-ubuntu24.04-amd64 \
    -f Ubuntu_Dockerfile \
    --target precompiled .
```

**SLES example**:
```bash
# docker build \
    --build-arg D_OS=sles15.5 \ 
    --build-arg D_ARCH=x86_64 \ 
    --build-arg D_BASE_IMAGE=registry.suse.com/suse/sle15:15.5 \ 
    --build-arg D_KERNEL_VER=5.14.21-150500.55.83-default \ 
    --build-arg D_DOCA_VERSION=2.9.1 \ 
    --build-arg D_OFED_VERSION=24.10-1.1.4.0 \ 
    --tag doca2.9.1-24.10-1.1.4.0-0-5.14.21-150500.55.83-default-sles15.5-amd64 \
    -f SLES_Dockerfile \ 
    --target precompiled .
```

**Rocky example** (DOCA 3.6.0, x86_64, built on macOS):
```bash
# docker build \
    --platform linux/amd64 \
    --build-arg D_OS=rocky9.8 \
    --build-arg D_ARCH=x86_64 \
    --build-arg D_BASE_IMAGE=rockylinux/rockylinux:9.8-ubi \
    --build-arg D_FINAL_BASE_IMAGE=rockylinux/rockylinux:9.8-ubi \
    --build-arg D_KERNEL_VER=5.14.0-687.64.1.el9_8.x86_64 \
    --build-arg D_DOCA_VERSION=3.6.0 \
    --build-arg D_OFED_VERSION=26.10-069000 \
    --build-arg D_OFED_URL_PATH=DOCA_BASE_SRC-3.6.0-069000.tar.gz \
    --tag doca3.6.0-26.10-069000-0-5.14.0-687.64.1.el9_8.x86_64-rocky9.8-amd64 \
    -f Rocky_Dockerfile \
    --target precompiled .
```
>[!NOTE]
>`D_OFED_URL_PATH` is a path relative to the build context, so the `DOCA_BASE_SRC-*` archive must be in the repository root. `D_KERNEL_VER` must match the kernel of the host the container runs on.

## Runtime Environment Variables

The following environment variables can be set at container runtime to control driver loading behavior:

| Variable | Default | Description |
|----------|---------|-------------|
| `OFED_BLACKLIST_MODULES` | `mlx5_core:mlx5_ib:ib_umad:ib_uverbs:ib_ipoib:rdma_cm:rdma_ucm:ib_core:ib_cm` | Colon-separated list of OFED kernel modules to blacklist on the host. |
| `MLX5_AUXILIARY_MODULES` | `mlx5_vdpa mlx5_fwctl mlx5_dpll` | Space-separated list of mlx5 auxiliary modules to temporarily blacklist and unload before driver restart, then explicitly reload after the new driver stack is active. Set to an empty string to disable this handling. |
| `UNLOAD_THIRD_PARTY_RDMA_MODULES` | `false` | When `true`, all known third-party RDMA kernel modules (from rdma-core: qedr, efa, siw, etc.) are blacklisted and unloaded before OFED driver reload. The module list is hardcoded. |
| `UNLOAD_STORAGE_MODULES` | `false` | When `true`, storage modules (ib_isert, nvme_rdma, etc.) are unloaded during driver restart. |
| `ENABLE_NFSRDMA` | `false` | When `true`, builds and loads NFS-RDMA kernel modules (rpcrdma, nvme_rdma) and copies NFS userspace tools (mount.nfs) to the host if not already present. |
| `RESTORE_DRIVER_ON_POD_TERMINATION` | `false` | When `true`, restores the inbox driver on container teardown. |

### Runtime package installation (RHEL / Rocky)

On RHEL-family hosts the container installs the kernel and its dependencies with `dnf` at startup, using the repositories mounted from the host (`/etc/yum.repos.d`). The kernel and dependency package installs use `--setopt=skip_if_unavailable=True` (repository metadata refresh and the GCC install do not), so a third-party repository on the host that cannot be reached for the target release (for example, `docker-ce-stable` returning 404 for `--releasever=9.8`) is skipped instead of aborting the install. Packages are still resolved from the enabled repositories that do respond. This change requires rebuilding the image.

If you prefer not to rely on this, disable the unreachable repository on the host before starting the container:
```bash
sudo dnf config-manager --set-disabled docker-ce-stable
```

>[!IMPORTANT]
>Dockerfiles contain default build parameters, which may fail build proccess on your system if not overridden.

>[!NOTE]
>The container is driven solely by the Go entrypoint binary (`/root/entrypoint`). The legacy bash `entrypoint.sh`, the `loader.sh` selector and the `USE_NEW_ENTRYPOINT` variable were removed; setting `USE_NEW_ENTRYPOINT` has no effect.

[^1]: Latest NIC drivers published at [NIC drivers download center](https://network.nvidia.com/products/infiniband-drivers/linux/mlnx_ofed/).
  Pre-3.6 example:
  `https://linux.mellanox.com/public/repo/doca/3.2.0/SOURCES/mlnx_ofed/MLNX_OFED_SRC-debian-25.10-1.2.8.0.tgz`
  DOCA 3.6 publishes under `https://linux.mellanox.com/public/repo/doca/3.6.0/SOURCES/mlnx_ofed/`:
  `MLNX_OFED_SRC-3.6.0-070000.tgz` (RHEL and SLES) and
  `MLNX_OFED_SRC-debian-3.6.0-070000.tgz` (Ubuntu); DOCA 3.6.1 publishes build `014000`.
  The build number is the numeric suffix of `D_OFED_VERSION`.
  Override `D_OFED_BASE_URL` if the publishing path for your DOCA release differs from the default.
  Override `D_OFED_URL_PATH` for a local archive or a different URL.

[^2]: To build RHEL based container from official repository, you need to log in to `registry.redhat.io`, run the following command:  
`podman login registry.redhat.io --username=${RH_USERNAME} --password=${RH_PASSWORD}`  
<sub> Replace RH_USERNAME and RH_PASSWORD with your Red Hat account username and password. </sub>

[^3]: Download 'oc' CLI tool from [here](https://docs.openshift.com/container-platform/latest/cli_reference/openshift_cli/getting-started-cli.html)

[^4]: Download your OpenShift pull secret from [here](https://console.redhat.com/openshift/install/pull-secret)

[^5]: For a given DOCA package version (e.g `3.2.0`) you can find the corresponding MLNX_OFED version at the link:
    `https://linux.mellanox.com/public/repo/doca/3.2.0/SOURCES/mlnx_ofed/` which is `25.10-1.2.8.0`
