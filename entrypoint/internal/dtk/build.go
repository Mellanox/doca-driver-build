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

package dtk

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/Mellanox/doca-driver-build/entrypoint/internal/config"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/constants"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/cmd"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/doca"
)

// RunBuild executes the DTK driver build logic
func RunBuild(ctx context.Context, log logr.Logger, cfg config.Config, cmdHelper cmd.Interface) error {
	log.Info("DTK driver build script start")

	if cfg.DtkOcpStartCompileFlag == "" || cfg.DtkOcpDoneCompileFlag == "" ||
		cfg.DtkOcpNicSharedDir == "" || cfg.DtkOcpCompiledDriverVer == "" ||
		cfg.DtkOcpKernelVer == "" || cfg.DtkOcpDistro == "" {
		err := fmt.Errorf("required DTK environment variables not set: %s, %s, %s, %s, %s, %s",
			cfg.DtkOcpStartCompileFlag, cfg.DtkOcpDoneCompileFlag, cfg.DtkOcpNicSharedDir,
			cfg.DtkOcpCompiledDriverVer, cfg.DtkOcpKernelVer, cfg.DtkOcpDistro)
		log.Error(err, "aborting")
		return err
	}

	// Nothing is installed from a repository here. The driver-toolkit sees only the three
	// UBI repos and has no entitlements, so anything not already in the image has to
	// arrive as a file on the shared volume. What install.pl needed and this path does not
	// -- perl, ethtool, pciutils, python3-devel -- is simply gone.

	// Wait for start flag
	retryDelay := 3 * time.Second
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if startFlagIsCurrent(log, cfg.DtkOcpStartCompileFlag) {
			break
		}
		log.Info("Awaiting driver container preparations prior compilation", "next_query_sec", retryDelay.Seconds())

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryDelay):
		}
	}

	log.Info("Starting compilation of driver", "version", cfg.DtkOcpCompiledDriverVer)

	if err := installBuildTooling(ctx, log, cfg, cmdHelper); err != nil {
		return err
	}

	if err := runDocaKernelSupport(ctx, log, cfg, cmdHelper); err != nil {
		return err
	}

	if err := ensureRPMsBuilt(PackagesDir(cfg.DtkOcpNicSharedDir, cfg.DtkOcpCompiledDriverVer), cfg.DtkOcpStartCompileFlag); err != nil {
		return err
	}

	// Create done flag
	if _, err := os.Create(cfg.DtkOcpDoneCompileFlag); err != nil {
		return fmt.Errorf("failed to create done flag: %w", err)
	}

	// Remove start flag
	if err := os.Remove(cfg.DtkOcpStartCompileFlag); err != nil {
		log.Error(err, "failed to remove start flag")
		// Non-fatal
	}

	log.Info("DTK driver build script end")

	// Sleep infinity with context support
	log.Info("Build completed, sleeping indefinitely")
	<-ctx.Done()
	return ctx.Err()
}

// startFlagIsCurrent reports whether the start flag exists and was written during the current
// node boot. A flag from a previous boot is left in place. The driver replaces it atomically,
// and deleting it from an earlier read can unlink that replacement, so the sidecar waits
// until the contents match the current boot instead of compiling on a half-copied tree.
func startFlagIsCurrent(log logr.Logger, path string) bool {
	bootID, err := BootIDFrom(os.ReadFile)
	if err != nil {
		log.Error(err, "failed to get boot id")
		return false
	}
	writtenForBoot, err := StartFlagWrittenForBoot(os.ReadFile, path, bootID)
	if err != nil {
		log.Error(err, "failed to read start flag", "flag", path)
		return false
	}
	return writtenForBoot
}

// ensureRPMsBuilt fails when the harvested packages directory holds no RPMs. The build can
// exit 0 without producing any (e.g. its source archive was replaced mid-build), and
// recording success for such a build would make every later restart skip it.
func ensureRPMsBuilt(packagesDir, startFlagPath string) error {
	if HasBuiltRPMs(packagesDir) {
		return nil
	}
	return failBuild(startFlagPath, fmt.Errorf("driver build produced no RPMs under %s", packagesDir))
}

// failBuild reports a build that finished without usable packages: it removes the start
// flag and then publishes the failure flag, so the driver stops waiting and prepares another
// attempt. Removing the start flag first makes a restarted sidecar wait instead of
// compiling the same archive while the driver is still preparing the next one. It returns
// cause so the caller can return it directly.
func failBuild(startFlagPath string, cause error) error {
	if err := os.Remove(startFlagPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("%s: %w", cause, err)
	}
	failFlag := filepath.Join(filepath.Dir(startFlagPath), constants.DtkFailedCompileFlag)
	if err := PublishFlag(failFlag, []byte(cause.Error())); err != nil {
		return fmt.Errorf("%s: %w", cause, err)
	}
	return cause
}

// failureLogLines is how much of a failed doca-kernel-support run is logged.
const failureLogLines = 60

// buildDependencies are what doca-kernel-support's dependency check looks for, and the
// staged RPMs that provide each. "createrepo_c-" also matches createrepo_c-libs.
var buildDependencies = []struct{ capability, filePrefix string }{
	{"createrepo", "createrepo_c-"},
	{"kernel-abi-stablelists", "kernel-abi-stablelists-"},
}

// installBuildTooling makes doca-kernel-support runnable in a container that never
// installed doca-extra.
//
// Two separate gaps are closed. The tool's own files are copied to the absolute path it
// expects, because RES_FOLDER is a constant inside the script and it reads
// find-provides.ksyms from underneath it -- it cannot be run from the shared volume. And
// createrepo_c and kernel-abi-stablelists are installed from staged RPMs, because the
// tool's dependency check would otherwise try to dnf-install them and fail: they are
// absent from the UBI repos the driver-toolkit can see.
func installBuildTooling(ctx context.Context, log logr.Logger, cfg config.Config, cmdHelper cmd.Interface) error {
	// Each dependency is checked on its own, so a driver-toolkit that ships one of them
	// still gets the other installed. Guarding per package also lets a restarted sidecar
	// skip the work, and makes this a no-op if a future driver-toolkit ships both.
	stagedDeps, globErr := filepath.Glob(filepath.Join(cfg.DtkOcpNicSharedDir, constants.DtkBuildDepsDirName, "*.rpm"))
	if globErr != nil {
		return fmt.Errorf("failed to list staged build dependencies: %w", globErr)
	}
	var toInstall []string
	for _, dep := range buildDependencies {
		if _, _, err := cmdHelper.RunCommand(ctx, "rpm", "-q", "--whatprovides", dep.capability); err == nil {
			continue
		}
		var found []string
		for _, rpm := range stagedDeps {
			if strings.HasPrefix(filepath.Base(rpm), dep.filePrefix) {
				found = append(found, rpm)
			}
		}
		if len(found) == 0 {
			return fmt.Errorf("no build dependency RPMs staged for %s in %s",
				dep.capability, filepath.Join(cfg.DtkOcpNicSharedDir, constants.DtkBuildDepsDirName))
		}
		toInstall = append(toInstall, found...)
	}
	if len(toInstall) > 0 {
		log.Info("Installing staged build dependencies", "count", len(toInstall))
		args := append([]string{"-Uvh", "--replacepkgs"}, toInstall...)
		if _, _, err := cmdHelper.RunCommand(ctx, "rpm", args...); err != nil {
			return fmt.Errorf("failed to install staged build dependencies: %w", err)
		}
	}

	if _, _, err := cmdHelper.RunCommand(ctx, "mkdir", "-p", doca.ResourcesDir); err != nil {
		return fmt.Errorf("failed to create %s: %w", doca.ResourcesDir, err)
	}

	stagedTools := filepath.Join(cfg.DtkOcpNicSharedDir, constants.DtkToolsDirName)
	for _, dest := range doca.StagedFiles {
		rel, err := filepath.Rel(doca.ToolsDir, dest)
		if err != nil {
			return fmt.Errorf("failed to resolve staged tool path %s: %w", dest, err)
		}
		src := filepath.Join(stagedTools, rel)
		log.V(1).Info("Installing build tool", "from", src, "to", dest)
		if _, _, err := cmdHelper.RunCommand(ctx, "install", "-m", "0755", src, dest); err != nil {
			return fmt.Errorf("failed to install %s: %w", dest, err)
		}
	}

	return nil
}

// runDocaKernelSupport builds the modules and leaves the results where the driver
// container can find them.
//
// The tool builds under a mktemp directory it chooses itself and reports only on stdout,
// so locating and harvesting the output has to happen here rather than on the other side
// of the shared volume.
func runDocaKernelSupport(ctx context.Context, log logr.Logger, cfg config.Config, cmdHelper cmd.Interface) error {
	archive := filepath.Join(cfg.DtkOcpNicSharedDir, constants.DtkSourceArchiveName)

	// -s rather than -k: it names the source tree directly, which disambiguates the
	// standard kernel from an RT one, and avoids depending on the /lib/modules/<ver>/build
	// symlink that -k resolves through.
	//
	// --dirty preserves packages/<kver>/<component>/; without it the loose packages are
	// deleted in favor of the doca-kernel-repo wrapper, which would then have to be
	// unpacked again.
	//
	// No --distro: unlike the driver container, whose image base is pinned independently
	// of the node, the driver-toolkit is built for the exact RHCOS it runs on, so its own
	// /etc/os-release is the authority the tool should read.
	args := []string{
		"--verbose", "--dirty",
		"-s", filepath.Join("/usr/src/kernels", cfg.DtkOcpKernelVer),
		"--tarfile", archive,
	}

	log.Info("Executing build command", "command", doca.KernelSupportBin, "args", args)
	stdout, stderr, err := cmdHelper.RunCommand(ctx, doca.KernelSupportBin, args...)

	// The work directory is parsed before the error is checked: it holds the extracted
	// sources, build files and debug packages, and the sidecar lives on after this
	// returns, so it must not be left behind on success or on failure.
	topDir := doca.ParseTopDir(stdout)
	if topDir != "" {
		defer func() {
			if rmErr := os.RemoveAll(topDir); rmErr != nil {
				log.V(1).Info("Failed to clean doca-kernel-support work directory", "path", topDir, "error", rmErr)
			}
		}()
	}

	if err != nil {
		if ctx.Err() != nil {
			log.Info("Build canceled by context")
			return ctx.Err()
		}
		log.Info("doca-kernel-support failed, last lines of its output",
			"stdout", doca.Tail(stdout, failureLogLines), "stderr", doca.Tail(stderr, failureLogLines))
		return fmt.Errorf("driver build failed: %w", err)
	}

	if topDir == "" {
		return fmt.Errorf("could not determine doca-kernel-support work directory from its output")
	}

	destDir := PackagesDir(cfg.DtkOcpNicSharedDir, cfg.DtkOcpCompiledDriverVer)
	harvest := doca.HarvestScript(doca.PackagesDir(topDir, cfg.DtkOcpKernelVer), "rpm", destDir)
	if _, _, err := cmdHelper.RunCommand(ctx, "sh", "-c", harvest); err != nil {
		// The tool exited 0 but left nothing to publish. That is a failed build, not a crash:
		// publish the failure flag so the driver does not wait out its timeout.
		return failBuild(cfg.DtkOcpStartCompileFlag,
			fmt.Errorf("failed to collect packages built by doca-kernel-support: %w", err))
	}

	log.Info("Published packages to the shared volume", "dir", destDir)
	return nil
}
