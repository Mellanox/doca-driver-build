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
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/Mellanox/doca-driver-build/entrypoint/internal/config"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/constants"
	cmdMockPkg "github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/cmd/mocks"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/doca"
)

const testKernelVer = "5.14.0-687.13.1.el9_8.x86_64"

func testConfig(t *testing.T, sharedDir string) config.Config {
	t.Helper()
	return config.Config{
		DtkOcpStartCompileFlag:  filepath.Join(sharedDir, "dtk_start_compile"),
		DtkOcpDoneCompileFlag:   filepath.Join(sharedDir, "dtk_done_compile"),
		DtkOcpCompiledDriverVer: "1.0.0",
		DtkOcpNicSharedDir:      sharedDir,
		DtkOcpKernelVer:         testKernelVer,
		DtkOcpDistro:            "rhel9.8",
	}
}

// stageStubTooling writes the files the driver container would have put on the shared
// volume, so the sidecar has something to install.
func stageStubTooling(t *testing.T, sharedDir string) {
	t.Helper()

	depsDir := filepath.Join(sharedDir, constants.DtkBuildDepsDirName)
	assert.NoError(t, os.MkdirAll(depsDir, 0o755))
	for _, rpm := range []string{
		"createrepo_c-0.20.1.x86_64.rpm",
		"createrepo_c-libs-0.20.1.x86_64.rpm",
		"kernel-abi-stablelists-5.14.0.noarch.rpm",
	} {
		assert.NoError(t, os.WriteFile(filepath.Join(depsDir, rpm), nil, 0o644))
	}

	toolsDir := filepath.Join(sharedDir, constants.DtkToolsDirName)
	assert.NoError(t, os.MkdirAll(filepath.Join(toolsDir, "resources"), 0o755))
}

// expectToolingInstall mocks the staging step. createrepoErr and abiErr control whether the
// sidecar already has createrepo and kernel-abi-stablelists, which decides which of the
// staged RPMs get installed.
func expectToolingInstall(cmdMock *cmdMockPkg.Interface, sharedDir string, createrepoErr, abiErr error) {
	cmdMock.EXPECT().RunCommand(mock.Anything, "rpm", "-q", "--whatprovides", "createrepo").
		Return("", "", createrepoErr)
	cmdMock.EXPECT().RunCommand(mock.Anything, "rpm", "-q", "--whatprovides", "kernel-abi-stablelists").
		Return("", "", abiErr)

	depsDir := filepath.Join(sharedDir, constants.DtkBuildDepsDirName)
	var install []string
	if createrepoErr != nil {
		install = append(install,
			filepath.Join(depsDir, "createrepo_c-0.20.1.x86_64.rpm"),
			filepath.Join(depsDir, "createrepo_c-libs-0.20.1.x86_64.rpm"))
	}
	if abiErr != nil {
		install = append(install, filepath.Join(depsDir, "kernel-abi-stablelists-5.14.0.noarch.rpm"))
	}
	if len(install) > 0 {
		args := []interface{}{"-Uvh", "--replacepkgs"}
		for _, rpm := range install {
			args = append(args, rpm)
		}
		cmdMock.EXPECT().RunCommand(mock.Anything, "rpm", args...).Return("", "", nil)
	}

	cmdMock.EXPECT().RunCommand(mock.Anything, "mkdir", "-p", doca.ResourcesDir).Return("", "", nil)

	stagedTools := filepath.Join(sharedDir, constants.DtkToolsDirName)
	for _, dest := range doca.StagedFiles {
		rel, err := filepath.Rel(doca.ToolsDir, dest)
		if err != nil {
			panic(err)
		}
		cmdMock.EXPECT().RunCommand(mock.Anything, "install", "-m", "0755",
			filepath.Join(stagedTools, rel), dest).Return("", "", nil)
	}
}

// useBootID points BootID at a temp file holding id and returns id.
func useBootID(t *testing.T, id string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boot_id")
	assert.NoError(t, os.WriteFile(path, []byte(id+"\n"), 0o644))
	orig := bootIDPath
	bootIDPath = path
	t.Cleanup(func() { bootIDPath = orig })
	return id
}

// fakeRPM creates a built RPM in the packages directory the sidecar harvests into.
func fakeRPM(t *testing.T, sharedDir string) {
	t.Helper()
	dir := PackagesDir(sharedDir, "1.0.0")
	assert.NoError(t, os.MkdirAll(dir, 0o755))
	assert.NoError(t, os.WriteFile(filepath.Join(dir, "a.rpm"), []byte("x"), 0o644))
}

func TestRunBuild(t *testing.T) {
	log := logr.Discard()
	bootID := useBootID(t, "boot-1")

	t.Run("should fail if flags are not set", func(t *testing.T) {
		err := RunBuild(context.Background(), log, config.Config{}, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "required DTK environment variables not set")
	})

	t.Run("should reject a dtk.env without the kernel version", func(t *testing.T) {
		cfg := testConfig(t, t.TempDir())
		cfg.DtkOcpKernelVer = ""

		err := RunBuild(context.Background(), log, cfg, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "required DTK environment variables not set")
	})

	t.Run("should fail if the staged build dependencies are missing", func(t *testing.T) {
		sharedDir := t.TempDir()
		cfg := testConfig(t, sharedDir)

		cmdMock := cmdMockPkg.NewInterface(t)
		cmdMock.EXPECT().RunCommand(mock.Anything, "rpm", "-q", "--whatprovides", "createrepo").
			Return("", "", errors.New("not installed"))

		assert.NoError(t, os.WriteFile(cfg.DtkOcpStartCompileFlag, []byte(bootID), 0o644))

		err := RunBuild(context.Background(), log, cfg, cmdMock)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no build dependency RPMs staged for createrepo")
	})

	t.Run("should build with doca-kernel-support and publish packages to the shared volume",
		func(t *testing.T) {
			sharedDir := t.TempDir()
			cfg := testConfig(t, sharedDir)
			stageStubTooling(t, sharedDir)

			cmdMock := cmdMockPkg.NewInterface(t)
			expectToolingInstall(cmdMock, sharedDir, errors.New("not installed"), errors.New("not installed"))

			// Create start flag after a short delay
			go func() {
				time.Sleep(100 * time.Millisecond)
				assert.NoError(t, os.WriteFile(cfg.DtkOcpStartCompileFlag, []byte(bootID), 0o644))
			}()

			topDir := "/tmp/DOCA.abc123"
			cmdMock.EXPECT().RunCommand(mock.Anything, doca.KernelSupportBin,
				"--verbose", "--dirty",
				"-s", "/usr/src/kernels/"+testKernelVer,
				"--tarfile", filepath.Join(sharedDir, constants.DtkSourceArchiveName)).
				Return("Building under "+topDir+"\n", "", nil)

			cmdMock.EXPECT().RunCommand(mock.Anything, "sh", "-c",
				doca.HarvestScript(doca.PackagesDir(topDir, testKernelVer), "rpm",
					PackagesDir(sharedDir, "1.0.0"))).
				Run(func(_ context.Context, _ string, _ ...string) { fakeRPM(t, sharedDir) }).
				Return("", "", nil)

			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error)
			go func() {
				errCh <- RunBuild(ctx, log, cfg, cmdMock)
			}()

			assert.Eventually(t, func() bool {
				_, err := os.Stat(cfg.DtkOcpDoneCompileFlag)
				return err == nil
			}, 5*time.Second, 100*time.Millisecond)

			assert.Eventually(t, func() bool {
				_, err := os.Stat(cfg.DtkOcpStartCompileFlag)
				return os.IsNotExist(err)
			}, 5*time.Second, 100*time.Millisecond)

			cancel()
			err := <-errCh
			assert.ErrorIs(t, err, context.Canceled)
		})

	t.Run("should skip installing staged RPMs when createrepo is already present",
		func(t *testing.T) {
			sharedDir := t.TempDir()
			cfg := testConfig(t, sharedDir)
			stageStubTooling(t, sharedDir)

			cmdMock := cmdMockPkg.NewInterface(t)
			expectToolingInstall(cmdMock, sharedDir, nil, nil)

			assert.NoError(t, os.WriteFile(cfg.DtkOcpStartCompileFlag, []byte(bootID), 0o644))

			topDir := "/tmp/DOCA.abc123"
			cmdMock.EXPECT().RunCommand(mock.Anything, doca.KernelSupportBin,
				"--verbose", "--dirty",
				"-s", "/usr/src/kernels/"+testKernelVer,
				"--tarfile", filepath.Join(sharedDir, constants.DtkSourceArchiveName)).
				Return("Building under "+topDir+"\n", "", nil)

			cmdMock.EXPECT().RunCommand(mock.Anything, "sh", "-c", mock.Anything).
				Run(func(_ context.Context, _ string, _ ...string) { fakeRPM(t, sharedDir) }).
				Return("", "", nil)

			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error)
			go func() {
				errCh <- RunBuild(ctx, log, cfg, cmdMock)
			}()

			assert.Eventually(t, func() bool {
				_, err := os.Stat(cfg.DtkOcpDoneCompileFlag)
				return err == nil
			}, 5*time.Second, 100*time.Millisecond)

			cancel()
			err := <-errCh
			assert.ErrorIs(t, err, context.Canceled)
		})

	t.Run("should install only the staged RPMs the toolchain image lacks", func(t *testing.T) {
		sharedDir := t.TempDir()
		cfg := testConfig(t, sharedDir)
		stageStubTooling(t, sharedDir)

		cmdMock := cmdMockPkg.NewInterface(t)
		// createrepo is present, kernel-abi-stablelists is not: only the latter is installed.
		expectToolingInstall(cmdMock, sharedDir, nil, errors.New("not installed"))

		assert.NoError(t, os.WriteFile(cfg.DtkOcpStartCompileFlag, []byte(bootID), 0o644))

		cmdMock.EXPECT().RunCommand(mock.Anything, doca.KernelSupportBin,
			mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return("built everything, said nothing useful", "", nil)

		err := RunBuild(context.Background(), log, cfg, cmdMock)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "could not determine doca-kernel-support work directory")
	})

	t.Run("should fail when the tool does not report its work directory", func(t *testing.T) {
		sharedDir := t.TempDir()
		cfg := testConfig(t, sharedDir)
		stageStubTooling(t, sharedDir)

		cmdMock := cmdMockPkg.NewInterface(t)
		expectToolingInstall(cmdMock, sharedDir, nil, nil)

		assert.NoError(t, os.WriteFile(cfg.DtkOcpStartCompileFlag, []byte(bootID), 0o644))

		cmdMock.EXPECT().RunCommand(mock.Anything, doca.KernelSupportBin,
			mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return("built everything, said nothing useful", "", nil)

		err := RunBuild(context.Background(), log, cfg, cmdMock)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "could not determine doca-kernel-support work directory")
	})

	t.Run("should not write done flag when the build produced no RPMs", func(t *testing.T) {
		sharedDir := t.TempDir()
		cfg := testConfig(t, sharedDir)
		stageStubTooling(t, sharedDir)

		cmdMock := cmdMockPkg.NewInterface(t)
		expectToolingInstall(cmdMock, sharedDir, nil, nil)
		assert.NoError(t, os.WriteFile(cfg.DtkOcpStartCompileFlag, []byte(bootID), 0o644))

		// The tool's work directory must not outlive the build, even a failed one: the
		// sidecar keeps running afterwards.
		workDir := filepath.Join(t.TempDir(), "DOCA.abc123")
		assert.NoError(t, os.MkdirAll(filepath.Join(workDir, "packages"), 0o755))
		cmdMock.EXPECT().RunCommand(mock.Anything, doca.KernelSupportBin,
			mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return("Building under "+workDir+"\n", "", nil)
		// The harvest step "succeeds" but leaves nothing behind.
		cmdMock.EXPECT().RunCommand(mock.Anything, "sh", "-c", mock.Anything).Return("", "", nil)

		err := RunBuild(context.Background(), log, cfg, cmdMock)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "produced no RPMs")
		_, statErr := os.Stat(workDir)
		assert.True(t, os.IsNotExist(statErr), "work directory should be removed")
		_, statErr = os.Stat(cfg.DtkOcpDoneCompileFlag)
		assert.True(t, os.IsNotExist(statErr))
		_, statErr = os.Stat(cfg.DtkOcpStartCompileFlag)
		assert.True(t, os.IsNotExist(statErr))
		failBody, readErr := os.ReadFile(filepath.Join(sharedDir, constants.DtkFailedCompileFlag))
		assert.NoError(t, readErr)
		assert.Contains(t, string(failBody), "produced no RPMs")
	})

	t.Run("should publish the failure flag when the harvest finds no packages", func(t *testing.T) {
		sharedDir := t.TempDir()
		cfg := testConfig(t, sharedDir)
		stageStubTooling(t, sharedDir)

		cmdMock := cmdMockPkg.NewInterface(t)
		expectToolingInstall(cmdMock, sharedDir, nil, nil)
		assert.NoError(t, os.WriteFile(cfg.DtkOcpStartCompileFlag, []byte(bootID), 0o644))

		cmdMock.EXPECT().RunCommand(mock.Anything, doca.KernelSupportBin,
			mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return("Building under /tmp/DOCA.abc123\n", "", nil)
		// What HarvestScript does when the tool produced nothing.
		cmdMock.EXPECT().RunCommand(mock.Anything, "sh", "-c", mock.Anything).
			Return("", "", errors.New("exit status 1"))

		err := RunBuild(context.Background(), log, cfg, cmdMock)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to collect packages")
		_, statErr := os.Stat(cfg.DtkOcpDoneCompileFlag)
		assert.True(t, os.IsNotExist(statErr))
		_, statErr = os.Stat(cfg.DtkOcpStartCompileFlag)
		assert.True(t, os.IsNotExist(statErr), "start flag should be removed so the driver can retry")
		failBody, readErr := os.ReadFile(filepath.Join(sharedDir, constants.DtkFailedCompileFlag))
		assert.NoError(t, readErr)
		assert.Contains(t, string(failBody), "failed to collect packages")
	})
}

func TestStartFlagWrittenForBoot(t *testing.T) {
	dir := t.TempDir()
	flag := filepath.Join(dir, "dtk_start_compile")

	writtenForBoot, err := StartFlagWrittenForBoot(os.ReadFile, flag, "boot-2")
	assert.NoError(t, err)
	assert.False(t, writtenForBoot)

	assert.NoError(t, os.WriteFile(flag, nil, 0o644))
	writtenForBoot, err = StartFlagWrittenForBoot(os.ReadFile, flag, "boot-2")
	assert.NoError(t, err)
	assert.False(t, writtenForBoot)

	assert.NoError(t, os.WriteFile(flag, []byte("boot-1"), 0o644))
	writtenForBoot, err = StartFlagWrittenForBoot(os.ReadFile, flag, "boot-2")
	assert.NoError(t, err)
	assert.False(t, writtenForBoot)

	assert.NoError(t, os.WriteFile(flag, []byte("boot-2\n"), 0o644))
	writtenForBoot, err = StartFlagWrittenForBoot(os.ReadFile, flag, "boot-2")
	assert.NoError(t, err)
	assert.True(t, writtenForBoot)
}

func TestStartFlagIsCurrent(t *testing.T) {
	log := logr.Discard()
	useBootID(t, "boot-2")
	flag := filepath.Join(t.TempDir(), "dtk_start_compile")

	assert.False(t, startFlagIsCurrent(log, flag), "missing flag")

	assert.NoError(t, os.WriteFile(flag, []byte("boot-1"), 0o644))
	assert.False(t, startFlagIsCurrent(log, flag), "flag from previous boot")
	data, err := os.ReadFile(flag)
	assert.NoError(t, err, "a stale flag must be left for the driver to replace")
	assert.Equal(t, "boot-1", string(data))

	assert.NoError(t, os.WriteFile(flag, []byte(""), 0o644))
	assert.False(t, startFlagIsCurrent(log, flag), "empty flag")
	_, err = os.Stat(flag)
	assert.NoError(t, err, "an empty flag must not be deleted")

	assert.NoError(t, os.WriteFile(flag, []byte("boot-2"), 0o644))
	assert.True(t, startFlagIsCurrent(log, flag), "flag from current boot")
}

func TestPublishFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dtk_start_compile")
	assert.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
	assert.NoError(t, PublishFlag(path, []byte("boot-2")))

	data, err := os.ReadFile(path)
	assert.NoError(t, err)
	assert.Equal(t, "boot-2", string(data))

	entries, err := os.ReadDir(dir)
	assert.NoError(t, err)
	assert.Len(t, entries, 1, "temporary flag must not be left behind")
}

func TestHasBuiltRPMs(t *testing.T) {
	dir := t.TempDir()
	assert.False(t, HasBuiltRPMs(dir), "empty directory")
	assert.False(t, HasBuiltRPMs(filepath.Join(dir, "missing")), "missing directory")
	assert.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o644))
	assert.False(t, HasBuiltRPMs(dir), "no RPMs")
	assert.NoError(t, os.WriteFile(filepath.Join(dir, "a.rpm"), nil, 0o644))
	assert.True(t, HasBuiltRPMs(dir))
}
