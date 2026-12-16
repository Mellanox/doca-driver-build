/*
 Copyright 2025, NVIDIA CORPORATION & AFFILIATES

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

package driver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/Mellanox/doca-driver-build/entrypoint/internal/config"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/constants"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/cmd"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/doca"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/host"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/wrappers"
)

const (
	kernelTypeStandard = "standard"
	kernelTypeRT       = "rt"
	kernelType64k      = "64k"

	dnfCmd       = "dnf"
	dnfFlagQuiet = "-q"
	dnfFlagYes   = "-y"
	// Hosts often bind-mount extra repos (Docker CE, CUDA, ...) whose URLs embed
	// $releasever as a major version. --releasever=9.8 makes those URLs 404 and
	// dnf aborts before installing the kernel. Skip repos that cannot be reached.
	dnfFlagSkipUnavailable = "--setopt=skip_if_unavailable=True"

	// docaBuildStagingDir collects the packages a build produced. doca-kernel-support
	// builds in a mktemp directory of its own choosing, so this fixed location is what
	// decouples copyBuildArtifacts from that unpredictable path.
	docaBuildStagingDir = "/tmp/doca-driver-build/packages"
	// docaStagedSourceArchive is the per-build source archive handed to the tool via
	// --tarfile. It is assembled per build rather than baked into the image, because which
	// components belong in it depends on runtime configuration.
	docaStagedSourceArchive = docaBuildStagingDir + "/driver-source.tgz"
	// osReleasePath is the container's own os-release, which doca-kernel-support reads to
	// derive DISTRO. Distinct from /host/etc/os-release, which describes the node.
	osReleasePath = "/etc/os-release"

	// docaSourceDirPrefix is the top-level directory name doca-kernel-support requires in a
	// source archive. It reads the version of the sources from that directory name and
	// refuses anything else, so an archive named after the extracted OFED tree
	// (MLNX_OFED_SRC-<version>) is rejected.
	docaSourceDirPrefix = "DOCA_KERNEL_SRC-"
	// ofedSourceDirPrefix is how the extracted OFED source tree is named on disk.
	ofedSourceDirPrefix = "MLNX_OFED_SRC-"

	// slesAdditionalModulesEnv is read by container-suseconnect, which provides the
	// container's SLE repositories. It lists extra SUSE modules to enable on top of the
	// few it enables by default.
	slesAdditionalModulesEnv = "ADDITIONAL_MODULES"
	// slesDefaultAdditionalModules is what doca-kernel-support needs on SLES 15: it installs
	// kernel-syms pinned to the node's kernel version, and kernel-syms is only provided by
	// the Development Tools module (SLE_BCI carries only the latest version, which does not
	// match the pin). The module does not have to be activated on the host.
	slesDefaultAdditionalModules = "sle-module-development-tools"

	// componentMlnxOfedKernel and componentMlnxOfaKernel name the one component every
	// build selects, which yields the kernel modules package plus the utils package that
	// owns openibd. The two packaging families spell it differently: the Debian archive
	// says mlnx-ofed-kernel, the RPM archive mlnx-ofa_kernel.
	componentMlnxOfedKernel = "mlnx-ofed-kernel"
	componentMlnxOfaKernel  = "mlnx-ofa_kernel"

	moduleIBCore   = "ib_core"
	moduleMlx5Core = "mlx5_core"
	moduleMlx5IB   = "mlx5_ib"
)

// SLES 16's container-suseconnect-zypp service writes generated .repo files into
// repos.d during zypper refresh. Copy /etc/zypp/repos.d into a writable directory
// and pass --reposd-dir so zypper works when /etc/zypp is bind-mounted read-only
// without mutating the host's /etc/zypp/repos.d.
var (
	slesDefaultReposDir  = "/etc/zypp/repos.d"
	slesWritableReposDir = "/tmp/zypp-repos.d"
)

var kernelModuleNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

// docaExcludableComponents are the kernel components doca-kernel-support builds when it
// finds their sources and which a build may not want, in the order its rebuild_modules
// functions list them. The tool offers no way to turn a component off, so anything not
// selected must be excluded from the archive handed to it. fwctl and knem are listed by
// the tool but absent from the Debian archive, so there they are skipped anyway.
//
// The base component is deliberately not here: every build selects it, so it is never
// excluded. See docaBaseComponent.
//
// This must stay complete: a component missing from here is not excluded and therefore
// gets built, which is how virtiofs and kernel-mft first reached a node as packages that
// install.pl never produced.
//
// deb_rebuild_modules and rpm_rebuild_modules list the same set in the same order, so one
// list covers both families.
var docaExcludableComponents = []string{
	"iser", "isert", "srp", "mlnx-nfsrdma", "mlnx-nvme",
	"virtiofs", "fwctl", "knem", "xpmem", "kernel-mft",
}

// docaBaseComponent returns the always-selected kernel component for the OS's packaging
// family.
func docaBaseComponent(osType string) string {
	if osType == constants.OSTypeUbuntu {
		return componentMlnxOfedKernel
	}
	return componentMlnxOfaKernel
}

// docaSourceExcludeArg builds the tar --exclude that hides a component's sources from
// doca-kernel-support, matching however that family's build function looks them up:
// deb_build globs SOURCES/<name>_*.orig.t*, rpm_build globs SRPMS/<name>-[0-9]*.src.rpm.
//
// Both patterns are anchored past the component name so that a prefix does not match a
// longer sibling — "iser" must not hide "isert". The deb pattern relies on the "_" that
// separates name from version; the RPM one on the tool's own "-[0-9]" digit anchor.
func docaSourceExcludeArg(osType, component string) string {
	if osType == constants.OSTypeUbuntu {
		return fmt.Sprintf("--exclude=*/SOURCES/%s_*", component)
	}
	return fmt.Sprintf("--exclude=*/SRPMS/%s-[0-9]*.src.rpm", component)
}

// New creates a new instance of the driver manager
func New(containerMode string, cfg config.Config,
	c cmd.Interface, h host.Interface, osWrapper wrappers.OSWrapper,
) Interface {
	return &driverMgr{
		cfg:           cfg,
		containerMode: containerMode,
		cmd:           c,
		host:          h,
		os:            osWrapper,
	}
}

// Interface is the interface exposed by the driver package.
type Interface interface {
	// PreStart validates environment variables and performs required initialization for
	// the requested containerMode
	PreStart(ctx context.Context) error
	// Build installs required dependencies and build the driver
	Build(ctx context.Context) error
	// Load the new driver version. Returns a boolean indicating whether the driver was loaded successfully.
	// The function will return false if the system already has the same driver version loaded.
	Load(ctx context.Context) (bool, error)
	// Unload the driver and replace it with the inbox driver. Returns a boolean indicating whether the driver was unloaded successfully.
	// The function will return false if the system already runs with inbox driver.
	Unload(ctx context.Context) (bool, error)
	// Clear cleanups the system by removing unended leftovers.
	Clear(ctx context.Context) error
}

type driverMgr struct {
	cfg             config.Config
	containerMode   string
	newDriverLoaded bool

	driverBuildIncomplete bool
	slesReposDir          string

	cmd  cmd.Interface
	host host.Interface
	os   wrappers.OSWrapper
}

// PreStart is the default implementation of the driver.Interface.
func (d *driverMgr) PreStart(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	// Update CA certificates at the very beginning
	if err := d.updateCACertificates(ctx); err != nil {
		log.V(1).Info("Failed to update CA certificates", "error", err)
		// Non-fatal error, continue
	}

	// Enable FIPS mode if UBUNTU_PRO_TOKEN is set
	if err := d.enableFIPSIfRequired(ctx); err != nil {
		log.Error(err, "Failed to enable FIPS mode")
		return err
	}

	switch d.containerMode {
	case constants.DriverContainerModeSources:
		log.Info("Executing driver sources container")
		if d.cfg.NvidiaNicDriverPath == "" {
			err := fmt.Errorf("NVIDIA_NIC_DRIVER_PATH environment variable must be set")
			log.Error(err, "missing required environment variable")
			return err
		}
		log.V(1).Info("Drivers source", "path", d.cfg.NvidiaNicDriverPath)
		// GCC is deliberately not prepared here. It is a build dependency, and Build()
		// is the only thing that compiles, so it is installed there alongside the other
		// prerequisites — after the cache check, on the paths where a cache hit
		// compiles nothing. Doing it here cost ~70s of dnf metadata on every start.
		if d.cfg.NvidiaNicDriversInventoryPath != "" {
			info, err := os.Stat(d.cfg.NvidiaNicDriversInventoryPath)
			if err != nil {
				log.Error(err, "path from NVIDIA_NIC_DRIVERS_INVENTORY_PATH environment variable is not accessible",
					"path", d.cfg.NvidiaNicDriversInventoryPath)
				return err
			}
			if !info.IsDir() {
				log.Error(err, "path from NVIDIA_NIC_DRIVERS_INVENTORY_PATH is not a dir",
					"path", d.cfg.NvidiaNicDriversInventoryPath)
				return fmt.Errorf("NVIDIA_NIC_DRIVERS_INVENTORY_PATH is not a dir")
			}
			log.V(1).Info("use driver inventory", "path", d.cfg.NvidiaNicDriversInventoryPath)
		} else {
			log.V(1).Info("driver inventory path is not set, container will always recompile driver on startup")
			return nil
		}
	case constants.DriverContainerModePrecompiled:
		log.Info("Executing precompiled driver container")
		return nil
	default:
		return fmt.Errorf("unknown containerMode")
	}
	return nil
}

// Build is the default implementation of the driver.Interface.
func (d *driverMgr) Build(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	// Only build for sources container mode
	if d.containerMode != constants.DriverContainerModeSources {
		log.V(1).Info("Skipping build for non-sources container mode", "mode", d.containerMode)
		return nil
	}

	// Get kernel version
	kernelVersion, err := d.host.GetKernelVersion(ctx)
	if err != nil {
		return fmt.Errorf("failed to get kernel version: %w", err)
	}

	// Get OS type
	osType, err := d.host.GetOSType(ctx)
	if err != nil {
		return fmt.Errorf("failed to get OS type: %w", err)
	}

	// For DTK builds the DTK sidecar handles compilation, so kernel headers are not
	// needed in this container and package repos may not be reachable from it.
	installPrereqs := !d.cfg.DtkOcpDriverBuild

	// Prerequisites exist to compile with, and a cache hit compiles nothing: it installs
	// packages that were built on an earlier run. They are therefore installed only once the
	// cache check says a build is needed, which keeps a warm cache usable on a node whose
	// package repos are unreachable, where installing the kernel headers would otherwise
	// fail on headers the run never needed.
	//
	// This matters more on RHEL than on Ubuntu: installRedHatPrerequisites pulls the
	// whole kernel, kernel-core, kernel-modules and kernel-devel for the running
	// kernel, which is ~2 minutes and several hundred MB spent before we even know
	// whether anything needs building.
	//
	// DTK sets installPrereqs=false, so GCC is installed up front there: the DTK build
	// uses it from this container.
	if !installPrereqs {
		if err := d.prepareGCC(ctx); err != nil {
			return err
		}
	}

	// Check driver inventory and validate checksums
	shouldBuild, inventoryPath, err := d.checkDriverInventory(ctx, kernelVersion)
	if err != nil {
		return fmt.Errorf("failed to check driver inventory: %w", err)
	}

	if !shouldBuild {
		log.Info("Skipping driver build, reusing previously built packages", "kernel", kernelVersion)
	} else {
		// OpenShift nodes are RHCOS: there is no package manager to install kernel
		// prerequisites with, so the only supported build is the DTK sidecar.
		if osType == constants.OSTypeOpenShift && !d.cfg.DtkOcpDriverBuild {
			return fmt.Errorf("driver build on OpenShift requires the DTK build (DTK_OCP_DRIVER_BUILD)")
		}

		// Mark build as incomplete at the start
		d.driverBuildIncomplete = true

		if installPrereqs {
			if err := d.prepareGCC(ctx); err != nil {
				return err
			}
			log.V(1).Info("About to install prerequisites", "os", osType, "kernel", kernelVersion)
			if err := d.installPrerequisitesForOS(ctx, osType, kernelVersion); err != nil {
				return fmt.Errorf("failed to install prerequisites: %w", err)
			}
		}

		// Wipe any stale inventory directory before rebuilding to prevent RPM file
		// conflicts when build config changes between runs (e.g. ENABLE_NFSRDMA toggled).
		// RemoveAll is a no-op when the path does not exist.
		if err := d.os.RemoveAll(inventoryPath); err != nil {
			return fmt.Errorf("failed to clean inventory directory: %w", err)
		}

		// Check if DTK OCP driver build is enabled
		if d.cfg.DtkOcpDriverBuild {
			if err := d.buildDriverDTK(ctx, kernelVersion, inventoryPath, osType); err != nil {
				return err
			}
		} else {
			// Create inventory directory
			if err := d.createInventoryDirectory(ctx, inventoryPath); err != nil {
				return fmt.Errorf("failed to create inventory directory: %w", err)
			}

			// Build driver from source
			if err := d.buildDriverWithDocaKernelSupport(ctx, d.cfg.NvidiaNicDriverPath, kernelVersion, osType); err != nil {
				return fmt.Errorf("failed to build driver from source: %w", err)
			}

			// Copy build artifacts to inventory
			if err := d.copyBuildArtifacts(ctx, inventoryPath, osType); err != nil {
				return fmt.Errorf("failed to copy build artifacts: %w", err)
			}

			// Fix source link if needed
			if err := d.fixSourceLink(ctx, kernelVersion); err != nil {
				log.V(1).Info("Failed to fix source link", "error", err)
				// Non-fatal error, continue
			}
		}

		// Calculate and store checksum
		if d.cfg.NvidiaNicDriversInventoryPath != "" {
			if err := d.storeBuildChecksum(ctx, inventoryPath, kernelVersion); err != nil {
				return fmt.Errorf("failed to store build checksum: %w", err)
			}
		}

		// Mark build as complete after successful build
		d.driverBuildIncomplete = false

		log.Info("Driver build completed successfully", "kernel", kernelVersion, "inventory", inventoryPath)
	}

	// Install the driver packages (always install, whether from cache or fresh build)
	if err := d.installDriver(ctx, inventoryPath, kernelVersion, osType); err != nil {
		return fmt.Errorf("failed to install driver: %w", err)
	}

	// Sync Ubuntu network configuration tools if running on Ubuntu
	if osType == constants.OSTypeUbuntu {
		if err := d.ubuntuSyncNetworkConfigurationTools(ctx); err != nil {
			return fmt.Errorf("failed to sync Ubuntu network configuration tools: %w", err)
		}
	}

	return nil
}

// Load is the default implementation of the driver.Interface.
func (d *driverMgr) Load(ctx context.Context) (bool, error) {
	if err := d.generateOfedModulesBlacklist(ctx); err != nil {
		return false, err
	}
	defer func() {
		if err := d.removeOfedModulesBlacklist(ctx); err != nil {
			log := logr.FromContextOrDiscard(ctx)
			log.Error(err, "Failed to remove OFED modules blacklist during cleanup")
		}
	}()

	log := logr.FromContextOrDiscard(ctx)
	log.V(1).Info("Loading driver modules")

	// Define modules to check
	modulesToCheck := []string{moduleMlx5Core, moduleMlx5IB, moduleIBCore}

	// Add NFS RDMA modules if enabled
	if d.cfg.EnableNfsRdma {
		modulesToCheck = append(modulesToCheck, "nvme_rdma", "rpcrdma")
	}

	// Check if loaded kernel modules match expected versions
	modulesMatch, err := d.checkLoadedKmodSrcverVsModinfo(ctx, modulesToCheck)
	if err != nil {
		return false, fmt.Errorf("failed to check module versions: %w", err)
	}

	restarted := false
	if !modulesMatch {
		log.V(1).Info("Module versions don't match, restarting driver")

		// Restart driver
		if err := d.restartDriver(ctx); err != nil {
			return false, fmt.Errorf("failed to restart driver: %w", err)
		}

		// Mark that a new driver was loaded
		d.newDriverLoaded = true
		restarted = true

		// Load NFS RDMA modules if enabled
		if d.cfg.EnableNfsRdma {
			if err := d.loadNfsRdma(ctx); err != nil {
				log.V(1).Info("Failed to load NFS RDMA modules", "error", err)
				// Non-fatal error, continue
			}
		}
	} else {
		log.V(1).Info("Loaded and candidate drivers are identical, skipping reload")
	}

	// Print loaded driver version
	if err := d.printLoadedDriverVersion(ctx); err != nil {
		log.V(1).Info("Failed to print driver version", "error", err)
		// Non-fatal error, continue
	}

	// Mount rootfs for shared kernel headers
	if err := d.mountRootfs(ctx); err != nil {
		return false, fmt.Errorf("failed to mount rootfs: %w", err)
	}

	// Install NFS userspace tools on host if NFSRDMA is enabled.
	// Failures are logged inside and are non-fatal.
	if d.cfg.EnableNfsRdma {
		d.installNfsUserspace(ctx)
	}

	// Clean up old driver inventory to free disk space
	if err := d.cleanupDriverInventory(ctx); err != nil {
		log.V(1).Info("Failed to cleanup driver inventory", "error", err)
		// Non-fatal error, continue
	}

	log.Info("Driver loaded successfully")
	// Report true only when this call restarted the driver.
	return restarted, nil
}

// Unload is the default implementation of the driver.Interface.
func (d *driverMgr) Unload(ctx context.Context) (bool, error) {
	log := logr.FromContextOrDiscard(ctx)

	if d.newDriverLoaded {
		// Check if mlnxofedctl exists
		if _, err := d.os.Stat("/usr/sbin/mlnxofedctl"); err == nil {
			log.Info("Restoring Mellanox OFED Driver from host...")

			// Since 26.07 the deb-packaged openib.conf no longer carries the *_LOAD=yes
			// lines, so openibd falls back to loading only modules that depend on
			// mlx_compat. Under --alt-mods those are the host inbox modules, so nothing
			// would be loaded. Force the flags explicitly.
			_, _, err := d.cmd.RunCommand(ctx, "env", mlnxofedctlRestoreArgs()...)
			if err != nil {
				return false, fmt.Errorf("failed to restore driver with mlnxofedctl: %w", err)
			}

			// Print loaded driver version
			if err := d.printLoadedDriverVersion(ctx); err != nil {
				log.V(1).Info("Failed to print driver version after restore", "error", err)
				// Non-fatal error, continue
			}

			log.Info("Driver restored successfully")
			return true, nil
		} else {
			log.V(1).Info("mlnxofedctl not found, cannot restore driver")
		}
	} else {
		log.Info("Keeping currently loaded Mellanox OFED Driver...")
	}

	return false, nil
}

// mlnxofedctlRestoreArgs returns the "env" arguments that run mlnxofedctl to
// restore the host inbox driver.
func mlnxofedctlRestoreArgs() []string {
	return []string{
		"MLX5_LOAD=yes", "UMAD_LOAD=yes", "UVERBS_LOAD=yes", "IPOIB_LOAD=yes",
		"RDMA_CM_LOAD=yes", "RDMA_UCM_LOAD=yes",
		"/usr/sbin/mlnxofedctl", "--alt-mods", "force-restart",
	}
}

// Clear is the default implementation of the driver.Interface.
func (d *driverMgr) Clear(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	if err := d.unmountRootfs(ctx); err != nil {
		log.Error(err, "Failed to unmount rootfs")
	}

	// Remove driver packages temporary directory if not reused or build incomplete
	isReusable := d.cfg.NvidiaNicDriversInventoryPath != ""
	shouldCleanup := !isReusable || d.driverBuildIncomplete

	if shouldCleanup {
		// Get kernel version to compute inventory path
		kernelVersion, err := d.host.GetKernelVersion(ctx)
		if err != nil {
			log.V(1).Info("Failed to get kernel version for cleanup", "error", err)
			return nil // Non-fatal, skip cleanup
		}

		// Re-calculate the inventory path using checkDriverInventory
		_, inventoryPath, err := d.checkDriverInventory(ctx, kernelVersion)
		if err != nil {
			log.V(1).Info("Failed to check inventory for cleanup", "error", err)
			return nil // Non-fatal, skip cleanup
		}

		if inventoryPath != "" {
			log.Info("Removing driver packages temporary directory", "path", inventoryPath)
			if err := d.os.RemoveAll(inventoryPath); err != nil {
				log.Error(err, "Failed to remove driver inventory")
				return err
			}
		}
	}
	return nil
}

// mountRootfs mounts the shared kernel headers directory for the Mellanox OFED driver container
func (d *driverMgr) mountRootfs(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)
	log.Info("Mounting Mellanox OFED driver container shared kernel headers")

	// Make /sys mount runbindable
	_, stderr, err := d.cmd.RunCommand(ctx, "mount", "--make-runbindable", "/sys")
	if err != nil {
		return fmt.Errorf("failed to make /sys runbindable: %w, stderr: %s", err, stderr)
	}

	// Make /sys mount private
	_, stderr, err = d.cmd.RunCommand(ctx, "mount", "--make-private", "/sys")
	if err != nil {
		return fmt.Errorf("failed to make /sys private: %w, stderr: %s", err, stderr)
	}

	mountPath := filepath.Join(d.cfg.MlxDriversMount, d.cfg.SharedKernelHeadersDir)

	// A mount at mountPath may already be present from a previous container instance
	// that terminated without running its cleanup handler (e.g. killed rather than
	// gracefully stopped). Such a mount is bound to that old container's filesystem
	// snapshot, not the driver this process just (re)built, so it must never be
	// trusted as-is: unmount it (best effort) and always recreate it fresh below,
	// rather than skipping the mount when one is merely present.
	stdout, _, err := d.cmd.RunCommand(ctx, "mount", "-l")
	if err == nil {
		// Check if mellanox mount exists (excluding tmpfs)
		lines := strings.Split(stdout, "\n")
		for _, line := range lines {
			if strings.Contains(line, "mellanox") && !strings.Contains(line, "tmpfs") {
				log.V(1).Info("Found existing mount, unmounting before remount to avoid stale content",
					"mount", d.cfg.MlxDriversMount)
				if _, umountStderr, umountErr := d.cmd.RunCommand(ctx, "umount", "-l", "-R", mountPath); umountErr != nil {
					log.V(1).Info("Failed to unmount existing mount, proceeding to remount anyway",
						"error", umountErr, "stderr", umountStderr)
				}
				break
			}
		}
	}

	// Create mount directory
	if err := d.os.MkdirAll(mountPath, 0o755); err != nil {
		return fmt.Errorf("failed to create mount directory %s: %w", mountPath, err)
	}

	// Mount with rbind
	_, stderr, err = d.cmd.RunCommand(ctx, "mount", "--rbind", d.cfg.SharedKernelHeadersDir, mountPath)
	if err != nil {
		return fmt.Errorf("failed to rbind mount %s to %s: %w, stderr: %s",
			d.cfg.SharedKernelHeadersDir, mountPath, err, stderr)
	}

	log.V(1).Info("Successfully mounted shared kernel headers", "mountPath", mountPath)
	return nil
}

// unmountRootfs unmounts the shared kernel headers directory
func (d *driverMgr) unmountRootfs(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)
	log.V(1).Info("Unmounting rootfs")

	// Check if mount exists using findmnt
	stdout, _, err := d.cmd.RunCommand(ctx, "findmnt", "-r", "-o", "TARGET")
	if err != nil {
		// If findmnt fails, just log and return (best effort cleanup)
		log.V(1).Info("findmnt command failed, skipping unmount", "error", err)
		return nil
	}

	// Count occurrences of MlxDriversMount in the output
	mountCount := 0
	lines := strings.Split(stdout, "\n")
	for _, line := range lines {
		if strings.Contains(line, d.cfg.MlxDriversMount) {
			mountCount++
		}
	}

	// If mount exists (count > 1 as per bash script logic)
	if mountCount > 1 {
		log.V(1).Info("Unmounting", "mount", d.cfg.MlxDriversMount)

		// Unmount with lazy unmount and recursive
		_, stderr, err := d.cmd.RunCommand(ctx, "umount", "-l", "-R", d.cfg.MlxDriversMount)
		if err != nil {
			return fmt.Errorf("failed to unmount %s: %w, stderr: %s", d.cfg.MlxDriversMount, err, stderr)
		}

		// Remove the directory
		removePath := filepath.Join(d.cfg.MlxDriversMount, d.cfg.SharedKernelHeadersDir)
		if err := d.os.RemoveAll(removePath); err != nil {
			return fmt.Errorf("failed to remove directory %s: %w", removePath, err)
		}
	}

	return nil
}

// cleanupDriverInventory removes old kernel versions and driver versions from the inventory
// to free up disk space. It keeps only the current kernel version and current driver version.
func (d *driverMgr) cleanupDriverInventory(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	// Skip if inventory path is not configured
	if d.cfg.NvidiaNicDriversInventoryPath == "" {
		log.V(1).Info("Driver inventory path not configured, skipping cleanup")
		return nil
	}

	// Get current kernel version
	kernelVersion, err := d.host.GetKernelVersion(ctx)
	if err != nil {
		return fmt.Errorf("failed to get kernel version: %w", err)
	}

	log.V(1).Info("Cleaning up driver inventory", "inventoryPath", d.cfg.NvidiaNicDriversInventoryPath, "currentKernel", kernelVersion)

	// List all kernel version directories
	kernelDirEntries, err := d.os.ReadDir(d.cfg.NvidiaNicDriversInventoryPath)
	if err != nil {
		if os.IsNotExist(err) {
			log.V(1).Info("Driver inventory path does not exist, nothing to clean up")
			return nil
		}
		return fmt.Errorf("failed to list inventory directory: %w", err)
	}

	for _, kernelDirEntry := range kernelDirEntries {
		if !kernelDirEntry.IsDir() {
			continue
		}

		kernelVerDir := kernelDirEntry.Name()

		// If this is not the current kernel version, delete the entire directory
		if kernelVerDir != kernelVersion {
			kernelVerPath := filepath.Join(d.cfg.NvidiaNicDriversInventoryPath, kernelVerDir)
			log.V(1).Info("Removing old kernel version directory", "path", kernelVerPath)
			if err := d.os.RemoveAll(kernelVerPath); err != nil {
				log.V(1).Info("Failed to remove old kernel version directory", "path", kernelVerPath, "error", err)
				// Non-fatal, continue with other directories
			}
			continue
		}

		// For the current kernel version, clean up old driver versions
		kernelVerPath := filepath.Join(d.cfg.NvidiaNicDriversInventoryPath, kernelVerDir)
		driverVerEntries, err := d.os.ReadDir(kernelVerPath)
		if err != nil {
			log.V(1).Info("Failed to list driver version directory", "path", kernelVerPath, "error", err)
			continue
		}

		foundItems := 0
		removedItems := 0

		for _, driverVerEntry := range driverVerEntries {
			foundItems++
			driverVerItem := driverVerEntry.Name()

			// Keep the current driver version directory, its checksum, and its build config fingerprint
			if driverVerItem == d.cfg.NvidiaNicDriverVer ||
				driverVerItem == d.cfg.NvidiaNicDriverVer+".checksum" ||
				driverVerItem == d.cfg.NvidiaNicDriverVer+".buildconfig" {
				continue
			}

			// Remove old driver version
			driverVerItemPath := filepath.Join(kernelVerPath, driverVerItem)
			log.V(1).Info("Removing old driver version", "path", driverVerItemPath)
			if err := d.os.RemoveAll(driverVerItemPath); err != nil {
				log.V(1).Info("Failed to remove old driver version", "path", driverVerItemPath, "error", err)
				// Non-fatal, continue
			} else {
				removedItems++
			}
		}

		// If all items were removed, delete the kernel version directory
		if foundItems == removedItems {
			log.V(1).Info("All items removed, deleting kernel version directory", "path", kernelVerPath)
			if err := d.os.RemoveAll(kernelVerPath); err != nil {
				log.V(1).Info("Failed to remove kernel version directory", "path", kernelVerPath, "error", err)
			}
		}
	}

	log.V(1).Info("Driver inventory cleanup completed")
	return nil
}

func (d *driverMgr) prepareGCC(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	// Get OS type first to check if it's OpenShift
	osType, err := d.host.GetOSType(ctx)
	if err != nil {
		return fmt.Errorf("failed to get OS type: %w", err)
	}

	// Check if OpenShift is detected - skip GCC setup for RHCOS/OpenShift
	if osType == constants.OSTypeOpenShift {
		log.V(1).Info("RHCOS detected (OpenShift), skipping GCC setup")
		return nil
	}

	// Extract GCC version from /proc/version
	gccVersion, majorVersion, err := d.extractGCCInfo(ctx)
	if err != nil {
		return err
	}
	if gccVersion == "" {
		log.V(1).Info("Could not extract GCC version from /proc/version")
		return nil
	}

	log.V(1).Info("Kernel compiled with GCC version", "version", gccVersion, "major", majorVersion)

	// Install and configure GCC based on OS type
	gccBinary, kernelGCCVer, err := d.installGCCForOS(ctx, osType, majorVersion)
	if err != nil {
		return err
	}

	// Set up alternatives for GCC binary
	return d.setupGCCAlternatives(ctx, gccBinary, kernelGCCVer)
}

// extractGCCInfo extracts GCC version information from /proc/version
func (d *driverMgr) extractGCCInfo(ctx context.Context) (string, int, error) {
	log := logr.FromContextOrDiscard(ctx)

	// Read /proc/version to extract GCC version
	procVersion, err := d.os.ReadFile("/proc/version")
	if err != nil {
		return "", 0, fmt.Errorf("failed to read /proc/version: %w", err)
	}

	log.V(1).Info("Kernel version info", "proc_version", string(procVersion))

	// Extract GCC version using regex
	gccVersion, err := d.extractGCCVersion(string(procVersion))
	if err != nil {
		log.V(1).Info("Could not extract GCC version from /proc/version", "error", err)
		return "", 0, nil // Not a fatal error, continue without GCC setup
	}

	// Extract major version
	majorVersion, err := d.extractMajorVersion(gccVersion)
	if err != nil {
		return "", 0, fmt.Errorf("failed to extract major version from %s: %w", gccVersion, err)
	}

	return gccVersion, majorVersion, nil
}

// installGCCForOS installs GCC package based on OS type
func (d *driverMgr) installGCCForOS(ctx context.Context, osType string, majorVersion int) (string, string, error) {
	switch osType {
	case constants.OSTypeUbuntu:
		return d.installGCCUbuntu(ctx, majorVersion)
	case constants.OSTypeSLES:
		return d.installGCCSLES(ctx, majorVersion)
	case constants.OSTypeRedHat:
		return d.installGCCRedHat(ctx, majorVersion)
	default:
		return "", "", fmt.Errorf("unsupported OS type: %s", osType)
	}
}

// installGCCUbuntu installs GCC for Ubuntu
func (d *driverMgr) installGCCUbuntu(ctx context.Context, majorVersion int) (string, string, error) {
	log := logr.FromContextOrDiscard(ctx)
	kernelGCCVer := fmt.Sprintf("gcc-%d", majorVersion)

	log.V(1).Info("Installing GCC for Ubuntu", "package", kernelGCCVer)
	_, _, err := d.cmd.RunCommand(ctx, "apt-get", "-yq", "update")
	if err != nil {
		return "", "", fmt.Errorf("failed to update apt packages: %w", err)
	}
	_, _, err = d.cmd.RunCommand(ctx, "apt-get", "-yq", "install", kernelGCCVer)
	if err != nil {
		return "", "", fmt.Errorf("failed to install %s: %w", kernelGCCVer, err)
	}

	gccBinary := fmt.Sprintf("/usr/bin/%s", kernelGCCVer)
	return gccBinary, kernelGCCVer, nil
}

// prepareSLESReposDir copies /etc/zypp/repos.d into a writable directory inside
// the container so zypper (and container-suseconnect-zypp on SLES 16+) can write
// generated .repo files even when /etc/zypp is bind-mounted read-only.
func (d *driverMgr) prepareSLESReposDir(ctx context.Context) (string, error) {
	if d.slesReposDir != "" {
		return d.slesReposDir, nil
	}

	log := logr.FromContextOrDiscard(ctx)

	if err := d.os.RemoveAll(slesWritableReposDir); err != nil {
		return "", fmt.Errorf("failed to clean writable SLES repos directory %s: %w", slesWritableReposDir, err)
	}
	if err := d.os.MkdirAll(slesWritableReposDir, 0o700); err != nil {
		return "", fmt.Errorf("failed to create writable SLES repos directory %s: %w", slesWritableReposDir, err)
	}

	entries, err := d.os.ReadDir(slesDefaultReposDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("failed to read SLES repos directory %s: %w", slesDefaultReposDir, err)
		}
		log.V(1).Info("SLES default repos directory not found, using empty writable directory", "dir", slesDefaultReposDir)
	} else {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			srcPath := filepath.Join(slesDefaultReposDir, entry.Name())
			dstPath := filepath.Join(slesWritableReposDir, entry.Name())
			data, readErr := d.os.ReadFile(srcPath)
			if readErr != nil {
				return "", fmt.Errorf("failed to read SLES repo file %s: %w", srcPath, readErr)
			}
			if writeErr := d.os.WriteFile(dstPath, data, 0o600); writeErr != nil {
				return "", fmt.Errorf("failed to write SLES repo file %s: %w", dstPath, writeErr)
			}
		}
	}

	d.slesReposDir = slesWritableReposDir
	log.V(1).Info("Prepared writable SLES repos directory", "src", slesDefaultReposDir, "dst", d.slesReposDir)
	return d.slesReposDir, nil
}

// zypperInstall installs a package on SLES using a writable repos.d directory.
func (d *driverMgr) zypperInstall(ctx context.Context, pkg string) error {
	reposDir, err := d.prepareSLESReposDir(ctx)
	if err != nil {
		return err
	}

	_, _, err = d.cmd.RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", reposDir, "install", "--no-recommends", pkg)
	return err
}

// installGCCSLES installs GCC for SLES
func (d *driverMgr) installGCCSLES(ctx context.Context, majorVersion int) (string, string, error) {
	log := logr.FromContextOrDiscard(ctx)
	kernelGCCVerPackage := fmt.Sprintf("gcc%d", majorVersion)
	kernelGCCVerBin := fmt.Sprintf("gcc-%d", majorVersion)

	log.V(1).Info("Installing GCC for SLES", "package", kernelGCCVerPackage)
	if err := d.zypperInstall(ctx, kernelGCCVerPackage); err != nil {
		return "", "", fmt.Errorf("failed to install %s: %w", kernelGCCVerPackage, err)
	}

	gccBinary := fmt.Sprintf("/usr/bin/%s", kernelGCCVerBin)
	return gccBinary, kernelGCCVerBin, nil
}

// installGCCRedHat installs GCC for RedHat
func (d *driverMgr) installGCCRedHat(ctx context.Context, majorVersion int) (string, string, error) {
	log := logr.FromContextOrDiscard(ctx)
	toolsetPackage := fmt.Sprintf("gcc-toolset-%d", majorVersion)

	log.V(1).Info("Checking for gcc-toolset availability", "package", toolsetPackage)

	// Check if gcc-toolset is available
	_, _, err := d.cmd.RunCommand(ctx, dnfCmd, "list", "available", toolsetPackage)
	if err == nil {
		// gcc-toolset version is available
		kernelGCCVer := fmt.Sprintf("gcc-toolset-%d-gcc", majorVersion)
		log.V(1).Info("Installing gcc-toolset for RedHat", "package", toolsetPackage)
		_, _, err = d.cmd.RunCommand(ctx, dnfCmd, dnfFlagQuiet, dnfFlagYes, "install", toolsetPackage)
		if err != nil {
			return "", "", fmt.Errorf("failed to install %s: %w", toolsetPackage, err)
		}
		gccBinary := fmt.Sprintf("/opt/rh/gcc-toolset-%d/root/usr/bin/gcc", majorVersion)
		return gccBinary, kernelGCCVer, nil
	}

	// Fall back to default gcc package
	log.V(1).Info("gcc-toolset not available, using default gcc package")
	kernelGCCVer := "gcc"
	_, _, err = d.cmd.RunCommand(ctx, dnfCmd, dnfFlagQuiet, dnfFlagYes, "install", "gcc")
	if err != nil {
		return "", "", fmt.Errorf("failed to install gcc: %w", err)
	}
	gccBinary := "/usr/bin/gcc"
	return gccBinary, kernelGCCVer, nil
}

// setupGCCAlternatives sets up GCC alternatives
func (d *driverMgr) setupGCCAlternatives(ctx context.Context, gccBinary, kernelGCCVer string) error {
	log := logr.FromContextOrDiscard(ctx)
	altGCCPrio := 200

	log.V(1).Info("Setting up GCC alternatives", "gcc_binary", gccBinary, "priority", altGCCPrio)
	_, _, err := d.cmd.RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", gccBinary, strconv.Itoa(altGCCPrio))
	if err != nil {
		return fmt.Errorf("failed to set up GCC alternatives: %w", err)
	}

	log.Info("Set GCC for driver compilation, matching kernel compiled version", "version", kernelGCCVer)
	return nil
}

// extractGCCVersion extracts GCC version from /proc/version string
func (d *driverMgr) extractGCCVersion(procVersion string) (string, error) {
	// Try multiple regex patterns to match different GCC version formats
	patterns := []string{
		// Pattern 1: gcc followed by version directly (e.g., "gcc 11.5.0")
		`(?i)gcc[^0-9]*([0-9]+\.[0-9]+\.[0-9]+)`,
		// Pattern 2: gcc followed by major version, then look for full version elsewhere (e.g., "gcc-13" followed by "13.2.0")
		`(?i)gcc-?([0-9]+).*?([0-9]+\.[0-9]+\.[0-9]+)`,
		// Pattern 3: Look for version pattern after gcc with more flexible matching
		`(?i)gcc.*?([0-9]+\.[0-9]+\.[0-9]+)`,
	}

	for i, pattern := range patterns {
		re := regexp.MustCompile(pattern)
		matches := re.FindStringSubmatch(procVersion)

		if len(matches) >= 2 {
			// For pattern 2, we want the full version (matches[2]), not just the major version
			if i == 1 && len(matches) >= 3 {
				return matches[2], nil
			}
			return matches[1], nil
		}
	}

	return "", fmt.Errorf("no GCC version found in /proc/version")
}

// extractMajorVersion extracts the major version number from a version string like "11.5.0"
func (d *driverMgr) extractMajorVersion(version string) (int, error) {
	parts := strings.Split(version, ".")
	if len(parts) == 0 {
		return 0, fmt.Errorf("invalid version format: %s", version)
	}

	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, fmt.Errorf("failed to parse major version from %s: %w", version, err)
	}

	return major, nil
}

// generateOfedModulesBlacklist creates a blacklist file for OFED modules to prevent
// inbox or host OFED driver loading. This function writes module blacklist entries
// to the configured blacklist file.
func (d *driverMgr) generateOfedModulesBlacklist(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)
	log.V(1).Info("Generating OFED modules blacklist")

	// Create the blacklist file
	file, err := d.os.Create(d.cfg.OfedBlacklistModulesFile)
	if err != nil {
		log.Error(err, "Failed to create blacklist file", "file", d.cfg.OfedBlacklistModulesFile)
		return fmt.Errorf("failed to create blacklist file %s: %w", d.cfg.OfedBlacklistModulesFile, err)
	}
	defer file.Close()

	// Build the entire content first
	var content strings.Builder
	content.WriteString("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading\n\n")

	// Add blacklist entries for each module
	for _, module := range d.cfg.OfedBlacklistModules {
		module = strings.TrimSpace(module)
		if module == "" {
			continue
		}
		fmt.Fprintf(&content, "blacklist %s\n", module)
		log.V(2).Info("Added module to blacklist", "module", module)
	}

	if d.cfg.UnloadThirdPartyRdmaModules {
		content.WriteString("\n# blacklist third-party RDMA modules to prevent reload conflicts\n")
		for _, module := range d.cfg.ThirdPartyRDMAModules {
			fmt.Fprintf(&content, "blacklist %s\n", module)
			log.V(2).Info("Added third-party RDMA module to blacklist", "module", module)
		}
	}

	if len(d.cfg.Mlx5AuxiliaryModules) > 0 {
		content.WriteString("\n# blacklist mlx5 auxiliary modules to prevent reload races\n")
		for _, module := range d.cfg.Mlx5AuxiliaryModules {
			module = strings.TrimSpace(module)
			if module == "" {
				continue
			}
			fmt.Fprintf(&content, "blacklist %s\n", module)
			log.V(2).Info("Added mlx5 auxiliary module to blacklist", "module", module)
		}
	}

	// Write all content at once
	if _, err := file.WriteString(content.String()); err != nil {
		log.Error(err, "Failed to write blacklist content to file")
		return fmt.Errorf("failed to write blacklist content to file: %w", err)
	}

	log.Info("Successfully generated OFED modules blacklist", "file", d.cfg.OfedBlacklistModulesFile,
		"ofedModules", d.cfg.OfedBlacklistModules, "unloadThirdPartyRdma", d.cfg.UnloadThirdPartyRdmaModules)
	return nil
}

// removeOfedModulesBlacklist removes the OFED modules blacklist file from the host.
// This function is typically called during cleanup or when the blacklist is no longer needed.
func (d *driverMgr) removeOfedModulesBlacklist(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)
	log.V(1).Info("Removing OFED modules blacklist file")

	// Check if file exists before attempting to remove
	if _, err := d.os.Stat(d.cfg.OfedBlacklistModulesFile); os.IsNotExist(err) {
		log.V(1).Info("Blacklist file does not exist, nothing to remove", "file", d.cfg.OfedBlacklistModulesFile)
		return nil
	}

	// Remove the blacklist file
	if err := d.os.RemoveAll(d.cfg.OfedBlacklistModulesFile); err != nil {
		log.Error(err, "Failed to remove blacklist file", "file", d.cfg.OfedBlacklistModulesFile)
		return fmt.Errorf("failed to remove blacklist file %s: %w", d.cfg.OfedBlacklistModulesFile, err)
	}

	log.Info("Successfully removed OFED modules blacklist file", "file", d.cfg.OfedBlacklistModulesFile)
	return nil
}

// currentBuildConfigFingerprint returns a canonical string representing the build-affecting
// configuration. If any of these values change between builds, the cached inventory must be
// discarded so that the driver is rebuilt with the new flags.
func (d *driverMgr) currentBuildConfigFingerprint() string {
	return fmt.Sprintf("ENABLE_NFSRDMA=%v\nAPPEND_DRIVER_BUILD_FLAGS=%s",
		d.cfg.EnableNfsRdma, d.cfg.AppendDriverBuildFlags)
}

// checkDriverInventory checks if driver inventory exists and validates checksums
func (d *driverMgr) checkDriverInventory(ctx context.Context, kernelVersion string) (bool, string, error) {
	log := logr.FromContextOrDiscard(ctx)

	// If no inventory path is set, always build
	if d.cfg.NvidiaNicDriversInventoryPath == "" {
		inventoryPath := fmt.Sprintf("/tmp/nvidia_nic_driver_%s", time.Now().Format("02-01-2006_15-04-05"))
		return true, inventoryPath, nil
	}

	// Check if inventory directory exists
	inventoryPath := filepath.Join(d.cfg.NvidiaNicDriversInventoryPath, kernelVersion, d.cfg.NvidiaNicDriverVer)
	checksumPath := filepath.Join(d.cfg.NvidiaNicDriversInventoryPath, kernelVersion, d.cfg.NvidiaNicDriverVer+".checksum")
	buildConfigPath := filepath.Join(d.cfg.NvidiaNicDriversInventoryPath, kernelVersion, d.cfg.NvidiaNicDriverVer+".buildconfig")

	// Check if inventory directory exists
	if _, err := d.os.Stat(inventoryPath); os.IsNotExist(err) {
		log.V(1).Info("Driver inventory directory does not exist, will build", "path", inventoryPath)
		return true, inventoryPath, nil
	} else if err != nil {
		return false, "", fmt.Errorf("failed to check inventory directory: %w", err)
	}

	// Check if checksum file exists
	if _, err := d.os.Stat(checksumPath); os.IsNotExist(err) {
		log.V(1).Info("No checksum file found, will rebuild", "path", checksumPath)
		return true, inventoryPath, nil
	} else if err != nil {
		return false, "", fmt.Errorf("failed to check checksum file: %w", err)
	}

	// Read stored checksum
	storedChecksum, err := d.os.ReadFile(checksumPath)
	if err != nil {
		log.V(1).Info("Failed to read stored checksum, will rebuild", "error", err)
		return true, inventoryPath, nil
	}

	// Calculate current checksum
	currentChecksum, err := d.calculateDriverInventoryChecksum(ctx, inventoryPath)
	if err != nil {
		log.V(1).Info("Failed to calculate current checksum, will rebuild", "error", err)
		return true, inventoryPath, nil
	}

	// Compare package checksums
	if strings.TrimSpace(string(storedChecksum)) != currentChecksum {
		log.V(1).Info("Checksums do not match, will rebuild", "stored", strings.TrimSpace(string(storedChecksum)), "current", currentChecksum)
		return true, inventoryPath, nil
	}

	// Package checksums match; now verify the build config fingerprint to detect
	// configuration drift (e.g. ENABLE_NFSRDMA toggled) that requires a rebuild
	// even though the cached packages are intact.
	if _, err := d.os.Stat(buildConfigPath); os.IsNotExist(err) {
		// No .buildconfig file means the cache was created by an older version of
		// this entrypoint that did not record build flags. Treat as a cache miss so
		// that the driver is rebuilt with the current, known-correct flags.
		log.V(1).Info("No build config fingerprint found, will rebuild to ensure config correctness",
			"path", buildConfigPath)
		return true, inventoryPath, nil
	} else if err != nil {
		return false, "", fmt.Errorf("failed to check build config file: %w", err)
	}

	storedConfig, err := d.os.ReadFile(buildConfigPath)
	if err != nil {
		log.V(1).Info("Failed to read build config fingerprint, will rebuild", "error", err)
		return true, inventoryPath, nil
	}

	currentConfig := d.currentBuildConfigFingerprint()
	if strings.TrimSpace(string(storedConfig)) != currentConfig {
		log.Info("Build config has changed since last build, invalidating cache and rebuilding",
			"stored", strings.TrimSpace(string(storedConfig)),
			"current", currentConfig)
		return true, inventoryPath, nil
	}

	log.V(1).Info("Checksums and build config match, skipping build", "checksum", currentChecksum)
	return false, inventoryPath, nil
}

// createInventoryDirectory creates the inventory directory
func (d *driverMgr) createInventoryDirectory(ctx context.Context, inventoryPath string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Creating inventory directory", "path", inventoryPath)
	_, _, err := d.cmd.RunCommand(ctx, "mkdir", "-p", inventoryPath)
	if err != nil {
		return fmt.Errorf("failed to create inventory directory %s: %w", inventoryPath, err)
	}

	return nil
}

// installPrerequisitesForOS installs OS-specific prerequisites
func (d *driverMgr) installPrerequisitesForOS(ctx context.Context, osType, kernelVersion string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Installing prerequisites", "os", osType, "kernel", kernelVersion)

	switch osType {
	case constants.OSTypeUbuntu:
		return d.installUbuntuPrerequisites(ctx, kernelVersion)
	case constants.OSTypeSLES:
		return d.installSLESPrerequisites(ctx, kernelVersion)
	case constants.OSTypeRedHat:
		return d.installRedHatPrerequisites(ctx, kernelVersion)
	default:
		return fmt.Errorf("unsupported OS type: %s", osType)
	}
}

// installUbuntuPrerequisites installs Ubuntu-specific prerequisites
func (d *driverMgr) installUbuntuPrerequisites(ctx context.Context, kernelVersion string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Installing Ubuntu prerequisites", "kernel", kernelVersion)

	// Check if this is an RT (realtime) kernel
	if strings.Contains(kernelVersion, "realtime") {
		log.V(1).Info("RT kernel identified, copying APT configuration from host")

		// Copy APT configuration from host for RT kernels
		_, _, err := d.cmd.RunCommand(ctx, "cp", "-r", "/host/etc/apt/*", "/etc/apt/")
		if err != nil {
			return fmt.Errorf("failed to copy APT configuration from host: %w", err)
		}
	}

	// Update package list
	_, _, err := d.cmd.RunCommand(ctx, "apt-get", "update")
	if err != nil {
		return fmt.Errorf("failed to update apt packages: %w", err)
	}

	// Install pkg-config and kernel headers
	_, _, err = d.cmd.RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-"+kernelVersion)
	if err != nil {
		return fmt.Errorf("failed to install Ubuntu prerequisites: %w", err)
	}

	return nil
}

// installSLESPrerequisites installs SLES-specific prerequisites
func (d *driverMgr) installSLESPrerequisites(ctx context.Context, kernelVersion string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Installing SLES prerequisites", "kernel", kernelVersion)

	// Clean kernel version for SLES
	cleanedKernelVer := strings.TrimSuffix(kernelVersion, "-default")

	// Install kernel development package
	if err := d.zypperInstall(ctx, "kernel-default-devel="+cleanedKernelVer); err != nil {
		return fmt.Errorf("failed to install SLES prerequisites: %w", err)
	}

	return nil
}

// installRedHatPrerequisites installs RedHat-specific prerequisites
func (d *driverMgr) installRedHatPrerequisites(ctx context.Context, kernelVersion string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Installing RedHat prerequisites", "kernel", kernelVersion)

	// Get RedHat version information
	versionInfo, err := d.host.GetRedHatVersionInfo(ctx)
	if err != nil {
		return fmt.Errorf("failed to get RedHat version info: %w", err)
	}

	// Enable EUS repositories for supported versions
	d.setupEUSRepositories(ctx, versionInfo)

	// Install kernel packages based on kernel type
	if err := d.installKernelPackages(ctx, kernelVersion, versionInfo); err != nil {
		return fmt.Errorf("failed to install kernel packages: %w", err)
	}

	// Install additional dependencies
	if err := d.installRedHatDependencies(ctx, versionInfo); err != nil {
		return fmt.Errorf("failed to install RedHat dependencies: %w", err)
	}

	return nil
}

// ensureSLESAdditionalModules makes the Development Tools module available to zypper on
// SLES, unless the user already chose a value for ADDITIONAL_MODULES. doca-kernel-support
// installs kernel-syms=<kernel version> and fails without it. An explicitly empty value is
// respected, so it works as an opt-out. A non-empty value that leaves the module out is
// kept too, with a warning, because the build is then likely to fail. The variable reaches
// zypper and doca-kernel-support because commands inherit the process environment.
func ensureSLESAdditionalModules(ctx context.Context, osType string) error {
	if osType != constants.OSTypeSLES {
		return nil
	}
	log := logr.FromContextOrDiscard(ctx)
	if value, set := os.LookupEnv(slesAdditionalModulesEnv); set {
		log.V(1).Info("Using ADDITIONAL_MODULES from the environment", "value", value)
		if strings.TrimSpace(value) != "" && !slesModulesInclude(value, slesDefaultAdditionalModules) {
			log.Info("Warning: ADDITIONAL_MODULES does not include "+slesDefaultAdditionalModules+
				", which provides the kernel-syms package doca-kernel-support installs; "+
				"the driver build may fail", "value", value)
		}
		return nil
	}
	log.Info("ADDITIONAL_MODULES is not set, enabling the module that provides kernel-syms",
		"value", slesDefaultAdditionalModules)
	if err := os.Setenv(slesAdditionalModulesEnv, slesDefaultAdditionalModules); err != nil {
		return fmt.Errorf("failed to set %s: %w", slesAdditionalModulesEnv, err)
	}
	return nil
}

// slesModulesInclude reports whether a comma-separated ADDITIONAL_MODULES value names module.
func slesModulesInclude(value, module string) bool {
	for _, name := range strings.Split(value, ",") {
		if strings.TrimSpace(name) == module {
			return true
		}
	}
	return false
}

// buildDriverWithDocaKernelSupport builds the kernel modules with NVIDIA's
// doca-kernel-support, the supported replacement for install.pl from DOCA 3.6.
//
// Two things differ from install.pl and shape this function. The tool has no
// --without-<pkg>: components are excluded by omitting their sources from the archive,
// which stageDriverArchive assembles per build. And it does not build mlnx-tools at all,
// so that is built separately afterwards to keep the produced package set unchanged.
func (d *driverMgr) buildDriverWithDocaKernelSupport(ctx context.Context, driverPath, kernelVersion, osType string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Building driver with doca-kernel-support",
		"source", driverPath, "kernel", kernelVersion, "os", osType)

	d.warnUnsupportedAppendFlags(ctx)

	if err := ensureSLESAdditionalModules(ctx, osType); err != nil {
		return err
	}

	// On RedHat /etc/os-release is not merely cosmetic: the tool's get_distro turns it into
	// DISTRO, which selects the KMP dist tag, gates --with-gds, and decides component
	// availability via is_rpm_built. install.pl was told the answer explicitly with
	// --distro; the tool has no such flag, so the file is what has to be corrected.
	//
	// SLES is excluded because its version metadata does not come from
	// GetRedHatVersionInfo. It is left as the image reports it: there the distro only
	// feeds the .sles15spN dist tag on the package names, while whether KMP packages are
	// built depends on the kernel name alone (default-flavor kernels only).
	if osType == constants.OSTypeRedHat {
		restore, err := d.alignOsReleaseWithHost(ctx, kernelVersion)
		if err != nil {
			return err
		}
		defer restore()
	}

	if err := d.os.RemoveAll(docaBuildStagingDir); err != nil {
		return fmt.Errorf("failed to clean build staging directory: %w", err)
	}
	if err := d.os.MkdirAll(docaBuildStagingDir, 0o755); err != nil {
		return fmt.Errorf("failed to create build staging directory: %w", err)
	}

	archive, err := d.stageDriverArchive(ctx, driverPath, osType, docaStagedSourceArchive)
	if err != nil {
		return err
	}

	// --dirty preserves packages/<kver>/<component>/. Without it the tool deletes the loose
	// packages and leaves only the doca-kernel-repo wrapper, which would then have to be
	// unpacked again before installDriver could use it.
	args := make([]string, 0, 6)
	args = append(args, "--verbose", "--dirty")
	args = append(args, docaKernelTargetArgs(osType, kernelVersion)...)
	args = append(args, "--tarfile", archive)
	stdout, stderr, err := d.cmd.RunCommand(ctx, doca.KernelSupportBin, args...)
	//nolint:errcheck // best-effort cleanup of a temporary archive
	defer d.os.RemoveAll(archive)

	// Parse the working directory before checking err: it is chosen by mktemp and only
	// reported on stdout, and a failed run still leaves logs worth removing.
	topDir := doca.ParseTopDir(stdout)
	if topDir != "" {
		defer func() {
			if rmErr := d.os.RemoveAll(topDir); rmErr != nil {
				log.V(1).Info("Failed to clean doca-kernel-support work directory",
					"path", topDir, "error", rmErr)
			}
		}()
	}

	if err != nil {
		// The work directory, and the build logs in it, are removed on return, so what the
		// tool printed is the only record of why it failed. Log it at the default level.
		log.Info("doca-kernel-support failed, last lines of its output",
			"stdout", doca.Tail(stdout, docaFailureLogLines), "stderr", doca.Tail(stderr, docaFailureLogLines))
		return fmt.Errorf("doca-kernel-support failed to build driver: %w", err)
	}
	if topDir == "" {
		return fmt.Errorf("could not determine doca-kernel-support work directory from its output")
	}

	harvest := doca.HarvestScript(
		doca.PackagesDir(topDir, kernelVersion), docaPackageFormat(osType), docaBuildStagingDir)

	if _, _, err := d.cmd.RunCommand(ctx, "sh", "-c", harvest); err != nil {
		return fmt.Errorf("failed to collect packages built by doca-kernel-support: %w", err)
	}

	if err := d.buildMlnxTools(ctx, driverPath, osType, docaBuildStagingDir); err != nil {
		return fmt.Errorf("failed to build mlnx-tools: %w", err)
	}

	log.Info("Driver build completed successfully")
	return nil
}

// stageDriverArchive assembles the source archive for this build at archivePath and
// returns it.
//
// doca-kernel-support takes an archive (--tarfile), not an extracted tree, and has no
// --without-<pkg>: it builds every component it finds sources for and merely skips the
// ones it does not. Component selection therefore means handing it an archive that
// contains only what this build wants, which is why the archive is assembled here rather
// than baked into the image — ENABLE_NFSRDMA is a runtime setting and may differ between
// restarts of the same image.
//
// The destination is a parameter because DTK builds elsewhere: the archive has to land on
// the shared volume for the sidecar, but the component selection it encodes is only known
// here, in the container that holds the configuration.
func (d *driverMgr) stageDriverArchive(ctx context.Context, driverPath, osType, archivePath string,
) (string, error) {
	log := logr.FromContextOrDiscard(ctx)

	selected := d.selectedDriverComponents(osType)
	log.V(1).Info("Assembling driver source archive", "components", selected, "os", osType)

	excludes := make([]string, 0, len(docaExcludableComponents))
	for _, component := range docaExcludableComponents {
		if !slices.Contains(selected, component) {
			excludes = append(excludes, docaSourceExcludeArg(osType, component))
		}
	}

	// --exclude is positional in tar: it only affects operands that follow it, so the
	// excludes have to precede -C and the directory being archived.
	args := make([]string, 0, 6+len(excludes))
	args = append(args, "czf", archivePath)
	args = append(args, excludes...)
	args = append(args, docaSourceTransformArg(driverPath))
	args = append(args, "-C", filepath.Dir(driverPath), filepath.Base(driverPath))

	if _, _, err := d.cmd.RunCommand(ctx, "tar", args...); err != nil {
		return "", fmt.Errorf("failed to assemble driver source archive: %w", err)
	}

	return archivePath, nil
}

// docaSourceTransformArg returns the tar --transform expression that renames the top-level
// directory of the driver sources to the DOCA_KERNEL_SRC-<version> form doca-kernel-support
// insists on.
//
// The tool derives its notion of the DOCA version purely from that directory name. The
// version only labels the doca-kernel-repo wrapper package, which is discarded in favor of
// the loose packages (the tool is run with --dirty), so the version of the extracted tree,
// the part of its name after MLNX_OFED_SRC-, is good enough and needs no inspection of the
// source packages.
func docaSourceTransformArg(driverPath string) string {
	base := filepath.Base(driverPath)
	version := strings.TrimPrefix(base, ofedSourceDirPrefix)
	return fmt.Sprintf("--transform=s,^%s,%s%s,", regexp.QuoteMeta(base), docaSourceDirPrefix, version)
}

// selectedDriverComponents returns the kernel components doca-kernel-support should build.
// This mirrors the exclusions the install.pl invocation used to pass: iser, isert, srp,
// knem, kernel-mft, mlnx-rdma-rxe and xpmem were always excluded, while mlnx-nfsrdma and
// mlnx-nvme followed ENABLE_NFSRDMA.
//
// mlnx-tools is absent on purpose: doca-kernel-support cannot build it, so buildMlnxTools
// handles it separately.
func (d *driverMgr) selectedDriverComponents(osType string) []string {
	components := []string{docaBaseComponent(osType)}
	if d.cfg.EnableNfsRdma {
		components = append(components, "mlnx-nfsrdma", "mlnx-nvme")
	}
	return components
}

// buildMlnxTools builds the mlnx-tools package, which doca-kernel-support does not know
// about even though install.pl produced it (it was requested with --with-mlnx-tools). It
// is userspace-only, so building it straight from the source in the archive is enough; no
// kernel version is involved, which is why the result is identical on every kernel.
//
// It matters more than its size suggests: mlnxofedctl ships here, and the
// restore-on-termination path runs it.
//
// destDir receives the finished package. Being userspace-only is what lets the DTK path
// build it in the driver container and send it straight to the inventory, rather than in
// the sidecar alongside the kernel modules.
func (d *driverMgr) buildMlnxTools(ctx context.Context, driverPath, osType, destDir string) error {
	log := logr.FromContextOrDiscard(ctx)

	buildDir := filepath.Join(docaBuildStagingDir, ".mlnx-tools-build")
	if err := d.os.MkdirAll(buildDir, 0o755); err != nil {
		return fmt.Errorf("failed to create mlnx-tools build directory: %w", err)
	}
	defer func() {
		if err := d.os.RemoveAll(buildDir); err != nil {
			log.V(1).Info("Failed to clean mlnx-tools build directory", "error", err)
		}
	}()

	format := docaPackageFormat(osType)
	var script string
	if osType == constants.OSTypeUbuntu {
		// The source tarball unpacks to mlnx-tools-<version>/ carrying its own debian/
		// dir. dpkg-buildpackage writes the .deb to the parent, i.e. buildDir.
		script = fmt.Sprintf(`set -e
src=$(ls %[1]s/SOURCES/mlnx-tools_*.orig.t* 2>/dev/null | head -1)
[ -n "$src" ] || { echo "no mlnx-tools source in %[1]s/SOURCES" >&2; exit 1; }
tar xf "$src" -C %[2]s
cd %[2]s/mlnx-tools-*
dpkg-buildpackage -us -uc -b
`, driverPath, buildDir)
	} else {
		// --rebuild on the source RPM: no kernel defines needed, and _rpmdir puts the
		// binary package flat in buildDir rather than under an arch subdirectory.
		script = fmt.Sprintf(`set -e
srpm=$(ls %[1]s/SRPMS/mlnx-tools-[0-9]*.src.rpm 2>/dev/null | head -1)
[ -n "$srpm" ] || { echo "no mlnx-tools source in %[1]s/SRPMS" >&2; exit 1; }
rpmbuild --rebuild --define "_topdir %[2]s" --define "_rpmdir %[2]s" \
    --define "_build_name_fmt %%%%{NAME}-%%%%{VERSION}-%%%%{RELEASE}.%%%%{ARCH}.rpm" "$srpm"
`, driverPath, buildDir)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "sh", "-c", script); err != nil {
		return fmt.Errorf("failed to build mlnx-tools: %w", err)
	}

	// Move the results up out of the scratch directory before it is removed. Source
	// packages are filtered out: only binaries belong in the inventory.
	if _, _, err := d.cmd.RunCommand(ctx, "sh", "-c",
		fmt.Sprintf("mv %s/mlnx-tools*.%s %s/", buildDir, format, destDir)); err != nil {
		return fmt.Errorf("failed to collect mlnx-tools package: %w", err)
	}

	log.V(1).Info("mlnx-tools built successfully")
	return nil
}

// warnUnsupportedAppendFlags reports user-supplied build flags that cannot be honored.
//
// APPEND_DRIVER_BUILD_FLAGS is a public knob whose accepted values are install.pl flags,
// a vocabulary doca-kernel-support does not share. Passing them through would make it
// reject the whole invocation, so they are dropped — but named individually in the log,
// because a stale override that silently changes nothing is worse than one that complains.
//
// ENABLE_NFSRDMA is deliberately not reported here: it is still honored, by way of
// selectedDriverComponents.
func (d *driverMgr) warnUnsupportedAppendFlags(ctx context.Context) {
	log := logr.FromContextOrDiscard(ctx)

	for _, flag := range strings.Fields(d.cfg.AppendDriverBuildFlags) {
		log.Info("Ignoring APPEND_DRIVER_BUILD_FLAGS entry: it is install.pl syntax, which "+
			"doca-kernel-support does not accept. Component selection is driven by "+
			"ENABLE_NFSRDMA instead.", "flag", flag)
	}
}

// docaFailureLogLines is how much of a failed doca-kernel-support run is logged.
const docaFailureLogLines = 60

const (
	packageFormatDeb = "deb"
	packageFormatRPM = "rpm"
)

// docaPackageFormat returns the package extension doca-kernel-support produces, which is
// also the $FORMAT it globs its own output with.
func docaPackageFormat(osType string) string {
	if osType == constants.OSTypeUbuntu {
		return packageFormatDeb
	}
	return packageFormatRPM
}

// docaKernelTargetArgs selects how the target kernel is named to doca-kernel-support.
//
// -k/--kernel is enough on Debian and SLES, where the headers package (linux-headers,
// kernel-default-devel) owns /lib/modules/<ver>/build. On EL that symlink belongs to the
// kernel package itself, which a build container never installs, while kernel-devel
// provides only /usr/src/kernels/<ver>
// — so -k fails there with "Could not determine kernel version from source directory" and
// the source directory has to be named instead.
//
// The short -s is deliberate: the tool's getopt spec declares "kernel-source" without a
// trailing colon, so the long form is parsed as taking no argument and would swallow the
// following option as its value.
func docaKernelTargetArgs(osType, kernelVersion string) []string {
	if osType == constants.OSTypeUbuntu || osType == constants.OSTypeSLES {
		return []string{"--kernel", kernelVersion}
	}
	return []string{"-s", filepath.Join("/usr/src/kernels", kernelVersion)}
}

// alignOsReleaseWithHost rewrites the container's /etc/os-release ID and VERSION_ID to the
// host's, and returns a function that puts the original back.
//
// This preserves what install.pl was told explicitly via --distro rhel<version>: the host
// is the authority on the target distro, not the image. The two genuinely can disagree —
// a rhel9.6 image is buildable and runnable on a 9.8 node — and doca-kernel-support reads
// only /etc/os-release, in a subshell, with no flag or environment override.
//
// ID is deliberately left as the image found it. Every base image on this path is
// RHEL-derived and already reports "rhel", which is what the tool's distro matching wants;
// the host's own ID may be "rhcos", which matches nothing.
func (d *driverMgr) alignOsReleaseWithHost(ctx context.Context, kernelVersion string) (func(), error) {
	log := logr.FromContextOrDiscard(ctx)

	versionInfo, err := d.host.GetRedHatVersionInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get host version info for driver build: %w", err)
	}
	version := redHatDistroVersion(versionInfo, kernelVersion)
	if version == "" {
		return nil, fmt.Errorf("could not determine host distro version for driver build")
	}

	original, err := d.os.ReadFile(osReleasePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", osReleasePath, err)
	}

	updated := setOsReleaseKey(string(original), "VERSION_ID", version)
	if err := d.os.WriteFile(osReleasePath, []byte(updated), 0o644); err != nil {
		return nil, fmt.Errorf("failed to write %s: %w", osReleasePath, err)
	}
	log.V(1).Info("Aligned os-release with host for the build", "version", version)

	return func() {
		if err := d.os.WriteFile(osReleasePath, original, 0o644); err != nil {
			log.Error(err, "Failed to restore os-release after build", "path", osReleasePath)
		}
	}, nil
}

// setOsReleaseKey replaces a key's value in os-release content, appending the key if it is
// not already present. Values are emitted quoted, which the format allows everywhere.
func setOsReleaseKey(content, key, value string) string {
	line := fmt.Sprintf("%s=%q", key, value)
	pattern := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `=.*$`)
	if pattern.MatchString(content) {
		return pattern.ReplaceAllLiteralString(content, line)
	}
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content + line + "\n"
}

// copyBuildArtifacts copies the packages doca-kernel-support built to the inventory directory.
//
// The tool does not write into the source tree, so the build step stages its output at a
// fixed path instead (docaBuildStagingDir).
func (d *driverMgr) copyBuildArtifacts(ctx context.Context, inventoryPath, osType string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Copying build artifacts", "from", docaBuildStagingDir, "to", inventoryPath)

	var packageType string
	switch osType {
	case constants.OSTypeUbuntu:
		packageType = packageFormatDeb
	case constants.OSTypeSLES, constants.OSTypeRedHat:
		packageType = packageFormatRPM
	default:
		return fmt.Errorf("unsupported OS type for artifact copying: %s", osType)
	}

	sourcePath := filepath.Join(docaBuildStagingDir, "*."+packageType)

	log.V(1).Info("Constructed source path", "sourcePath", sourcePath, "packageType", packageType)

	// Copy packages to inventory directory using shell to expand wildcards
	cpCmd := fmt.Sprintf("cp %s %s/", sourcePath, inventoryPath)
	log.V(1).Info("Executing copy command", "command", cpCmd)

	// Record what is actually there before copying: a wildcard that matches nothing makes
	// cp fail with a message that names the pattern rather than the directory contents.
	if listing, _, err := d.cmd.RunCommand(ctx, "sh", "-c",
		fmt.Sprintf("ls -la %s", filepath.Dir(sourcePath))); err != nil {
		log.V(1).Info("Failed to list build output directory", "error", err)
	} else {
		log.V(1).Info("Build output directory contents", "listing", listing)
	}

	_, _, err := d.cmd.RunCommand(ctx, "sh", "-c", cpCmd)
	if err != nil {
		return fmt.Errorf("failed to copy %s packages to inventory: %w", packageType, err)
	}

	log.V(1).Info("Build artifacts copied successfully", "type", packageType)
	return nil
}

// calculateDriverInventoryChecksum calculates MD5 checksum of driver inventory
func (d *driverMgr) calculateDriverInventoryChecksum(ctx context.Context, inventoryPath string) (string, error) {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Calculating driver inventory checksum", "path", inventoryPath)

	// Use find and md5sum to calculate checksum through shell to handle pipe
	checksumCmd := fmt.Sprintf("find %s -type f -exec md5sum {} + | md5sum", inventoryPath)
	log.V(1).Info("Executing checksum calculation", "command", checksumCmd)
	stdout, _, err := d.cmd.RunCommand(ctx, "sh", "-c", checksumCmd)
	if err != nil {
		return "", fmt.Errorf("failed to calculate checksum: %w", err)
	}

	log.V(1).Info("Checksum calculation output", "output", stdout)

	// Extract checksum from output
	parts := strings.Fields(stdout)
	if len(parts) == 0 {
		return "", fmt.Errorf("no checksum found in output")
	}

	return parts[0], nil
}

// storeBuildChecksum stores the build checksum and build config fingerprint so that
// future startups can detect both file corruption and configuration drift.
func (d *driverMgr) storeBuildChecksum(ctx context.Context, inventoryPath, kernelVersion string) error {
	log := logr.FromContextOrDiscard(ctx)

	checksumPath := filepath.Join(d.cfg.NvidiaNicDriversInventoryPath, kernelVersion, d.cfg.NvidiaNicDriverVer+".checksum")
	buildConfigPath := filepath.Join(d.cfg.NvidiaNicDriversInventoryPath, kernelVersion, d.cfg.NvidiaNicDriverVer+".buildconfig")

	// Calculate and store package checksum
	checksum, err := d.calculateDriverInventoryChecksum(ctx, inventoryPath)
	if err != nil {
		return fmt.Errorf("failed to calculate checksum: %w", err)
	}
	if err := d.os.WriteFile(checksumPath, []byte(checksum), 0o644); err != nil {
		return fmt.Errorf("failed to write checksum file: %w", err)
	}
	log.V(1).Info("Stored build checksum", "path", checksumPath, "checksum", checksum)

	// Store the build config fingerprint so cache invalidation can detect config drift
	buildConfig := d.currentBuildConfigFingerprint()
	if err := d.os.WriteFile(buildConfigPath, []byte(buildConfig), 0o644); err != nil {
		return fmt.Errorf("failed to write build config file: %w", err)
	}
	log.V(1).Info("Stored build config fingerprint", "path", buildConfigPath)

	return nil
}

// fixSourceLink fixes the /usr/src/ofa_kernel/default symlink
func (d *driverMgr) fixSourceLink(ctx context.Context, kernelVersion string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Fixing source link", "kernel", kernelVersion)

	// Check if the symlink exists and points to the correct location
	targetPath := "/usr/src/ofa_kernel/default"
	expectedTarget := filepath.Join("/usr/src/ofa_kernel", d.getArchitecture(ctx), kernelVersion)

	// Read current symlink target
	linkTarget, err := d.os.Readlink(targetPath)
	if err != nil {
		log.V(1).Info("Source link does not exist or is not a symlink", "error", err)
		return nil
	}

	// Check if it's an absolute path and points to the correct location
	if strings.HasPrefix(linkTarget, "/") && linkTarget != expectedTarget {
		// Update the symlink
		_, _, err = d.cmd.RunCommand(ctx, "ln", "-snf", expectedTarget, targetPath)
		if err != nil {
			return fmt.Errorf("failed to update source link: %w", err)
		}
		log.V(1).Info("Updated source link", "from", linkTarget, "to", expectedTarget)
	}

	return nil
}

// getArchitecture returns the system architecture
func (d *driverMgr) getArchitecture(ctx context.Context) string {
	// Execute uname -m to get the machine architecture
	// This matches the bash script: ARCH=$(uname -m)
	output, _, err := d.cmd.RunCommand(ctx, "uname", "-m")
	if err != nil {
		// Fallback to x86_64 if uname fails
		return "x86_64"
	}

	// Trim whitespace and return the architecture
	return strings.TrimSpace(output)
}

// installDriver installs the driver packages from the inventory directory
func (d *driverMgr) installDriver(ctx context.Context, inventoryPath, kernelVersion, osType string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Installing driver packages", "path", inventoryPath, "kernel", kernelVersion, "os", osType)

	// Prevent depmod from giving a WARNING about missing files during installation
	kernelModulesDir := filepath.Join("/lib/modules", kernelVersion)
	if _, err := d.os.Stat(kernelModulesDir); os.IsNotExist(err) {
		log.V(1).Info("Creating kernel modules directory", "path", kernelModulesDir)
		_, _, err := d.cmd.RunCommand(ctx, "mkdir", "-p", kernelModulesDir)
		if err != nil {
			return fmt.Errorf("failed to create kernel modules directory: %w", err)
		}
	}

	// Create required files to prevent depmod warnings
	modulesOrderPath := filepath.Join(kernelModulesDir, "modules.order")
	modulesBuiltinPath := filepath.Join(kernelModulesDir, "modules.builtin")

	log.V(1).Info("Creating modules.order and modules.builtin files")
	_, _, err := d.cmd.RunCommand(ctx, "touch", modulesOrderPath)
	if err != nil {
		return fmt.Errorf("failed to create modules.order file: %w", err)
	}

	_, _, err = d.cmd.RunCommand(ctx, "touch", modulesBuiltinPath)
	if err != nil {
		return fmt.Errorf("failed to create modules.builtin file: %w", err)
	}

	// Install packages based on OS type
	switch osType {
	case constants.OSTypeUbuntu:
		return d.installUbuntuDriver(ctx, inventoryPath, kernelVersion)
	case constants.OSTypeSLES, constants.OSTypeRedHat, constants.OSTypeOpenShift:
		return d.installRedHatDriver(ctx, inventoryPath, kernelVersion, osType)
	default:
		return fmt.Errorf("unsupported OS type for driver installation: %s", osType)
	}
}

// installUbuntuDriver installs driver packages on Ubuntu
func (d *driverMgr) installUbuntuDriver(ctx context.Context, inventoryPath, kernelVersion string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Installing Ubuntu driver packages", "path", inventoryPath)

	// Try to install linux-modules-extra package if available
	modulesExtraPkg := fmt.Sprintf("linux-modules-extra-%s", kernelVersion)
	log.V(1).Info("Attempting to install modules extra package", "package", modulesExtraPkg)

	// Update package list and try to install modules-extra package
	_, _, err := d.cmd.RunCommand(ctx, "apt-get", "update")
	if err != nil {
		log.V(1).Info("Failed to update apt packages, continuing", "error", err)
	}

	// Check if the package exists and install it if available
	cmdStr := fmt.Sprintf("LC_ALL=C apt-cache show %s | grep %s && apt-get install -y %s || true",
		modulesExtraPkg, modulesExtraPkg, modulesExtraPkg)
	_, _, err = d.cmd.RunCommand(ctx, "sh", "-c", cmdStr)
	if err != nil {
		log.V(1).Info("Failed to install modules extra package, continuing", "error", err)
	}

	// Install driver packages using shell to expand wildcards
	installCmd := fmt.Sprintf("apt-get install -y %s/*.deb", inventoryPath)
	_, _, err = d.cmd.RunCommand(ctx, "sh", "-c", installCmd)
	if err != nil {
		return fmt.Errorf("failed to install Ubuntu driver packages: %w", err)
	}

	// Run depmod to introduce installed kernel modules
	_, _, err = d.cmd.RunCommand(ctx, "depmod", kernelVersion)
	if err != nil {
		return fmt.Errorf("failed to run depmod: %w", err)
	}

	log.V(1).Info("Ubuntu driver packages installed successfully")
	return nil
}

// installRedHatDriver installs driver packages on RedHat-based systems
func (d *driverMgr) installRedHatDriver(ctx context.Context, inventoryPath, kernelVersion, osType string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Installing RedHat driver packages", "path", inventoryPath)

	// Install driver packages using rpm
	_, _, err := d.cmd.RunCommand(ctx, "rpm", "-ivh", "--replacepkgs", "--nodeps", filepath.Join(inventoryPath, "*.rpm"))
	if err != nil {
		return fmt.Errorf("failed to install RedHat driver packages: %w", err)
	}

	if err := d.ensureRedHatHostModuleTree(ctx, kernelVersion, osType); err != nil {
		return err
	}

	// Run depmod to introduce installed kernel modules
	_, _, err = d.cmd.RunCommand(ctx, "depmod", kernelVersion)
	if err != nil {
		return fmt.Errorf("failed to run depmod: %w", err)
	}

	log.V(1).Info("RedHat driver packages installed successfully")
	return nil
}

// ensureRedHatHostModuleTree moves OFED kernel modules to the host module tree
// on RHEL nodes. Kernel modules are host state, and resolving the OFED tree
// through /host also gives SELinux-enforcing nodes a labelable module path.
func (d *driverMgr) ensureRedHatHostModuleTree(ctx context.Context, kernelVersion, osType string) error {
	log := logr.FromContextOrDiscard(ctx)

	if osType != constants.OSTypeRedHat {
		return nil
	}

	ofedTree := filepath.Join("/lib/modules", kernelVersion, "extra", "mlnx-ofa_kernel")
	hostModulesDir := filepath.Join("/host/lib/modules", kernelVersion)
	hostExtraDir := filepath.Join(hostModulesDir, "extra")
	hostOfedTree := filepath.Join(hostExtraDir, "mlnx-ofa_kernel")

	if _, err := d.os.Stat(ofedTree); err != nil {
		if _, hostErr := d.os.Stat(hostOfedTree); hostErr == nil {
			log.V(1).Info("Container OFED module tree missing, restoring host module tree symlink", "path", ofedTree, "target", hostOfedTree)
			return d.linkContainerOFEDTree(ctx, ofedTree, hostOfedTree)
		}
		log.V(1).Info("OFED module tree not found, skipping host module tree setup", "path", ofedTree, "error", err)
		return nil
	}

	if _, err := d.os.Stat(hostModulesDir); err != nil {
		log.V(1).Info("Host kernel module directory not found, skipping host module tree setup", "path", hostModulesDir, "error", err)
		return nil
	}

	stdout, _, err := d.cmd.RunCommand(ctx, "readlink", "-f", ofedTree)
	if err == nil && strings.TrimSpace(stdout) == hostOfedTree {
		log.V(1).Info("OFED module tree already points to host module tree", "path", ofedTree, "target", hostOfedTree)
		return nil
	}

	log.V(1).Info("Preparing host OFED module tree for SELinux module loading", "from", ofedTree, "to", hostOfedTree)

	if _, _, err := d.cmd.RunCommand(ctx, "mkdir", "-p", hostExtraDir); err != nil {
		return fmt.Errorf("failed to create host module extra directory: %w", err)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "rm", "-rf", hostOfedTree); err != nil {
		return fmt.Errorf("failed to remove old host OFED module tree: %w", err)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "cp", "-a", ofedTree, hostExtraDir+"/"); err != nil {
		return fmt.Errorf("failed to copy OFED module tree to host: %w", err)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "chcon", "-R", "-t", "modules_object_t", hostOfedTree); err != nil {
		log.V(1).Info("Failed to label host OFED module tree, continuing", "path", hostOfedTree, "error", err)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "depmod", "-b", "/host", kernelVersion); err != nil {
		return fmt.Errorf("failed to run host depmod: %w", err)
	}

	if err := d.linkContainerOFEDTree(ctx, ofedTree, hostOfedTree); err != nil {
		return err
	}

	return nil
}

func (d *driverMgr) linkContainerOFEDTree(ctx context.Context, ofedTree, hostOfedTree string) error {
	tmpOfedTree := ofedTree + ".tmp"

	if _, _, err := d.cmd.RunCommand(ctx, "mkdir", "-p", filepath.Dir(ofedTree)); err != nil {
		return fmt.Errorf("failed to create container OFED module parent directory: %w", err)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "rm", "-rf", tmpOfedTree); err != nil {
		return fmt.Errorf("failed to remove stale container OFED module tree symlink: %w", err)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "ln", "-s", hostOfedTree, tmpOfedTree); err != nil {
		return fmt.Errorf("failed to create temporary container OFED module tree symlink: %w", err)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "rm", "-rf", ofedTree); err != nil {
		return fmt.Errorf("failed to remove container OFED module tree: %w", err)
	}

	if _, _, err := d.cmd.RunCommand(ctx, "mv", "-T", tmpOfedTree, ofedTree); err != nil {
		return fmt.Errorf("failed to link container OFED module tree to host: %w", err)
	}

	return nil
}

// ubuntuSyncNetworkConfigurationTools handles Ubuntu-specific network configuration tool synchronization
func (d *driverMgr) ubuntuSyncNetworkConfigurationTools(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Syncing Ubuntu network configuration tools")

	// Check if /etc/network/interfaces exists
	interfacesPath := "/etc/network/interfaces"
	if _, err := d.os.Stat(interfacesPath); os.IsNotExist(err) {
		log.V(1).Info("/etc/network/interfaces not found, renaming ifup file to prevent issues with mlnx_interface_mgr.sh")

		// Check if /sbin/ifup exists and rename it to /sbin/ifup.bk
		ifupPath := "/sbin/ifup"
		if _, err := d.os.Stat(ifupPath); err == nil {
			_, _, err := d.cmd.RunCommand(ctx, "mv", ifupPath, ifupPath+".bk")
			if err != nil {
				return fmt.Errorf("failed to rename ifup file: %w", err)
			}
			log.V(1).Info("Renamed ifup file to prevent mlnx_interface_mgr.sh from reading missing /etc/network/interfaces")
		}
	} else if err != nil {
		return fmt.Errorf("failed to check /etc/network/interfaces: %w", err)
	}

	log.V(1).Info("Ubuntu network configuration tools sync completed")
	return nil
}

// setupEUSRepositories configures EUS (Extended Update Support) repositories for supported versions
func (d *driverMgr) setupEUSRepositories(ctx context.Context, versionInfo *host.RedhatVersionInfo) {
	log := logr.FromContextOrDiscard(ctx)
	arch := d.getArchitecture(ctx)

	// EUS is available for specific versions
	eusVersions := []string{"8.4", "8.6", "8.8", "9.0", "9.2", "9.4"}

	for _, version := range eusVersions {
		if versionInfo.FullVersion == version {
			log.V(1).Info("Enabling EUS repository", "version", version, "arch", arch)
			repoName := fmt.Sprintf("rhel-%d-for-%s-baseos-eus-rpms", versionInfo.MajorVersion, arch)
			_, _, err := d.cmd.RunCommand(ctx, dnfCmd, "config-manager", "--set-enabled", repoName)
			if err != nil {
				log.V(1).Info("Failed to enable EUS repository", "repo", repoName, "error", err)
			}
			break
		}
	}
}

// installKernelPackages installs kernel packages based on kernel type
func (d *driverMgr) installKernelPackages(ctx context.Context, kernelVersion string, versionInfo *host.RedhatVersionInfo) error {
	log := logr.FromContextOrDiscard(ctx)

	buildDir := "/lib/modules/" + kernelVersion + "/build"
	if _, err := d.os.Stat(buildDir); err == nil {
		log.V(1).Info("Kernel build directory already present, skipping kernel package installation", "path", buildDir)
		return nil
	}

	// Determine kernel type and naming pattern
	kernelType, kVer, rtHpSubstr, releaseverStr := d.analyzeKernelType(ctx, kernelVersion, versionInfo)

	log.V(1).Info("Installing kernel packages", "type", kernelType, "version", kVer, "rtHpSubstr", rtHpSubstr)

	// Handle RT and 64k kernels that need special repo setup
	if kernelType == kernelTypeRT || kernelType == kernelType64k {
		if err := d.setupSpecialKernelRepos(ctx); err != nil {
			return fmt.Errorf("failed to setup special kernel repositories: %w", err)
		}
	}

	// Install standard kernel packages for non-RT, non-64k kernels
	if kernelType == kernelTypeStandard {
		packages := []string{
			"kernel-" + kernelVersion,
			"kernel-headers-" + kernelVersion,
			"kernel-core-" + kernelVersion,
		}

		for _, pkg := range packages {
			args := dnfInstallArgs(releaseverStr, pkg)

			_, _, err := d.cmd.RunCommand(ctx, args[0], args[1:]...)
			if err != nil {
				return fmt.Errorf("failed to install %s: %w", pkg, err)
			}
		}

		// Install kernel-devel with --allowerasing flag
		args := dnfInstallArgs(releaseverStr, "kernel-devel-"+kernelVersion, "--allowerasing")

		_, _, err := d.cmd.RunCommand(ctx, args[0], args[1:]...)
		if err != nil {
			return fmt.Errorf("failed to install kernel-devel: %w", err)
		}
	}

	// Install kernel development and modules packages
	args := dnfInstallArgs(releaseverStr, "kernel-"+rtHpSubstr+"devel-"+kVer, "kernel-"+rtHpSubstr+"modules-"+kVer)

	_, _, err := d.cmd.RunCommand(ctx, args[0], args[1:]...)
	if err != nil {
		return fmt.Errorf("failed to install kernel development packages: %w", err)
	}

	return nil
}

// dnfInstallArgs builds a dnf install command. Unavailable third-party repos are
// skipped so they cannot fail installation of a package they do not provide.
func dnfInstallArgs(releaseverStr string, pkgArgs ...string) []string {
	args := []string{dnfCmd, dnfFlagQuiet, dnfFlagYes, dnfFlagSkipUnavailable}
	if releaseverStr != "" {
		args = append(args, releaseverStr)
	}
	args = append(args, "install")
	args = append(args, pkgArgs...)
	return args
}

// analyzeKernelType analyzes the kernel version to determine type and naming pattern
func (d *driverMgr) analyzeKernelType(
	ctx context.Context,
	kernelVersion string,
	versionInfo *host.RedhatVersionInfo,
) (string, string, string, string) {
	rtHpSubstr := ""
	kVer := kernelVersion
	releaseverStr := "--releasever=" + versionInfo.FullVersion

	// Check for RT kernel
	if strings.Contains(kernelVersion, "rt") {
		releaseverStr = ""
		rtHpSubstr = "rt-"

		// Handle different RT kernel naming patterns
		switch {
		case strings.HasSuffix(kernelVersion, "rt"):
			// RH9.X RT kernel pattern: 5.14.0-362.13.1.el9_3.x86_64+rt
			kVer = trimKernelArchSuffix(kernelVersion) + "." + d.getArchitecture(ctx)
		case strings.HasSuffix(kernelVersion, "rt-64k"):
			// RH9.X RT kernel with 64k pages: 5.14.0-570.12.1.el9_6.aarch64+rt-64k,
			// packaged as kernel-rt-64k-*
			rtHpSubstr = "rt-64k-"
			kVer = trimKernelArchSuffix(kernelVersion) + "." + d.getArchitecture(ctx)
		default:
			// RH8.X RT kernel pattern: 4.18.0-513.11.1.rt7.313.el8_9.x86_64
			kVer = kernelVersion
		}
		return kernelTypeRT, kVer, rtHpSubstr, releaseverStr
	}

	// Check for 64k page size kernel
	if strings.Contains(kernelVersion, "64k") {
		releaseverStr = ""
		rtHpSubstr = "64k-"

		if strings.HasSuffix(kernelVersion, "64k") {
			// RH9.X 64k kernel pattern: 5.14.0-427.13.1.el9_4.aarch64+64k
			kVer = trimKernelArchSuffix(kernelVersion) + "." + d.getArchitecture(ctx)
		}
		return kernelType64k, kVer, rtHpSubstr, releaseverStr
	}

	return kernelTypeStandard, kVer, rtHpSubstr, releaseverStr
}

// trimKernelArchSuffix drops the last dot-separated component of a kernel version,
// e.g. ".x86_64+rt" or ".aarch64+64k". It is equivalent to "${FULL_KVER%.*}" in shell.
func trimKernelArchSuffix(kernelVersion string) string {
	if i := strings.LastIndex(kernelVersion, "."); i >= 0 {
		return kernelVersion[:i]
	}
	return kernelVersion
}

// checkLoadedKmodSrcverVsModinfo checks if loaded kernel module srcversion matches modinfo
func (d *driverMgr) checkLoadedKmodSrcverVsModinfo(ctx context.Context, modules []string) (bool, error) {
	log := logr.FromContextOrDiscard(ctx)

	// Get list of loaded modules using host interface
	loadedModules, err := d.host.LsMod(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to get loaded modules: %w", err)
	}

	for _, module := range modules {
		log.V(1).Info("Checking module", "module", module)

		// Check if module is loaded
		if _, exists := loadedModules[module]; !exists {
			log.V(1).Info("Module not loaded", "module", module)
			return false, nil // Module not loaded, need to reload
		}

		// Get srcversion from modinfo
		srcverFromModinfo, _, err := d.cmd.RunCommand(ctx, "modinfo", module)
		if err != nil {
			log.V(1).Info("Failed to get modinfo for module", "module", module, "error", err)
			return false, nil // Module not found, need to reload
		}

		// Extract srcversion from modinfo output
		srcverFromModinfo = strings.TrimSpace(srcverFromModinfo)
		lines := strings.Split(srcverFromModinfo, "\n")
		var modinfoSrcver string
		for _, line := range lines {
			if strings.Contains(line, "srcversion") {
				parts := strings.Fields(line)
				if len(parts) > 0 {
					modinfoSrcver = parts[len(parts)-1]
					break
				}
			}
		}

		// Get srcversion from sysfs
		sysfsPath := fmt.Sprintf("/sys/module/%s/srcversion", module)
		srcverFromSysfs, _, err := d.cmd.RunCommand(ctx, "cat", sysfsPath)
		if err != nil {
			log.V(1).Info("Failed to read sysfs srcversion for module", "module", module, "error", err)
			return false, nil // Module not loaded, need to reload
		}

		srcverFromSysfs = strings.TrimSpace(srcverFromSysfs)

		log.V(1).Info("Module version check", "module", module, "modinfo", modinfoSrcver, "sysfs", srcverFromSysfs)

		if modinfoSrcver != srcverFromSysfs {
			log.V(1).Info("Module srcversion differs", "module", module)
			return false, nil
		}
	}

	return true, nil
}

// loadHostDependencies loads dependencies for all loaded modules from the host.
func (d *driverMgr) loadHostDependencies(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)
	log.V(1).Info("Loading host dependencies for loaded modules")

	content, err := d.os.ReadFile("/proc/modules")
	if err != nil {
		return fmt.Errorf("failed to read /proc/modules: %w", err)
	}

	loadedModules := make(map[string]struct{})
	for _, line := range strings.Split(string(content), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			module := fields[0]
			loadedModules[module] = struct{}{}
			d.loadModuleDependencies(ctx, module)
		}
	}

	if _, loaded := loadedModules[moduleMlx5IB]; !loaded {
		for _, module := range []string{moduleMlx5IB, moduleMlx5Core, moduleIBCore} {
			d.loadModuleHostInboxDependencies(ctx, module)
		}
	}
	return nil
}

// loadModuleDependencies loads dependencies for a single module
func (d *driverMgr) loadModuleDependencies(ctx context.Context, modName string) {
	output, _, err := d.cmd.RunCommand(ctx, "modinfo", "-F", "depends", modName)
	if err != nil {
		return
	}

	for _, dep := range strings.Split(output, ",") {
		if dep = strings.TrimSpace(dep); dep != "" {
			logr.FromContextOrDiscard(ctx).V(1).Info("Loading dependency", "dependency", dep)
			_, _, _ = d.cmd.RunCommand(ctx, "modprobe", "-d", "/host", dep)
		}
	}
}

// loadModuleHostInboxDependencies preloads non-OFED dependencies through the
// host module tree. This prevents plain modprobe calls in openibd from resolving
// host inbox dependencies through the container-labeled /lib/modules bind.
func (d *driverMgr) loadModuleHostInboxDependencies(ctx context.Context, modName string) {
	log := logr.FromContextOrDiscard(ctx)

	output, _, err := d.cmd.RunCommand(ctx, "modinfo", "-F", "depends", modName)
	if err != nil {
		return
	}

	for _, dep := range strings.Split(output, ",") {
		dep = strings.TrimSpace(dep)
		if dep == "" {
			continue
		}

		hostPath, _, err := d.cmd.RunCommand(ctx, "modinfo", "-b", "/host", "-n", dep)
		if err != nil {
			continue
		}
		hostPath = strings.TrimSpace(hostPath)
		if hostPath == "" || strings.Contains(hostPath, "/extra/mlnx-ofa_kernel/") {
			continue
		}

		log.V(1).Info("Loading host inbox dependency", "module", modName, "dependency", dep, "path", hostPath)
		_, _, _ = d.cmd.RunCommand(ctx, "modprobe", "-d", "/host", dep)
	}
}

// patchOpenIBDNVMECheck keeps the host inbox nvme driver across openibd restart.
// Container modinfo resolves the image's OFED nvme (version docaX.Y.Z-YY.MM-...)
// instead of the loaded module. Since 26.07 that makes the stop check refuse to
// continue. Since 26.10 unload_modules also prepends nvme_core when that modinfo
// depends on mlx_compat, and rmmod then fails with "Module nvme is in use".
// RDMA transport checks stay. Run after package installation, before unloading.
func (d *driverMgr) patchOpenIBDNVMECheck(ctx context.Context) error {
	if !driverVersionAtLeast(d.cfg.NvidiaNicDriverVer, 26, 7) {
		return nil
	}

	const path = "/usr/share/mlnx_ofed/mod_load_funcs"
	const old = "for mod in ib_isert nvme_rdma nvmet_rdma nvme rpcrdma xprtrdma ib_srpt"
	const fixed = "for mod in ib_isert nvme_rdma nvmet_rdma rpcrdma xprtrdma ib_srpt"
	const oldNVMeCore = "IS_NVME_CORE_MLNX=`check_mlnx_ofed_module nvme_core || :`"
	const fixedNVMeCore = "IS_NVME_CORE_MLNX=no"
	const nvmeCoreUnload = `if [ "$IS_NVME_CORE_MLNX" = "yes" ]; then`

	data, err := d.os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read openibd NVMe stop check: %w", err)
	}
	content := string(data)
	if strings.Count(content, old)+strings.Count(content, fixed) != 1 {
		return fmt.Errorf("unexpected openibd NVMe stop-check layout in %s", path)
	}
	// Any mention of IS_NVME_CORE_MLNX means a newer unload_modules. Require the
	// exact assignment and gate we know how to patch, or fail instead of skipping.
	if strings.Contains(content, "IS_NVME_CORE_MLNX") &&
		(strings.Count(content, oldNVMeCore)+strings.Count(content, fixedNVMeCore) != 1 ||
			strings.Count(content, nvmeCoreUnload) != 1) {
		return fmt.Errorf("unexpected openibd NVMe unload layout in %s", path)
	}

	patched := false
	// sed -i writes a temporary file and replaces the original only after writing it.
	if strings.Contains(content, old) {
		if _, _, err = d.cmd.RunCommand(ctx, "sed", "-i", "s/"+old+"/"+fixed+"/", path); err != nil {
			return fmt.Errorf("patch openibd NVMe stop check: %w", err)
		}
		patched = true
	}
	if strings.Contains(content, oldNVMeCore) {
		if _, _, err = d.cmd.RunCommand(ctx, "sed", "-i", "s/"+oldNVMeCore+"/"+fixedNVMeCore+"/", path); err != nil {
			return fmt.Errorf("patch openibd NVMe unload: %w", err)
		}
		patched = true
	}
	if patched {
		logr.FromContextOrDiscard(ctx).Info("Patched openibd to preserve inbox nvme")
	}
	return nil
}

// driverVersionAtLeast reports whether a "YY.MM-..." driver version is at least
// year.month. Unparseable versions are treated as older.
func driverVersionAtLeast(version string, year, month int) bool {
	yearStr, rest, ok := strings.Cut(strings.SplitN(version, "-", 2)[0], ".")
	if !ok {
		return false
	}
	y, err := strconv.Atoi(yearStr)
	if err != nil {
		return false
	}
	m, err := strconv.Atoi(rest)
	if err != nil {
		return false
	}
	return y > year || (y == year && m >= month)
}

// restartDriver restarts the driver modules
func (d *driverMgr) restartDriver(ctx context.Context) error {
	if err := d.patchOpenIBDNVMECheck(ctx); err != nil {
		return err
	}

	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Restarting driver modules")

	// Load dependencies for all loaded modules from host
	if err := d.loadHostDependencies(ctx); err != nil {
		log.V(1).Info("Failed to load host dependencies", "error", err)
		// Non-fatal, continue
	}

	// Load pci-hyperv-intf if needed (simplified logic)
	arch := d.getArchitecture(ctx)
	if arch != "aarch64" {
		_, _, err := d.cmd.RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf")
		if err != nil {
			log.V(1).Info("Failed to load pci-hyperv-intf module", "error", err)
			// Non-fatal, continue
		}
	}

	// Unload storage modules if enabled
	if d.cfg.UnloadStorageModules {
		if err := d.unloadStorageModules(ctx); err != nil {
			log.V(1).Info("Failed to unload storage modules", "error", err)
			// Non-fatal, continue
		}
	}

	unloadedMlx5AuxiliaryModules := d.unloadMlx5AuxiliaryModules(ctx)

	// Restart openibd service
	_, _, err := d.cmd.RunCommand(ctx, "/etc/init.d/openibd", "restart")
	if err != nil {
		return fmt.Errorf("failed to restart openibd service: %w", err)
	}

	if err := d.loadMlx5AuxiliaryModules(ctx, unloadedMlx5AuxiliaryModules); err != nil {
		return err
	}

	return nil
}

func (d *driverMgr) unloadMlx5AuxiliaryModules(ctx context.Context) map[string]struct{} {
	log := logr.FromContextOrDiscard(ctx)
	unloadedModules := map[string]struct{}{}

	for _, module := range d.cfg.Mlx5AuxiliaryModules {
		module, ok := sanitizeKernelModuleName(module)
		if !ok {
			log.V(1).Info("Skipping invalid mlx5 auxiliary module name", "module", module)
			continue
		}

		if _, _, err := d.cmd.RunCommand(ctx, "modprobe", "-r", module); err != nil {
			log.V(1).Info("Failed to unload mlx5 auxiliary module", "module", module, "error", err)
			continue
		}
		unloadedModules[module] = struct{}{}
	}

	return unloadedModules
}

func (d *driverMgr) loadMlx5AuxiliaryModules(ctx context.Context, unloadedModules map[string]struct{}) error {
	log := logr.FromContextOrDiscard(ctx)

	if len(d.cfg.Mlx5AuxiliaryModules) == 0 {
		return nil
	}

	osType, osTypeErr := d.host.GetOSType(ctx)
	if osTypeErr != nil {
		log.V(1).Info("Failed to get OS type, proceeding without --allow-unsupported flag", "error", osTypeErr)
	}

	for _, module := range d.cfg.Mlx5AuxiliaryModules {
		module, ok := sanitizeKernelModuleName(module)
		if !ok {
			log.V(1).Info("Skipping invalid mlx5 auxiliary module name", "module", module)
			continue
		}

		if _, _, err := d.cmd.RunCommand(ctx, "modinfo", module); err != nil {
			if _, wasUnloaded := unloadedModules[module]; wasUnloaded {
				return fmt.Errorf("failed to find previously unloaded mlx5 auxiliary module %s after driver restart: %w", module, err)
			}
			log.V(1).Info("mlx5 auxiliary module not found, skipping", "module", module)
			continue
		}

		var err error
		if osType == constants.OSTypeSLES {
			_, _, err = d.cmd.RunCommand(ctx, "modprobe", "--allow-unsupported", module)
		} else {
			_, _, err = d.cmd.RunCommand(ctx, "modprobe", module)
		}
		if err != nil {
			log.V(1).Info("Failed to load mlx5 auxiliary module", "module", module, "error", err)
			if _, wasUnloaded := unloadedModules[module]; wasUnloaded {
				return fmt.Errorf("failed to reload previously unloaded mlx5 auxiliary module %s: %w", module, err)
			}
		}
	}

	return nil
}

func sanitizeKernelModuleName(module string) (string, bool) {
	module = strings.TrimSpace(module)
	if module == "" {
		return "", false
	}
	return module, kernelModuleNamePattern.MatchString(module)
}

// loadNfsRdma loads NFS RDMA modules if enabled
func (d *driverMgr) loadNfsRdma(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	if !d.cfg.EnableNfsRdma {
		return nil
	}

	log.V(1).Info("Loading NFS RDMA modules")

	_, _, err := d.cmd.RunCommand(ctx, "modprobe", "rpcrdma")
	if err != nil {
		return fmt.Errorf("failed to load rpcrdma module: %w", err)
	}

	return nil
}

// installNfsUserspace copies NFS userspace tools (mount.nfs) from the container
// to the host filesystem when ENABLE_NFSRDMA is true. This ensures the host has
// the mount.nfs binary required for NFS mounts over RDMA.
// All failures are non-fatal: missing or uncopyable binaries are logged and skipped.
func (d *driverMgr) installNfsUserspace(ctx context.Context) {
	log := logr.FromContextOrDiscard(ctx)

	if !d.cfg.EnableNfsRdma {
		return
	}

	log.Info("Installing NFS userspace tools to host")

	nfsBins := []string{"mount.nfs", "mount.nfs4", "umount.nfs", "umount.nfs4"}
	for _, bin := range nfsBins {
		// Skip if already present on host
		dst := "/host/usr/sbin/" + bin
		if _, err := d.os.Stat(dst); err == nil {
			log.V(1).Info("NFS binary already present on host, skipping", "binary", bin)
			continue
		}

		src := ""
		if _, err := d.os.Stat("/usr/sbin/" + bin); err == nil {
			src = "/usr/sbin/" + bin
		} else if _, err := d.os.Stat("/sbin/" + bin); err == nil {
			src = "/sbin/" + bin
		}
		if src == "" {
			log.V(1).Info("NFS binary not found in container, skipping", "binary", bin)
			continue
		}
		_, _, err := d.cmd.RunCommand(ctx, "cp", src, dst)
		if err != nil {
			log.V(1).Info("WARNING: failed to copy NFS binary to host, skipping", "binary", bin, "error", err)
			continue
		}
		log.Info("Copied NFS binary to host", "binary", bin, "destination", dst)
	}
}

// printLoadedDriverVersion prints the currently loaded driver version
func (d *driverMgr) printLoadedDriverVersion(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	// Check if mlx5_core is loaded using host interface
	loadedModules, err := d.host.LsMod(ctx)
	if err != nil {
		return fmt.Errorf("failed to check loaded modules: %w", err)
	}

	// Check if mlx5_core is loaded
	if _, exists := loadedModules[moduleMlx5Core]; !exists {
		log.V(1).Info("mlx5_core module not loaded")
		return nil
	}

	// Get first Mellanox network device name
	netdevName, err := d.getFirstMlxNetdevName(ctx)
	if err != nil {
		log.V(1).Info("No Mellanox network device found", "error", err)
		return nil
	}

	// Get driver version via ethtool
	ethtoolOutput, _, err := d.cmd.RunCommand(ctx, "ethtool", "--driver", netdevName)
	if err != nil {
		log.V(1).Info("Failed to get driver version via ethtool", "error", err)
		return nil
	}

	// Extract version from ethtool output
	lines := strings.Split(ethtoolOutput, "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "version:") {
			version := strings.TrimSpace(strings.TrimPrefix(line, "version:"))
			log.Info("Current mlx5_core driver version", "version", version)
			break
		}
	}

	return nil
}

// getFirstMlxNetdevName gets the first Mellanox network device name
func (d *driverMgr) getFirstMlxNetdevName(ctx context.Context) (string, error) {
	// List network devices
	netdevOutput, _, err := d.cmd.RunCommand(ctx, "ls", "/sys/class/net/")
	if err != nil {
		return "", fmt.Errorf("failed to list network devices: %w", err)
	}

	devices := strings.Fields(netdevOutput)
	for _, device := range devices {
		// Check if this is a Mellanox device by looking at driver
		driverPath := fmt.Sprintf("/sys/class/net/%s/device/driver", device)
		driverLink, _, err := d.cmd.RunCommand(ctx, "readlink", driverPath)
		if err != nil {
			continue
		}

		if strings.Contains(driverLink, "mlx5") {
			return device, nil
		}
	}

	return "", fmt.Errorf("no Mellanox network device found")
}

// unloadStorageModules modifies the openibd script to include storage modules in the unload list
func (d *driverMgr) unloadStorageModules(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Unloading storage modules")

	// Determine the unload storage script path
	unloadStorageScript := "/etc/init.d/openibd"
	if _, err := d.os.Stat("/usr/share/mlnx_ofed/mod_load_funcs"); err == nil {
		unloadStorageScript = "/usr/share/mlnx_ofed/mod_load_funcs"
	}

	log.V(1).Info("Using unload storage script", "script", unloadStorageScript)

	// Create the sed command to add storage modules to UNLOAD_MODULES
	// This matches the bash script:
	// sed -i -e '/^[[:space:]]*UNLOAD_MODULES="[a-z]/a\    UNLOAD_MODULES="$UNLOAD_MODULES \
	// ib_isert nvme_rdma nvmet_rdma rpcrdma xprtrdma ib_srpt"'
	storageModulesStr := strings.Join(d.cfg.StorageModules, " ")
	sedCommand := fmt.Sprintf(`/^[[:space:]]*UNLOAD_MODULES="[a-z]/a\    UNLOAD_MODULES="$UNLOAD_MODULES %s"`, storageModulesStr)
	log.V(1).Info("Executing sed command", "sedCommand", sedCommand, "storageModules", d.cfg.StorageModules)

	// Execute sed command to modify the script
	_, _, err := d.cmd.RunCommand(ctx, "sed", "-i", "-e", sedCommand, unloadStorageScript)
	if err != nil {
		return fmt.Errorf("failed to modify unload storage script: %w", err)
	}

	// Verify the modification was successful by checking if storage modules are now in the script
	// This matches the bash script: if [ `grep ib_isert ${unload_storage_script} -c` -lt 1 ]; then
	grepCmd := fmt.Sprintf("grep %s %s -c", d.cfg.StorageModules[0], unloadStorageScript)
	_, stdout, err := d.cmd.RunCommand(ctx, "sh", "-c", grepCmd)
	if err != nil {
		return fmt.Errorf("failed to verify storage modules injection: %w", err)
	}

	count := strings.TrimSpace(stdout)
	log.V(1).Info("Verification result", "grepCmd", grepCmd, "count", count)

	if count == "0" {
		return fmt.Errorf("failed to inject storage modules for unload")
	}

	log.V(1).Info("Successfully added storage modules to unload script", "modules", d.cfg.StorageModules)
	return nil
}

// setupSpecialKernelRepos sets up repositories for RT and 64k kernels
func (d *driverMgr) setupSpecialKernelRepos(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Setting up special kernel repositories")

	// Copy redhat.repo from host
	_, _, err := d.cmd.RunCommand(ctx, "cp", "/host/etc/yum.repos.d/redhat.repo", "/etc/yum.repos.d/")
	if err != nil {
		return fmt.Errorf("failed to copy redhat.repo: %w", err)
	}

	return nil
}

// installRedHatDependencies installs additional RedHat dependencies
func (d *driverMgr) installRedHatDependencies(ctx context.Context, versionInfo *host.RedhatVersionInfo) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Installing RedHat dependencies")

	// Install additional dependencies
	packages := []string{
		"elfutils-libelf-devel",
		"kernel-rpm-macros",
		"numactl-libs",
		"lsof",
		"rpm-build",
		"patch",
		"hostname",
	}

	args := dnfInstallArgs("--releasever="+versionInfo.FullVersion, packages...)

	_, _, err := d.cmd.RunCommand(ctx, args[0], args[1:]...)
	if err != nil {
		return fmt.Errorf("failed to install RedHat dependencies: %w", err)
	}

	// Test makecache and disable EUS if it fails
	_, _, err = d.cmd.RunCommand(ctx, dnfCmd, "makecache", "--releasever="+versionInfo.FullVersion)
	if err != nil {
		log.V(1).Info("Makecache failed, disabling EUS repository", "error", err)
		arch := d.getArchitecture(ctx)
		repoName := fmt.Sprintf("rhel-%d-for-%s-baseos-eus-rpms", versionInfo.MajorVersion, arch)
		_, _, _ = d.cmd.RunCommand(ctx, dnfCmd, "config-manager", "--set-disabled", repoName)
	}

	return nil
}

// updateCACertificates updates system CA certificates for supported OS types
func (d *driverMgr) updateCACertificates(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	// Constants for CA certificate update commands
	const updateCaCertificatesCmd = "update-ca-certificates"
	const updateCaTrustCmd = "update-ca-trust extract"

	// Get OS type to determine the appropriate CA certificate update command
	osType, err := d.host.GetOSType(ctx)
	if err != nil {
		return fmt.Errorf("failed to get OS type: %w", err)
	}

	// Determine the command and log message based on OS type
	var command string
	var logMessage string

	switch osType {
	case constants.OSTypeUbuntu:
		command = updateCaCertificatesCmd
		logMessage = "Updating system CA certificates (Ubuntu)..."
	case constants.OSTypeSLES:
		command = updateCaCertificatesCmd
		logMessage = "Updating system CA certificates (SLES)..."
	case constants.OSTypeRedHat, constants.OSTypeOpenShift:
		command = updateCaTrustCmd
		logMessage = "Updating system CA certificates (RHEL/OpenShift)..."
	default:
		log.V(1).Info("Skipping CA certificate update for unsupported OS", "os", osType)
		return nil
	}

	log.Info(logMessage)

	// Extract the base command for existence check (remove arguments)
	baseCommand := strings.Fields(command)[0]

	// Check if the command exists using shell with 'command -v'
	_, _, err = d.cmd.RunCommand(ctx, "sh", "-c", "command -v "+baseCommand)
	if err != nil {
		log.Info("[WARN] CA certificate update command not found", "command", baseCommand)
		// Command not found is not a fatal error, continue execution
		return nil //nolint:nilerr // Intentionally ignoring error - command not found is not fatal
	}

	// Run the appropriate command with || true to ignore errors
	// This matches the bash script pattern: exec_cmd "command || true"
	_, _, err = d.cmd.RunCommand(ctx, "sh", "-c", command+" || true")
	if err != nil {
		log.V(1).Info("CA certificate update command failed", "command", command, "error", err)
		// Non-fatal error, continue
	}

	log.V(1).Info("CA certificate update completed", "os", osType)
	return nil
}

// enableFIPSIfRequired enables Ubuntu Pro FIPS mode if UBUNTU_PRO_TOKEN is set.
// This function:
// 1. Checks for the UBUNTU_PRO_TOKEN environment variable
// 2. Checks if the OS is Ubuntu
// 3. If set, temporarily disables FIPS mode enforcement
// 4. Attaches Ubuntu Pro subscription
// 5. Enables FIPS updates
// 6. Installs Ubuntu FIPS userspace packages
func (d *driverMgr) enableFIPSIfRequired(ctx context.Context) error {
	log := logr.FromContextOrDiscard(ctx)

	if d.cfg.UbuntuProToken == "" {
		return nil
	}

	// Get OS type - FIPS is only supported on Ubuntu
	osType, err := d.host.GetOSType(ctx)
	if err != nil {
		return fmt.Errorf("failed to get OS type: %w", err)
	}

	if osType != constants.OSTypeUbuntu {
		log.Info("UBUNTU_PRO_TOKEN is set but skipping FIPS setup, not running on Ubuntu", "os", osType)
		return nil
	}

	log.Info("UBUNTU_PRO_TOKEN is set, enabling FIPS mode")

	// Temporarily set OPENSSL_FORCE_FIPS_MODE=0
	if err := os.Setenv("OPENSSL_FORCE_FIPS_MODE", "0"); err != nil {
		log.Error(err, "failed to set OPENSSL_FORCE_FIPS_MODE")
		return err
	}
	defer func() {
		if err := os.Unsetenv("OPENSSL_FORCE_FIPS_MODE"); err != nil {
			log.Error(err, "failed to unset OPENSSL_FORCE_FIPS_MODE")
		}
	}()

	// Update CA certificates
	if _, _, err := d.cmd.RunCommand(ctx, "update-ca-certificates"); err != nil {
		return fmt.Errorf("failed to update CA certificates: %w", err)
	}

	// Attach Ubuntu Pro subscription
	if _, _, err := d.cmd.RunCommand(ctx, "pro", "attach", "--no-auto-enable", d.cfg.UbuntuProToken); err != nil {
		return fmt.Errorf("failed to attach Ubuntu Pro subscription: %w", err)
	}

	// Enable FIPS updates
	if _, _, err := d.cmd.RunCommand(ctx, "pro", "enable", "--access-only", "--assume-yes", "fips-updates"); err != nil {
		return fmt.Errorf("failed to enable FIPS updates: %w", err)
	}

	// Install Ubuntu FIPS userspace packages
	log.Info("Installing the OpenSSL FIPS modules")
	if _, _, err := d.cmd.RunCommand(ctx, "apt-get", "-yqq", "install", "--no-install-recommends", "ubuntu-fips-userspace"); err != nil {
		return fmt.Errorf("failed to install ubuntu-fips-userspace: %w", err)
	}

	log.Info("FIPS mode enabled successfully")
	return nil
}
