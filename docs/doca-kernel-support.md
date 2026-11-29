# Building the driver with `doca-kernel-support`

From DOCA 3.6 the NIC driver is built with NVIDIA's `doca-kernel-support` tool (package
`doca-extra`) instead of the `install.pl` that used to ship in the `MLNX_OFED_SRC` archive.
This page describes what that means for the images in this repository and how to run the same
build by hand.

## What changed

| | Before (DOCA <= 3.5) | Now (DOCA >= 3.6) |
| --- | --- | --- |
| Builder | `install.pl` from the source archive | `doca-kernel-support` from the DOCA repository |
| Source archive | `MLNX_OFED_SRC-<ofed-version>.tgz`, bundles `install.pl` | `MLNX_OFED_SRC-[debian-]<doca>-<build>.tgz`, source packages only |
| Exclude a component | `--without-<component>` | leave its sources out of the archive (the tool has no such flag) |
| `mlnx-tools` | built by `install.pl` | not built by the tool; rebuilt from its source package afterwards |
| Kernel packages on RHEL, Rocky, SLES | non-KMP | KMP (`kmod-mlnx-ofa_kernel`, `mlnx-ofa_kernel-kmp-default`, ...) |

DOCA 3.5 and earlier are not supported by this version of the images or the entrypoint; build
them from the matching release branch.

## Source archive

The sources are published at
`https://linux.mellanox.com/public/repo/doca/<doca>/SOURCES/mlnx_ofed/`.

- RPM distributions: `MLNX_OFED_SRC-<doca>-<build>.tgz`, for example
  `MLNX_OFED_SRC-3.6.0-070000.tgz`.
- Debian/Ubuntu: `MLNX_OFED_SRC-debian-<doca>-<build>.tgz`.

Each archive has one top-level directory holding `SRPMS/` (RPM) or `SOURCES/` (Debian) and no
installer. The Dockerfiles build the name from `D_DOCA_VERSION` and the numeric build suffix of
`D_OFED_VERSION` (`26.10-070000` selects build `070000`), falling back to the earlier
`DOCA_BASE_SRC-*.tar.gz` name. Pass `D_OFED_URL_PATH` for a local archive or a different URL.

The source directory is found by its content, not its name, so `MLNX_OFED_SRC-*`,
`DOCA_KERNEL_SRC-*` and `DOCA_BASE_SRC-*` are all accepted, nested or flat
(`scripts/src/find_src_dir.sh`, `scripts/src/stage_src_tree.sh`).

`doca-kernel-support --tarfile` itself requires the archive's single top-level directory to be
named `DOCA_KERNEL_SRC-<version>`. The build renames the directory with `tar --transform`.

## How the images build

- **Precompiled images** (`driver-builder` stage of each Dockerfile): the Dockerfile runs the
  tool for `D_KERNEL_VER` and copies the resulting packages to `/driver-packages`.
- **Sources images** (`DRIVER_CONTAINER_MODE=sources`): the entrypoint
  (`buildDriverWithDocaKernelSupport` in `entrypoint/internal/driver/driver.go`) assembles the
  archive and runs the same command for the running kernel.
- **OpenShift**: only through the Driver Toolkit sidecar (`DTK_OCP_DRIVER_BUILD`). The driver
  container fails with an explicit error when OpenShift is selected without it.

How the kernel is named to the tool depends on the distribution:

| Distribution | Argument | Needs |
| --- | --- | --- |
| Ubuntu | `--kernel <ver>` | `linux-headers-<ver>` |
| SLES | `-k <ver>` | `kernel-default-devel` for that kernel |
| RHEL, Rocky | `-s /usr/src/kernels/<ver>` | `kernel-devel-<ver>` |

On RHEL the tool reads the distribution from `/etc/os-release`, so the entrypoint aligns that
file with the host's version for the duration of the build and restores it afterwards.

### SLES: where `kernel-syms` comes from

On SLES the tool installs `kernel-syms` pinned to the running kernel version, with `zypper`, at
build time. The package is only in the Development Tools Module. The container's SLE
repositories come from `container-suseconnect`, which reuses the host's registration and by
default enables only the Basesystem, Server Applications, Python 3 and Systems Management
modules plus the SLES product. `SLE_BCI` is always present but carries only the latest
`kernel-syms`, so it does not match the pin on a node that is not on the newest kernel. Without
the module the build fails with `No provider of 'kernel-syms=<kernel version>' found`.

The entrypoint therefore sets `ADDITIONAL_MODULES=sle-module-development-tools` for the build
when the variable is not set (`ensureSLESAdditionalModules` in
`entrypoint/internal/driver/driver.go`). The `driver-builder` stage of `SLES_Dockerfile`, which
builds the precompiled image, does the same through a build argument. The module does not need
to be activated on the host, but the subscription or registration server has to provide it.

`ADDITIONAL_MODULES` is `container-suseconnect`'s own variable, not a setting of this
container. It is only an escape path:

- A value you set is used as is. If it is not empty and does not include
  `sle-module-development-tools`, the entrypoint logs a warning, because the build is then
  likely to fail.
- An empty value (`ADDITIONAL_MODULES=`) disables the default. That can work on a node that is
  on the newest kernel, where `SLE_BCI` happens to carry the matching `kernel-syms`.
- With the Network Operator, set it through `ofedDriver.env`.

SLES 15 SP7 on x86_64 is the tested combination. SLES 16 and registration through RMT or SMT
have not been tested.

`doca-extra` is published for `rhel8/9/10`, `sles15`, `sles16` and Ubuntu. There is no
separate Rocky repository, so `Rocky_Dockerfile` installs it from the `rhel<major>` repo.

## Components

These components are excluded: `iser`, `isert`, `srp`, `knem`, `kernel-mft`, `virtiofs`,
`fwctl`, and `xpmem` on the RPM distributions. `mlnx-nfsrdma` and `mlnx-nvme` are built only
when `ENABLE_NFSRDMA` is enabled; precompiled images always include them because
`ENABLE_NFSRDMA` is decided when the container runs.

`mlnx-tools` is built from its source package after the tool finishes
(`rpmbuild --rebuild` on RPM, `dpkg-buildpackage` on Debian). It is userspace-only, so the
result does not depend on the kernel. `D_BUILD_EXTRA_ARGS=--without-mlnx-tools` skips it.

## Build arguments and environment variables

- `D_BUILD_EXTRA_ARGS` used to carry `install.pl` flags. Entries of the form
  `--without-<component>[-modules|-dkms]` are still honored and exclude that component. Any
  other entry is `install.pl` syntax the tool does not accept, so the build prints a warning
  and ignores it.
- `ADDITIONAL_MODULES` (build argument of `SLES_Dockerfile`, default `sle-module-development-tools`)
  is passed to `container-suseconnect` during the precompiled build, so `kernel-syms` can be
  installed for any target kernel. See "SLES: where `kernel-syms` comes from" above. It is an
  escape path, not a setting of the image.
- DKMS support, which was never publicly announced and only used by internal QA, is removed.
  The driver is always built as static modules for the kernel in use. `D_ENABLE_DKMS` and
  `NVIDIA_NIC_DRIVER_DKMS_ENABLED` no longer exist, and `USE_DKMS` is ignored with a log message.
- `D_DOCA_REPO_BASE` is the root of the DOCA repository tree `doca-extra` is installed from
  (`https://linux.mellanox.com/public/repo/doca` by default). To build a DOCA version that is
  not public yet, point it at the internal mirror, `https://doca-repo-prod.nvidia.com/public/repo/doca`,
  which carries the matching `doca-extra` and `doca-ofed-source`.
- `D_DOCA_REPO_URL` overrides the whole repository URL `doca-extra` is installed from. Left
  empty, it is `<D_DOCA_REPO_BASE>/<D_DOCA_VERSION>/<os>/<arch>`, where `<arch>` is `x86_64` or
  `arm64-sbsa` (the repository has no `aarch64` directory) and `<os>` is `ubuntuXX.YY`,
  `rhel<major>` (also used for Rocky) or `sles<major>`.
- A DOCA version does not always have a repository for every OS (27.01 has none for `rhel8` or
  `sles15`/`sles16` yet). `doca-extra` and `doca-ofed-source` are `noarch` and byte-identical on
  every OS apart from the shebang, so in that case the build installs them from the repository
  named by `D_DOCA_REPO_DONOR_OS` (`rhel9` for the RPM distributions, `ubuntu24.04` for
  Ubuntu) and prints a warning. This is safe because `doca-extra` only supplies the build
  script; the driver version comes from the source archive, which is passed in separately.
  `D_DOCA_REPO_FALLBACK` (empty by default, e.g. `latest`) is an opt-in last resort that
  installs an older release's pair. With neither available, the build fails.
- `APPEND_DRIVER_BUILD_FLAGS` is deprecated and ignored. Each entry is logged. Use
  `ENABLE_NFSRDMA` to select components.

## Building by hand

Without this repository's Dockerfiles. The commands are for an RPM-based host; the Debian
differences are noted inline.

1. Install the tool and the build dependencies, with the DOCA repository enabled:

   ```bash
   dnf install -y doca-extra \
       rpm-build createrepo_c binutils kernel-abi-stablelists elfutils-libelf-devel \
       kernel-rpm-macros python3-devel gcc make bison flex autoconf automake libtool
   dnf install -y kernel-devel-<kver>        # Ubuntu: apt-get install linux-headers-<kver>
   ```

   `doca-extra` pulls in `doca-ofed-source`, which ships its own source archive under
   `/opt/mellanox/doca/tools/resources/`. That archive is the tool's default source; delete it
   if you want a missing `--tarfile` to fail instead of silently building another version.

2. Download and extract the archive, then repack it with the required top-level name,
   leaving out the components you do not want:

   ```bash
   curl -fsSLO https://linux.mellanox.com/public/repo/doca/3.6.0/SOURCES/mlnx_ofed/MLNX_OFED_SRC-3.6.0-070000.tgz
   tar xzf MLNX_OFED_SRC-3.6.0-070000.tgz
   tar czf /tmp/DOCA_KERNEL_SRC.tgz \
       --exclude='*/SRPMS/iser-[0-9]*.src.rpm' --exclude='*/SRPMS/isert-[0-9]*.src.rpm' \
       --exclude='*/SRPMS/srp-[0-9]*.src.rpm'  --exclude='*/SRPMS/knem-[0-9]*.src.rpm' \
       --exclude='*/SRPMS/xpmem-[0-9]*.src.rpm' --exclude='*/SRPMS/kernel-mft-[0-9]*.src.rpm' \
       --exclude='*/SRPMS/virtiofs-[0-9]*.src.rpm' --exclude='*/SRPMS/fwctl-[0-9]*.src.rpm' \
       --transform='s,^MLNX_OFED_SRC-3.6.0-070000,DOCA_KERNEL_SRC-3.6.0-070000,' \
       MLNX_OFED_SRC-3.6.0-070000
   ```

   On Debian the packages are under `SOURCES/` and named `<name>_*.orig.tar.*`: use
   `--exclude='*/SOURCES/<name>_*'`.

3. Run the tool, naming the target kernel as in the table above:

   ```bash
   /opt/mellanox/doca/tools/doca-kernel-support --verbose --dirty \
       -s /usr/src/kernels/<kver> --tarfile /tmp/DOCA_KERNEL_SRC.tgz
   ```

   It prints `Building under /tmp/DOCA.XXXX`. `--dirty` keeps `packages/<kver>/`, which is
   where the finished `.rpm` or `.deb` files are.

4. Build `mlnx-tools`, which the tool does not:

   ```bash
   rpmbuild --rebuild --define '_topdir /tmp/mlnx-tools-build' \
       --define '_rpmdir /tmp/mlnx-tools-build' \
       MLNX_OFED_SRC-3.6.0-070000/SRPMS/mlnx-tools-[0-9]*.src.rpm
   ```

5. Install the packages from `packages/<kver>/` and the `mlnx-tools` package (`rpm -ivh` or
   `dpkg -i`), then run `depmod <kver>`.

A full build takes roughly 15-20 minutes. The `mlnx-tools` package lands in an architecture
subdirectory of the `_rpmdir` unless you also set `_build_name_fmt`.
