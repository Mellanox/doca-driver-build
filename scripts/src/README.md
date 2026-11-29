# Source archive helpers

The driver Dockerfiles download the DOCA driver source archive and turn it into the tree the
driver build reads. Two small scripts do that; the Dockerfiles copy them to `/opt/src-tools`.

DOCA 3.6 deprecated `install.pl`: the published `MLNX_OFED_SRC-[debian-]<doca>-<build>.tgz`
archives hold a single top-level directory of source packages (`SRPMS/` for RPM,
`SOURCES/` for Debian) and ship no installer. The driver is built with `doca-kernel-support`,
which is given an archive of those packages.

| Script | Purpose |
| --- | --- |
| `find_src_dir.sh <root> <rpm\|deb>` | Prints the single top-level directory under `<root>` that holds source packages and has no `install.pl`. Matches by content, so the directory name (`MLNX_OFED_SRC-*`, `DOCA_KERNEL_SRC-*`, `DOCA_BASE_SRC-*`) does not matter. |
| `stage_src_tree.sh <dir> <target> <rpm\|deb>` | Moves that directory to `<target>` (`NVIDIA_NIC_DRIVER_PATH`) and makes sure the packages sit in `SRPMS/` or `SOURCES/`. Accepts the nested layout (`SRPMS/` or `SOURCES/` inside) and the earlier flat layout (packages directly in the directory). Fails if the kernel package is missing. |

The entrypoint archives `<target>/SRPMS` (or `SOURCES`) for `doca-kernel-support` at run
time, so that path and layout are the contract between these scripts and the Go code in
`entrypoint/internal/driver`.
