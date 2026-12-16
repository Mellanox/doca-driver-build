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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"

	"github.com/Mellanox/doca-driver-build/entrypoint/internal/config"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/constants"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/dtk"
	cmdMockPkg "github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/cmd/mocks"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/host"
	hostMockPkg "github.com/Mellanox/doca-driver-build/entrypoint/internal/utils/host/mocks"
	"github.com/Mellanox/doca-driver-build/entrypoint/internal/wrappers"
	wrappersMockPkg "github.com/Mellanox/doca-driver-build/entrypoint/internal/wrappers/mocks"
)

var _ = Describe("Driver", func() {
	var (
		dm       *driverMgr
		cmdMock  *cmdMockPkg.Interface
		hostMock *hostMockPkg.Interface
		osMock   *wrappersMockPkg.OSWrapper
		ctx      context.Context
		tempDir  string
		cfg      config.Config
	)

	BeforeEach(func() {
		cmdMock = cmdMockPkg.NewInterface(GinkgoT())
		hostMock = hostMockPkg.NewInterface(GinkgoT())
		osMock = wrappersMockPkg.NewOSWrapper(GinkgoT())
		ctx = context.Background()
		tempDir = GinkgoT().TempDir()

		cfg = config.Config{
			NvidiaNicDriverVer:    "test-version",
			NvidiaNicDriverPath:   "/test/driver/path",
			NvidiaNicContainerVer: "test-container-version",
		}
	})

	Context("patchOpenIBDNVMECheck", func() {
		const path = "/usr/share/mlnx_ofed/mod_load_funcs"
		const old = "for mod in ib_isert nvme_rdma nvmet_rdma nvme rpcrdma xprtrdma ib_srpt"
		const fixed = "for mod in ib_isert nvme_rdma nvmet_rdma rpcrdma xprtrdma ib_srpt"
		const oldNVMeCore = "IS_NVME_CORE_MLNX=`check_mlnx_ofed_module nvme_core || :`"
		const fixedNVMeCore = "IS_NVME_CORE_MLNX=no"
		const nvmeCoreUnload = `if [ "$IS_NVME_CORE_MLNX" = "yes" ]; then`

		BeforeEach(func() {
			cfg.NvidiaNicDriverVer = "26.07-0.7.7.0"
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("patches only the stop-check loop and retains other nvme references", func() {
			input := "nvme elsewhere\n" + old + "; do\n  check_module $mod\ndone\n"
			osMock.EXPECT().ReadFile(path).Return([]byte(input), nil)
			cmdMock.EXPECT().RunCommand(ctx, "sed", "-i", "s/"+old+"/"+fixed+"/", path).Return("", "", nil)
			Expect(dm.patchOpenIBDNVMECheck(ctx)).To(Succeed())
		})

		It("disables the 26.10 nvme_core unload that rmmod's an in-use nvme", func() {
			input := old + "\n" + oldNVMeCore + "\n" + nvmeCoreUnload + "\n"
			osMock.EXPECT().ReadFile(path).Return([]byte(input), nil)
			cmdMock.EXPECT().RunCommand(ctx, "sed", "-i", "s/"+old+"/"+fixed+"/", path).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sed", "-i", "s/"+oldNVMeCore+"/"+fixedNVMeCore+"/", path).Return("", "", nil)
			Expect(dm.patchOpenIBDNVMECheck(ctx)).To(Succeed())
		})

		It("still disables nvme_core unload when the stop check is already patched", func() {
			input := fixed + "\n" + oldNVMeCore + "\n" + nvmeCoreUnload + "\n"
			osMock.EXPECT().ReadFile(path).Return([]byte(input), nil)
			cmdMock.EXPECT().RunCommand(ctx, "sed", "-i", "s/"+oldNVMeCore+"/"+fixedNVMeCore+"/", path).Return("", "", nil)
			Expect(dm.patchOpenIBDNVMECheck(ctx)).To(Succeed())
		})

		It("accepts an already patched precompiled image without writing", func() {
			dm.containerMode = constants.DriverContainerModePrecompiled
			osMock.EXPECT().ReadFile(path).Return([]byte(fixed+"\n"+fixedNVMeCore+"\n"+nvmeCoreUnload), nil)
			Expect(dm.patchOpenIBDNVMECheck(ctx)).To(Succeed())
		})

		DescribeTable("patches affected versions", func(version string) {
			dm.cfg.NvidiaNicDriverVer = version
			osMock.EXPECT().ReadFile(path).Return([]byte(old), nil)
			cmdMock.EXPECT().RunCommand(ctx, "sed", "-i", "s/"+old+"/"+fixed+"/", path).Return("", "", nil)
			Expect(dm.patchOpenIBDNVMECheck(ctx)).To(Succeed())
		}, Entry("26.07", "26.07-0.7.7.0"), Entry("26.10", "26.10-0.6.7.0"), Entry("next year", "27.01-0.1.0.0"))

		DescribeTable("skips unaffected versions without accessing the file", func(version string) {
			dm.cfg.NvidiaNicDriverVer = version
			Expect(dm.patchOpenIBDNVMECheck(ctx)).To(Succeed())
		}, Entry("older", "26.04-1.1.0.0"), Entry("previous year", "25.10-1.0.0.0"),
			Entry("unparseable", "test-version"))

		DescribeTable("rejects unexpected layouts", func(content string) {
			osMock.EXPECT().ReadFile(path).Return([]byte(content), nil)
			Expect(dm.patchOpenIBDNVMECheck(ctx)).To(MatchError(ContainSubstring("unexpected openibd")))
		}, Entry("unknown", "for mod in nvme; do"), Entry("duplicate", old+"\n"+old),
			Entry("mixed", old+"\n"+fixed),
			Entry("nvme_core unload without assignment", old+"\n"+nvmeCoreUnload),
			Entry("assignment without gate", old+"\n"+oldNVMeCore),
			Entry("rewritten gate", old+"\n"+oldNVMeCore+"\nif [ \"$IS_NVME_CORE_MLNX\" = \"no\" ]; then"),
			Entry("variable without known assignment", old+"\nIS_NVME_CORE_MLNX=$(check_nvme_core)\n"+nvmeCoreUnload),
			Entry("duplicate nvme_core assignment", old+"\n"+oldNVMeCore+"\n"+oldNVMeCore+"\n"+nvmeCoreUnload))

		It("fails before unloading when the installed file is missing", func() {
			osMock.EXPECT().ReadFile(path).Return(nil, os.ErrNotExist)
			Expect(dm.restartDriver(ctx)).To(MatchError(ContainSubstring("read openibd NVMe")))
		})

		It("propagates sed failures before unloading", func() {
			osMock.EXPECT().ReadFile(path).Return([]byte(old), nil)
			cmdMock.EXPECT().RunCommand(ctx, "sed", "-i", "s/"+old+"/"+fixed+"/", path).
				Return("", "sed: permission denied", os.ErrPermission)
			Expect(dm.restartDriver(ctx)).To(MatchError(ContainSubstring("patch openibd NVMe")))
		})
	})

	Context("New", func() {
		It("should create a new driver manager instance", func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			Expect(dm).NotTo(BeNil())
			Expect(dm.cfg).To(Equal(cfg))
			Expect(dm.containerMode).To(Equal(constants.DriverContainerModeSources))
			Expect(dm.cmd).To(Equal(cmdMock))
			Expect(dm.host).To(Equal(hostMock))
			Expect(dm.os).To(Equal(osMock))
		})
	})

	Context("PreStart", func() {
		Context("when container mode is sources", func() {
			BeforeEach(func() {
				dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
			})

			It("should succeed when all required fields are set", func() {
				// Mock updateCACertificates call
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

				// Mock the main PreStart logic
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "update").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "gcc-11").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/usr/bin/gcc-11", "200").Return("", "", nil)

				err := dm.PreStart(ctx)
				Expect(err).NotTo(HaveOccurred())
			})

			It("should fail when NVIDIA_NIC_DRIVER_PATH is not set", func() {
				cfg.NvidiaNicDriverPath = ""
				dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

				// Mock updateCACertificates call
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

				err := dm.PreStart(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("NVIDIA_NIC_DRIVER_PATH environment variable must be set"))
			})

			It("should validate driver inventory path when set", func() {
				inventoryDir := filepath.Join(tempDir, "inventory")
				Expect(os.MkdirAll(inventoryDir, 0755)).To(Succeed())
				cfg.NvidiaNicDriversInventoryPath = inventoryDir
				dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

				// Mock updateCACertificates call
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

				// Mock the main PreStart logic
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "update").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "gcc-11").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/usr/bin/gcc-11", "200").Return("", "", nil)

				err := dm.PreStart(ctx)
				Expect(err).NotTo(HaveOccurred())
			})

			It("should fail when driver inventory path is not a directory", func() {
				inventoryFile := filepath.Join(tempDir, "inventory")
				Expect(os.WriteFile(inventoryFile, []byte("test"), 0644)).To(Succeed())
				cfg.NvidiaNicDriversInventoryPath = inventoryFile
				dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

				// Mock updateCACertificates call
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

				// Mock the main PreStart logic
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "update").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "gcc-11").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/usr/bin/gcc-11", "200").Return("", "", nil)

				err := dm.PreStart(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("NVIDIA_NIC_DRIVERS_INVENTORY_PATH is not a dir"))
			})

			It("should fail when driver inventory path is not accessible", func() {
				cfg.NvidiaNicDriversInventoryPath = "/nonexistent/path"
				dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

				// Mock updateCACertificates call
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

				// Mock the main PreStart logic
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "update").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "gcc-11").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/usr/bin/gcc-11", "200").Return("", "", nil)

				err := dm.PreStart(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("no such file or directory"))
			})
		})

		Context("when container mode is precompiled", func() {
			BeforeEach(func() {
				dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)
			})

			It("should succeed without additional validation", func() {
				// Mock updateCACertificates call
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

				err := dm.PreStart(ctx)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		Context("when container mode is unknown", func() {
			BeforeEach(func() {
				dm = New("unknown", cfg, cmdMock, hostMock, osMock).(*driverMgr)
			})

			It("should return an error", func() {
				// Mock updateCACertificates call
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

				err := dm.PreStart(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("unknown containerMode"))
			})
		})
	})

	Context("prepareGCC", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		Context("when OS type is OpenShift", func() {
			It("should skip GCC setup and return nil", func() {
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeOpenShift, nil)

				err := dm.prepareGCC(ctx)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		Context("when host.GetOSType returns error", func() {
			It("should return error", func() {
				expectedErr := errors.New("failed to get OS type")
				hostMock.EXPECT().GetOSType(ctx).Return("", expectedErr)

				err := dm.prepareGCC(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to get OS type"))
			})
		})

		Context("when os.ReadFile fails to read /proc/version", func() {
			It("should return error", func() {
				expectedErr := errors.New("failed to read file")
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return(nil, expectedErr)

				err := dm.prepareGCC(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to read /proc/version"))
			})
		})

		Context("when no GCC version can be extracted from /proc/version", func() {
			It("should return nil without error", func() {
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (clang version 9.3.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)

				err := dm.prepareGCC(ctx)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		Context("when OS type is Ubuntu", func() {
			It("should install gcc-X package and set up alternatives", func() {
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)

				// Mock apt-get update
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "update").Return("", "", nil)
				// Mock apt-get install gcc-11
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "gcc-11").Return("", "", nil)
				// Mock update-alternatives
				cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/usr/bin/gcc-11", "200").Return("", "", nil)

				err := dm.prepareGCC(ctx)
				Expect(err).NotTo(HaveOccurred())
			})

			It("should return error when apt-get update fails", func() {
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)

				expectedErr := errors.New("apt-get update failed")
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "update").Return("", "", expectedErr)

				err := dm.prepareGCC(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to update apt packages"))
			})

			It("should return error when apt-get install fails", func() {
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)

				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "update").Return("", "", nil)
				expectedErr := errors.New("apt-get install failed")
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "gcc-11").Return("", "", expectedErr)

				err := dm.prepareGCC(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to install gcc-11"))
			})

			It("should return error when update-alternatives fails", func() {
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)

				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "update").Return("", "", nil)
				cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "gcc-11").Return("", "", nil)
				expectedErr := errors.New("update-alternatives failed")
				cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/usr/bin/gcc-11", "200").Return("", "", expectedErr)

				err := dm.prepareGCC(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to set up GCC alternatives"))
			})
		})

		Context("when OS type is SLES", func() {
			It("should install gccX package and set up alternatives", func() {
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeSLES, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.3.18-59.27-default (gcc version 9.2.1 20190903) #1 SMP Wed Aug 14 12:54:40 UTC 2019"), nil)

				// Mock prepareSLESReposDir
				osMock.EXPECT().RemoveAll(slesWritableReposDir).Return(nil)
				osMock.EXPECT().MkdirAll(slesWritableReposDir, os.FileMode(0o700)).Return(nil)
				osMock.EXPECT().ReadDir(slesDefaultReposDir).Return([]os.DirEntry{}, nil)

				// Mock zypper install
				cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", slesWritableReposDir, "install", "--no-recommends", "gcc9").Return("", "", nil)
				// Mock update-alternatives
				cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/usr/bin/gcc-9", "200").Return("", "", nil)

				err := dm.prepareGCC(ctx)
				Expect(err).NotTo(HaveOccurred())
			})

			It("should return error when zypper install fails", func() {
				hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeSLES, nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.3.18-59.27-default (gcc version 9.2.1 20190903) #1 SMP Wed Aug 14 12:54:40 UTC 2019"), nil)

				// Mock prepareSLESReposDir
				osMock.EXPECT().RemoveAll(slesWritableReposDir).Return(nil)
				osMock.EXPECT().MkdirAll(slesWritableReposDir, os.FileMode(0o700)).Return(nil)
				osMock.EXPECT().ReadDir(slesDefaultReposDir).Return([]os.DirEntry{}, nil)

				expectedErr := errors.New("zypper install failed")
				cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", slesWritableReposDir, "install", "--no-recommends", "gcc9").Return("", "", expectedErr)

				err := dm.prepareGCC(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to install gcc9"))
			})
		})

		Context("when OS type is RedHat", func() {
			Context("when gcc-toolset is available", func() {
				It("should install gcc-toolset and set up alternatives", func() {
					hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)
					osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 4.18.0-477.13.1.el8_8.x86_64 (mockbuild@kbuilder.bsys.centos.org) (gcc version 8.5.0 20210514) #1 SMP Wed Oct 11 14:12:32 UTC 2023"), nil)

					// Mock dnf list available (success - toolset available)
					cmdMock.EXPECT().RunCommand(ctx, "dnf", "list", "available", "gcc-toolset-8").Return("", "", nil)
					// Mock dnf install gcc-toolset
					cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "install", "gcc-toolset-8").Return("", "", nil)
					// Mock update-alternatives
					cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/opt/rh/gcc-toolset-8/root/usr/bin/gcc", "200").Return("", "", nil)

					err := dm.prepareGCC(ctx)
					Expect(err).NotTo(HaveOccurred())
				})

				It("should return error when dnf install gcc-toolset fails", func() {
					hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)
					osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 4.18.0-477.13.1.el8_8.x86_64 (mockbuild@kbuilder.bsys.centos.org) (gcc version 8.5.0 20210514) #1 SMP Wed Oct 11 14:12:32 UTC 2023"), nil)

					cmdMock.EXPECT().RunCommand(ctx, "dnf", "list", "available", "gcc-toolset-8").Return("", "", nil)
					expectedErr := errors.New("dnf install failed")
					cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "install", "gcc-toolset-8").Return("", "", expectedErr)

					err := dm.prepareGCC(ctx)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("failed to install gcc-toolset-8"))
				})
			})

			Context("when gcc-toolset is not available", func() {
				It("should fall back to default gcc package", func() {
					hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)
					osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 4.18.0-477.13.1.el8_8.x86_64 (mockbuild@kbuilder.bsys.centos.org) (gcc version 8.5.0 20210514) #1 SMP Wed Oct 11 14:12:32 UTC 2023"), nil)

					// Mock dnf list available (failure - toolset not available)
					expectedErr := errors.New("package not found")
					cmdMock.EXPECT().RunCommand(ctx, "dnf", "list", "available", "gcc-toolset-8").Return("", "", expectedErr)
					// Mock dnf install gcc
					cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "install", "gcc").Return("", "", nil)
					// Mock update-alternatives
					cmdMock.EXPECT().RunCommand(ctx, "update-alternatives", "--install", "/usr/bin/gcc", "gcc", "/usr/bin/gcc", "200").Return("", "", nil)

					err := dm.prepareGCC(ctx)
					Expect(err).NotTo(HaveOccurred())
				})

				It("should return error when dnf install gcc fails", func() {
					hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)
					osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 4.18.0-477.13.1.el8_8.x86_64 (mockbuild@kbuilder.bsys.centos.org) (gcc version 8.5.0 20210514) #1 SMP Wed Oct 11 14:12:32 UTC 2023"), nil)

					expectedErr := errors.New("package not found")
					cmdMock.EXPECT().RunCommand(ctx, "dnf", "list", "available", "gcc-toolset-8").Return("", "", expectedErr)
					expectedErr2 := errors.New("dnf install gcc failed")
					cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "install", "gcc").Return("", "", expectedErr2)

					err := dm.prepareGCC(ctx)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("failed to install gcc"))
				})
			})
		})

		Context("when OS type is unsupported", func() {
			It("should return error", func() {
				hostMock.EXPECT().GetOSType(ctx).Return("unsupported-os", nil)
				osMock.EXPECT().ReadFile("/proc/version").Return([]byte("Linux version 5.4.0-74-generic (buildd@lcy01-amd64-001) (gcc version 11.5.0) #83-Ubuntu SMP Sat May 8 02:35:39 UTC 2021"), nil)

				err := dm.prepareGCC(ctx)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("unsupported OS type: unsupported-os"))
			})
		})
	})

	Context("installUbuntuPrerequisites", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})
		It("should install prerequisites for standard kernel", func() {
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			err := dm.installUbuntuPrerequisites(ctx, "5.4.0-42-generic")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should copy APT configuration for RT kernel", func() {
			cmdMock.EXPECT().RunCommand(ctx, "cp", "-r", "/host/etc/apt/*", "/etc/apt/").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-realtime").Return("", "", nil)

			err := dm.installUbuntuPrerequisites(ctx, "5.4.0-42-realtime")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when APT update fails", func() {
			expectedError := errors.New("apt update failed")
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", expectedError)

			err := dm.installUbuntuPrerequisites(ctx, "5.4.0-42-generic")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to update apt packages"))
		})

		It("should return error when package installation fails", func() {
			expectedError := errors.New("package install failed")
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", expectedError)

			err := dm.installUbuntuPrerequisites(ctx, "5.4.0-42-generic")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to install Ubuntu prerequisites"))
		})

		It("should return error when APT configuration copy fails for RT kernel", func() {
			expectedError := errors.New("copy failed")
			cmdMock.EXPECT().RunCommand(ctx, "cp", "-r", "/host/etc/apt/*", "/etc/apt/").Return("", "", expectedError)

			err := dm.installUbuntuPrerequisites(ctx, "5.4.0-42-realtime")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to copy APT configuration from host"))
		})
	})

	Context("prepareSLESReposDir", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should copy repo files and skip subdirectories, then cache the directory", func() {
			entries := []os.DirEntry{
				mockDirEntry{name: "SLES.repo", isDir: false},
				mockDirEntry{name: "subdir", isDir: true},
			}
			osMock.EXPECT().RemoveAll(slesWritableReposDir).Return(nil).Once()
			osMock.EXPECT().MkdirAll(slesWritableReposDir, os.FileMode(0o700)).Return(nil).Once()
			osMock.EXPECT().ReadDir(slesDefaultReposDir).Return(entries, nil).Once()
			osMock.EXPECT().ReadFile("/etc/zypp/repos.d/SLES.repo").Return([]byte("[SLES]\nenabled=1\n"), nil).Once()
			osMock.EXPECT().WriteFile("/tmp/zypp-repos.d/SLES.repo", []byte("[SLES]\nenabled=1\n"), os.FileMode(0o600)).Return(nil).Once()

			dir, err := dm.prepareSLESReposDir(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(dir).To(Equal(slesWritableReposDir))

			// Second call should return cached path without touching the filesystem again
			dir2, err := dm.prepareSLESReposDir(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(dir2).To(Equal(slesWritableReposDir))
		})

		It("should succeed with empty writable directory when /etc/zypp/repos.d does not exist", func() {
			osMock.EXPECT().RemoveAll(slesWritableReposDir).Return(nil)
			osMock.EXPECT().MkdirAll(slesWritableReposDir, os.FileMode(0o700)).Return(nil)
			osMock.EXPECT().ReadDir(slesDefaultReposDir).Return(nil, os.ErrNotExist)

			dir, err := dm.prepareSLESReposDir(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(dir).To(Equal(slesWritableReposDir))
		})

		It("should return error when ReadDir fails with unexpected error", func() {
			osMock.EXPECT().RemoveAll(slesWritableReposDir).Return(nil)
			osMock.EXPECT().MkdirAll(slesWritableReposDir, os.FileMode(0o700)).Return(nil)
			osMock.EXPECT().ReadDir(slesDefaultReposDir).Return(nil, errors.New("permission denied"))

			_, err := dm.prepareSLESReposDir(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to read SLES repos directory"))
		})

		It("should allow zypper refresh to write generated repo files when source repos.d is read-only", func() {
			tmpRoot := GinkgoT().TempDir()
			roSrcDir := filepath.Join(tmpRoot, "etc-zypp-repos.d")
			rwDstDir := filepath.Join(tmpRoot, "tmp-zypp-repos.d")

			Expect(os.MkdirAll(roSrcDir, 0o755)).To(Succeed())
			origRepoContent := []byte("[SLES-16.0-Install]\nenabled=1\nbaseurl=http://webrepo/SLES/16.0\n")
			Expect(os.WriteFile(filepath.Join(roSrcDir, "SLES-16.0.repo"), origRepoContent, 0o644)).To(Succeed())
			// Make source repos.d read-only to simulate -v /etc/zypp:/etc/zypp:ro
			Expect(os.Chmod(roSrcDir, 0o555)).To(Succeed())
			DeferCleanup(func() {
				_ = os.Chmod(roSrcDir, 0o755)
			})

			origDefault := slesDefaultReposDir
			origWritable := slesWritableReposDir
			slesDefaultReposDir = roSrcDir
			slesWritableReposDir = rwDstDir
			DeferCleanup(func() {
				slesDefaultReposDir = origDefault
				slesWritableReposDir = origWritable
			})

			// Use the real OS wrapper so the file copy and read-only enforcement are exercised
			realDM := New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, wrappers.NewOS()).(*driverMgr)

			generatedRepoName := "container-suseconnect-zypp:SLE-Product-SLES-16.0.repo"
			generatedRepoContent := []byte("[container-suseconnect-zypp:SLE-Product-SLES-16.0]\nenabled=1\n")

			// Simulate zypper refreshing container-suseconnect-zypp and writing a generated .repo
			// file into the directory passed via --reposd-dir.
			cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", rwDstDir, "install", "--no-recommends", "gcc13").
				RunAndReturn(func(_ context.Context, _ string, args ...string) (string, string, error) {
					reposDir := args[2]
					writeErr := os.WriteFile(filepath.Join(reposDir, generatedRepoName), generatedRepoContent, 0o644)
					return "", "", writeErr
				}).Once()

			// Second zypper call should reuse rwDstDir without wiping the generated .repo file
			cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", rwDstDir, "install", "--no-recommends", "kernel-default-devel=6.12.0-160000.41").
				Return("", "", nil).Once()

			_, _, err := realDM.installGCCSLES(ctx, 13)
			Expect(err).NotTo(HaveOccurred())

			err = realDM.installSLESPrerequisites(ctx, "6.12.0-160000.41-default")
			Expect(err).NotTo(HaveOccurred())

			// Original repo file was copied to the writable directory
			copiedData, err := os.ReadFile(filepath.Join(rwDstDir, "SLES-16.0.repo"))
			Expect(err).NotTo(HaveOccurred())
			Expect(copiedData).To(Equal(origRepoContent))

			// Generated repo file landed in the writable directory and survived the second zypper call
			genData, err := os.ReadFile(filepath.Join(rwDstDir, generatedRepoName))
			Expect(err).NotTo(HaveOccurred())
			Expect(genData).To(Equal(generatedRepoContent))

			// Original read-only directory was not modified
			srcEntries, err := os.ReadDir(roSrcDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(srcEntries).To(HaveLen(1))
			Expect(srcEntries[0].Name()).To(Equal("SLES-16.0.repo"))
		})
	})

	Context("installSLESPrerequisites", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		expectPrepareSLESReposDir := func() {
			osMock.EXPECT().RemoveAll(slesWritableReposDir).Return(nil)
			osMock.EXPECT().MkdirAll(slesWritableReposDir, os.FileMode(0o700)).Return(nil)
			osMock.EXPECT().ReadDir(slesDefaultReposDir).Return([]os.DirEntry{}, nil)
		}

		It("should install prerequisites for standard SLES kernel", func() {
			expectPrepareSLESReposDir()
			cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", slesWritableReposDir, "install", "--no-recommends", "kernel-default-devel=5.4.0-42").Return("", "", nil)

			err := dm.installSLESPrerequisites(ctx, "5.4.0-42-default")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should install prerequisites for kernel without -default suffix", func() {
			expectPrepareSLESReposDir()
			cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", slesWritableReposDir, "install", "--no-recommends", "kernel-default-devel=5.4.0-42").Return("", "", nil)

			err := dm.installSLESPrerequisites(ctx, "5.4.0-42")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when zypper install fails", func() {
			expectPrepareSLESReposDir()
			expectedError := errors.New("zypper install failed")
			cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", slesWritableReposDir, "install", "--no-recommends", "kernel-default-devel=5.4.0-42").Return("", "", expectedError)

			err := dm.installSLESPrerequisites(ctx, "5.4.0-42-default")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to install SLES prerequisites"))
		})

		It("should handle complex kernel version with multiple dashes", func() {
			expectPrepareSLESReposDir()
			cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", slesWritableReposDir, "install", "--no-recommends", "kernel-default-devel=5.4.0-42.1-1").Return("", "", nil)

			err := dm.installSLESPrerequisites(ctx, "5.4.0-42.1-1-default")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle kernel version with no -default suffix", func() {
			expectPrepareSLESReposDir()
			cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", slesWritableReposDir, "install", "--no-recommends", "kernel-default-devel=5.4.0-42").Return("", "", nil)

			err := dm.installSLESPrerequisites(ctx, "5.4.0-42")
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("getArchitecture", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should return architecture from uname -m", func() {
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			arch := dm.getArchitecture(ctx)
			Expect(arch).To(Equal("x86_64"))
		})

		It("should return x86_64 fallback when uname fails", func() {
			expectedError := errors.New("uname failed")
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("", "", expectedError)

			arch := dm.getArchitecture(ctx)
			Expect(arch).To(Equal("x86_64"))
		})

		It("should trim whitespace from uname output", func() {
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("  aarch64  ", "", nil)

			arch := dm.getArchitecture(ctx)
			Expect(arch).To(Equal("aarch64"))
		})

		It("should handle different architectures", func() {
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("arm64", "", nil)

			arch := dm.getArchitecture(ctx)
			Expect(arch).To(Equal("arm64"))
		})
	})

	Context("getPackageSuffix", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should return -modules for Ubuntu when DKMS is disabled", func() {
			suffix := dm.getPackageSuffix(constants.OSTypeUbuntu)
			Expect(suffix).To(Equal("-modules"))
		})

		It("should return -dkms for Ubuntu when DKMS is enabled", func() {
			cfg.UseDKMS = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			suffix := dm.getPackageSuffix(constants.OSTypeUbuntu)
			Expect(suffix).To(Equal("-dkms"))
		})

		It("should return empty string for SLES", func() {
			suffix := dm.getPackageSuffix(constants.OSTypeSLES)
			Expect(suffix).To(Equal(""))
		})

		It("should return empty string for RedHat", func() {
			suffix := dm.getPackageSuffix(constants.OSTypeRedHat)
			Expect(suffix).To(Equal(""))
		})

		It("should return empty string for OpenShift", func() {
			suffix := dm.getPackageSuffix(constants.OSTypeOpenShift)
			Expect(suffix).To(Equal(""))
		})

		It("should return empty string for unknown OS", func() {
			suffix := dm.getPackageSuffix("unknown")
			Expect(suffix).To(Equal(""))
		})
	})

	Context("getBuildFlagsForOS", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should include --without-dkms for Ubuntu when UseDKMS is false", func() {
			cfg.UseDKMS = false
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getBuildFlagsForOS(constants.OSTypeUbuntu, "5.4.0-42-generic")
			Expect(flags).To(ContainElement("--without-dkms"))
			Expect(flags).To(ContainElement("--disable-kmp"))
		})

		It("should exclude --without-dkms for Ubuntu when UseDKMS is true", func() {
			cfg.UseDKMS = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getBuildFlagsForOS(constants.OSTypeUbuntu, "5.4.0-42-generic")
			Expect(flags).NotTo(ContainElement("--without-dkms"))
			Expect(flags).To(ContainElement("--disable-kmp"))
		})

		It("should include --without-dkms for SLES when UseDKMS is false", func() {
			cfg.UseDKMS = false
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getBuildFlagsForOS(constants.OSTypeSLES, "5.4.0-42-default")
			Expect(flags).To(ContainElement("--without-dkms"))
			Expect(flags).To(ContainElement("--disable-kmp"))
			Expect(flags).To(ContainElement("--kernel-sources"))
		})

		It("should exclude --without-dkms for SLES when UseDKMS is true", func() {
			cfg.UseDKMS = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getBuildFlagsForOS(constants.OSTypeSLES, "5.4.0-42-default")
			Expect(flags).NotTo(ContainElement("--without-dkms"))
			Expect(flags).To(ContainElement("--disable-kmp"))
			Expect(flags).To(ContainElement("--kernel-sources"))
		})

		It("should include --without-dkms for RedHat when UseDKMS is false", func() {
			cfg.UseDKMS = false
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getBuildFlagsForOS(constants.OSTypeRedHat, "5.4.0-42")
			Expect(flags).To(ContainElement("--without-dkms"))
			Expect(flags).To(ContainElement("--disable-kmp"))
		})

		It("should exclude --without-dkms for RedHat when UseDKMS is true", func() {
			cfg.UseDKMS = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getBuildFlagsForOS(constants.OSTypeRedHat, "5.4.0-42")
			Expect(flags).NotTo(ContainElement("--without-dkms"))
			Expect(flags).To(ContainElement("--disable-kmp"))
		})
	})

	Context("getDistroFlagsForOS", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should pass explicit distro for RedHat", func() {
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     9,
				FullVersion:      "9.8",
				OpenShiftVersion: "",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)

			flags, err := dm.getDistroFlagsForOS(ctx, constants.OSTypeRedHat)
			Expect(err).NotTo(HaveOccurred())
			Expect(flags).To(Equal([]string{"--distro", "rhel9.8"}))
		})

		It("should not pass explicit distro for OpenShift", func() {
			flags, err := dm.getDistroFlagsForOS(ctx, constants.OSTypeOpenShift)
			Expect(err).NotTo(HaveOccurred())
			Expect(flags).To(BeEmpty())
		})

		It("should return RedHat version errors", func() {
			expectedError := errors.New("failed to parse version")
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(nil, expectedError)

			flags, err := dm.getDistroFlagsForOS(ctx, constants.OSTypeRedHat)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get RedHat version info for driver build"))
			Expect(flags).To(BeNil())
		})
	})

	Context("ensureRedHatHostModuleTree", func() {
		const kernelVersion = "5.14.0-687.5.3.el9_8.x86_64"

		var (
			ofedTree       string
			hostModulesDir string
			hostExtraDir   string
			hostOfedTree   string
		)

		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
			ofedTree = filepath.Join("/lib/modules", kernelVersion, "extra", "mlnx-ofa_kernel")
			hostModulesDir = filepath.Join("/host/lib/modules", kernelVersion)
			hostExtraDir = filepath.Join(hostModulesDir, "extra")
			hostOfedTree = filepath.Join(hostExtraDir, "mlnx-ofa_kernel")
		})

		It("should skip non-RedHat systems", func() {
			err := dm.ensureRedHatHostModuleTree(ctx, kernelVersion, constants.OSTypeOpenShift)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip when the container OFED tree is missing", func() {
			osMock.EXPECT().Stat(ofedTree).Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat(hostOfedTree).Return(nil, os.ErrNotExist)

			err := dm.ensureRedHatHostModuleTree(ctx, kernelVersion, constants.OSTypeRedHat)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should restore the symlink when the container OFED tree is missing but the host tree exists", func() {
			tmpOfedTree := ofedTree + ".tmp"
			osMock.EXPECT().Stat(ofedTree).Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat(hostOfedTree).Return(nil, nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", filepath.Dir(ofedTree)).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", tmpOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ln", "-s", hostOfedTree, tmpOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", ofedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mv", "-T", tmpOfedTree, ofedTree).Return("", "", nil)

			err := dm.ensureRedHatHostModuleTree(ctx, kernelVersion, constants.OSTypeRedHat)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip when the host module tree is missing", func() {
			osMock.EXPECT().Stat(ofedTree).Return(nil, nil)
			osMock.EXPECT().Stat(hostModulesDir).Return(nil, os.ErrNotExist)

			err := dm.ensureRedHatHostModuleTree(ctx, kernelVersion, constants.OSTypeRedHat)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip when the OFED tree already resolves to the host tree", func() {
			osMock.EXPECT().Stat(ofedTree).Return(nil, nil)
			osMock.EXPECT().Stat(hostModulesDir).Return(nil, nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "-f", ofedTree).Return(hostOfedTree+"\n", "", nil)

			err := dm.ensureRedHatHostModuleTree(ctx, kernelVersion, constants.OSTypeRedHat)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should copy, relabel, and link the OFED tree through the host module tree", func() {
			tmpOfedTree := ofedTree + ".tmp"
			osMock.EXPECT().Stat(ofedTree).Return(nil, nil)
			osMock.EXPECT().Stat(hostModulesDir).Return(nil, nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "-f", ofedTree).Return(ofedTree+"\n", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", hostExtraDir).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", hostOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "-a", ofedTree, hostExtraDir+"/").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "chcon", "-R", "-t", "modules_object_t", hostOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "-b", "/host", kernelVersion).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", filepath.Dir(ofedTree)).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", tmpOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ln", "-s", hostOfedTree, tmpOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", ofedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mv", "-T", tmpOfedTree, ofedTree).Return("", "", nil)

			err := dm.ensureRedHatHostModuleTree(ctx, kernelVersion, constants.OSTypeRedHat)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should continue when relabeling fails", func() {
			tmpOfedTree := ofedTree + ".tmp"
			expectedError := errors.New("chcon failed")
			osMock.EXPECT().Stat(ofedTree).Return(nil, nil)
			osMock.EXPECT().Stat(hostModulesDir).Return(nil, nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "-f", ofedTree).Return(ofedTree+"\n", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", hostExtraDir).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", hostOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "-a", ofedTree, hostExtraDir+"/").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "chcon", "-R", "-t", "modules_object_t", hostOfedTree).Return("", "", expectedError)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "-b", "/host", kernelVersion).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", filepath.Dir(ofedTree)).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", tmpOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ln", "-s", hostOfedTree, tmpOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", ofedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mv", "-T", tmpOfedTree, ofedTree).Return("", "", nil)

			err := dm.ensureRedHatHostModuleTree(ctx, kernelVersion, constants.OSTypeRedHat)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return an error when host depmod fails", func() {
			expectedError := errors.New("depmod failed")
			osMock.EXPECT().Stat(ofedTree).Return(nil, nil)
			osMock.EXPECT().Stat(hostModulesDir).Return(nil, nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "-f", ofedTree).Return(ofedTree+"\n", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", hostExtraDir).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "rm", "-rf", hostOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "-a", ofedTree, hostExtraDir+"/").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "chcon", "-R", "-t", "modules_object_t", hostOfedTree).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "-b", "/host", kernelVersion).Return("", "", expectedError)

			err := dm.ensureRedHatHostModuleTree(ctx, kernelVersion, constants.OSTypeRedHat)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to run host depmod"))
		})
	})

	Context("getAppendDriverBuildFlags", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should return additional flags when EnableNfsRdma is false for Ubuntu", func() {
			cfg.EnableNfsRdma = false
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getAppendDriverBuildFlags(constants.OSTypeUbuntu)
			Expect(flags).To(Equal([]string{
				"--without-mlnx-nfsrdma-modules",
				"--without-mlnx-nvme-modules",
			}))
		})

		It("should return DKMS package flags when EnableNfsRdma is false for Ubuntu with DKMS enabled", func() {
			cfg.EnableNfsRdma = false
			cfg.UseDKMS = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getAppendDriverBuildFlags(constants.OSTypeUbuntu)
			Expect(flags).To(Equal([]string{
				"--without-mlnx-nfsrdma-dkms",
				"--without-mlnx-nvme-dkms",
			}))
		})

		It("should return additional flags when EnableNfsRdma is false for SLES", func() {
			cfg.EnableNfsRdma = false
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getAppendDriverBuildFlags(constants.OSTypeSLES)
			Expect(flags).To(Equal([]string{
				"--without-mlnx-nfsrdma",
				"--without-mlnx-nvme",
			}))
		})

		It("should return additional flags when EnableNfsRdma is false for RedHat", func() {
			cfg.EnableNfsRdma = false
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getAppendDriverBuildFlags(constants.OSTypeRedHat)
			Expect(flags).To(Equal([]string{
				"--without-mlnx-nfsrdma",
				"--without-mlnx-nvme",
			}))
		})

		It("should return empty flags when EnableNfsRdma is true", func() {
			cfg.EnableNfsRdma = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			flags := dm.getAppendDriverBuildFlags(constants.OSTypeUbuntu)
			Expect(flags).To(BeEmpty())
		})
	})

	Context("installRedHatPrerequisites", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should install prerequisites for standard RedHat kernel", func() {
			// Mock GetRedHatVersionInfo
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     8,
				FullVersion:      "8.4",
				OpenShiftVersion: "",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)

			// Mock getArchitecture call for EUS setup
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupEUSRepositories - EUS is available for 8.4
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-8-for-x86_64-baseos-eus-rpms").Return("", "", nil)

			// Mock build directory check - not present, so kernel packages will be installed
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42/build").Return(nil, os.ErrNotExist)

			// Mock getArchitecture call for kernel packages
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock installKernelPackages - packages are installed one by one
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-headers-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-core-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "--allowerasing").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "kernel-modules-5.4.0-42").Return("", "", nil)

			// Mock installRedHatDependencies
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=8.4").Return("", "", nil)

			err := dm.installRedHatPrerequisites(ctx, "5.4.0-42")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should install prerequisites for OpenShift with RHOCP repos", func() {
			// Mock GetRedHatVersionInfo for OpenShift
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     8,
				FullVersion:      "8.4",
				OpenShiftVersion: "4.9",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)

			// Mock getArchitecture call for OpenShift setup
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupOpenShiftRepositories
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhocp-4.9-for-rhel-8-x86_64-rpms").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=8.4").Return("", "", nil)

			// Mock getArchitecture call for EUS setup
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupEUSRepositories - EUS is available for 8.4
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-8-for-x86_64-baseos-eus-rpms").Return("", "", nil)

			// Mock build directory check - not present, so kernel packages will be installed
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42/build").Return(nil, os.ErrNotExist)

			// Mock getArchitecture call for kernel packages
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock installKernelPackages - packages are installed one by one
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-headers-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-core-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "--allowerasing").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "kernel-modules-5.4.0-42").Return("", "", nil)

			// Mock installRedHatDependencies
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=8.4").Return("", "", nil)

			err := dm.installRedHatPrerequisites(ctx, "5.4.0-42")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should install prerequisites for RT kernel", func() {
			// Mock GetRedHatVersionInfo
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     8,
				FullVersion:      "8.4",
				OpenShiftVersion: "",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)

			// Mock getArchitecture call for EUS setup
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupEUSRepositories - EUS is available for 8.4
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-8-for-x86_64-baseos-eus-rpms").Return("", "", nil)

			// Mock build directory check - not present, so kernel packages will be installed
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42.rt7.313.x86_64/build").Return(nil, os.ErrNotExist)

			// Mock getArchitecture call for kernel packages
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupSpecialKernelRepos for RT kernel
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/host/etc/yum.repos.d/redhat.repo", "/etc/yum.repos.d/").Return("", "", nil)

			// Mock installKernelPackages for RT kernel
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "install", "kernel-rt-devel-5.4.0-42.rt7.313.x86_64", "kernel-rt-modules-5.4.0-42.rt7.313.x86_64").Return("", "", nil)

			// Mock installRedHatDependencies
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=8.4").Return("", "", nil)

			err := dm.installRedHatPrerequisites(ctx, "5.4.0-42.rt7.313.x86_64")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should install prerequisites for RHEL 9 RT kernel", func() {
			// RHEL 9 RT kernels report the flavor after the arch: <version>.<arch>+rt
			kernelVersion := "5.14.0-362.13.1.el9_3.x86_64+rt"
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion: 9,
				FullVersion:  "9.3",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			osMock.EXPECT().Stat("/lib/modules/"+kernelVersion+"/build").Return(nil, os.ErrNotExist)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/host/etc/yum.repos.d/redhat.repo", "/etc/yum.repos.d/").Return("", "", nil)

			// The packages are named without the "+rt" flavor suffix
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "install",
				"kernel-rt-devel-5.14.0-362.13.1.el9_3.x86_64", "kernel-rt-modules-5.14.0-362.13.1.el9_3.x86_64").Return("", "", nil)

			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=9.3", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=9.3").Return("", "", nil)

			err := dm.installRedHatPrerequisites(ctx, kernelVersion)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should install prerequisites for RHEL 9 64k kernel on aarch64", func() {
			// RHEL 9 64k kernels report the flavor after the arch: <version>.<arch>+64k
			kernelVersion := "5.14.0-427.13.1.el9_4.aarch64+64k"
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion: 9,
				FullVersion:  "9.4",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("aarch64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-9-for-aarch64-baseos-eus-rpms").Return("", "", nil)
			osMock.EXPECT().Stat("/lib/modules/"+kernelVersion+"/build").Return(nil, os.ErrNotExist)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/host/etc/yum.repos.d/redhat.repo", "/etc/yum.repos.d/").Return("", "", nil)

			// The packages are named without the "+64k" flavor suffix
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "install",
				"kernel-64k-devel-5.14.0-427.13.1.el9_4.aarch64", "kernel-64k-modules-5.14.0-427.13.1.el9_4.aarch64").Return("", "", nil)

			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=9.4", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=9.4").Return("", "", nil)

			err := dm.installRedHatPrerequisites(ctx, kernelVersion)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should install prerequisites for RHEL 9 RT 64k kernel on aarch64", func() {
			// uname -r reports the RT 64k flavor as <version>.<arch>+rt-64k
			kernelVersion := "5.14.0-570.12.1.el9_6.aarch64+rt-64k"
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion: 9,
				FullVersion:  "9.6",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("aarch64", "", nil)
			osMock.EXPECT().Stat("/lib/modules/"+kernelVersion+"/build").Return(nil, os.ErrNotExist)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/host/etc/yum.repos.d/redhat.repo", "/etc/yum.repos.d/").Return("", "", nil)

			// The packages are kernel-rt-64k-*, named without the "+rt-64k" flavor suffix
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "install",
				"kernel-rt-64k-devel-5.14.0-570.12.1.el9_6.aarch64",
				"kernel-rt-64k-modules-5.14.0-570.12.1.el9_6.aarch64").Return("", "", nil)

			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=9.6", "install",
				"elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=9.6").Return("", "", nil)

			err := dm.installRedHatPrerequisites(ctx, kernelVersion)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should install prerequisites for 64k kernel", func() {
			// Mock GetRedHatVersionInfo
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     8,
				FullVersion:      "8.4",
				OpenShiftVersion: "",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)

			// Mock getArchitecture call for EUS setup
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupEUSRepositories - EUS is available for 8.4
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-8-for-x86_64-baseos-eus-rpms").Return("", "", nil)

			// Mock build directory check - not present, so kernel packages will be installed
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42.64k.x86_64/build").Return(nil, os.ErrNotExist)

			// Mock getArchitecture call for kernel packages
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupSpecialKernelRepos for 64k kernel
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/host/etc/yum.repos.d/redhat.repo", "/etc/yum.repos.d/").Return("", "", nil)

			// Mock installKernelPackages for 64k kernel
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "install", "kernel-64k-devel-5.4.0-42.64k.x86_64", "kernel-64k-modules-5.4.0-42.64k.x86_64").Return("", "", nil)

			// Mock installRedHatDependencies
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=8.4").Return("", "", nil)

			err := dm.installRedHatPrerequisites(ctx, "5.4.0-42.64k.x86_64")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when GetRedHatVersionInfo fails", func() {
			expectedError := errors.New("failed to get version info")
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(nil, expectedError)

			err := dm.installRedHatPrerequisites(ctx, "5.4.0-42")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get RedHat version info"))
		})

		It("should return error when kernel packages installation fails", func() {
			// Mock GetRedHatVersionInfo
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     8,
				FullVersion:      "8.4",
				OpenShiftVersion: "",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)

			// Mock getArchitecture call for EUS setup
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupEUSRepositories - EUS is available for 8.4
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-8-for-x86_64-baseos-eus-rpms").Return("", "", nil)

			// Mock build directory check - not present, so kernel packages will be installed
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42/build").Return(nil, os.ErrNotExist)

			// Mock getArchitecture call for kernel packages
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock installKernelPackages failure - first package fails
			expectedError := errors.New("kernel install failed")
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-5.4.0-42").Return("", "", expectedError)

			err := dm.installRedHatPrerequisites(ctx, "5.4.0-42")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to install kernel packages"))
		})

		It("should return error when dependencies installation fails", func() {
			// Mock GetRedHatVersionInfo
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     8,
				FullVersion:      "8.4",
				OpenShiftVersion: "",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)

			// Mock getArchitecture call for EUS setup
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock setupEUSRepositories - EUS is available for 8.4
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-8-for-x86_64-baseos-eus-rpms").Return("", "", nil)

			// Mock build directory check - not present, so kernel packages will be installed
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42/build").Return(nil, os.ErrNotExist)

			// Mock getArchitecture call for kernel packages
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)

			// Mock installKernelPackages success - packages are installed one by one
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-headers-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-core-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "--allowerasing").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "kernel-modules-5.4.0-42").Return("", "", nil)

			// Mock installRedHatDependencies failure
			expectedError := errors.New("dependencies install failed")
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", expectedError)

			err := dm.installRedHatPrerequisites(ctx, "5.4.0-42")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to install RedHat dependencies"))
		})
	})

	Context("Build", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should skip build for non-sources container mode", func() {
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when GetKernelVersion fails", func() {
			expectedError := errors.New("failed to get kernel version")
			hostMock.EXPECT().GetKernelVersion(ctx).Return("", expectedError)

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get kernel version"))
		})

		It("should return error when GetOSType fails", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			expectedError := errors.New("failed to get OS type")
			hostMock.EXPECT().GetOSType(ctx).Return("", expectedError)

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get OS type"))
		})

		It("should return error when checkDriverInventory fails", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock installUbuntuPrerequisites (now runs before cache check)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// Set inventory path to trigger the error path
			dm.cfg.NvidiaNicDriversInventoryPath = "/test/inventory"
			osMock.EXPECT().Stat("/test/inventory/5.4.0-42-generic/test-version").Return(nil, errors.New("stat error"))

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to check inventory directory"))
		})

		It("should skip build when inventory exists and checksums match", func() {
			// Set up inventory path
			inventoryDir := filepath.Join(tempDir, "inventory")
			Expect(os.MkdirAll(inventoryDir, 0755)).To(Succeed())
			cfg.NvidiaNicDriversInventoryPath = inventoryDir
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock installUbuntuPrerequisites (now runs before cache check)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// Mock checkDriverInventory to return false (skip build) - checksums and build config match
			osMock.EXPECT().Stat(filepath.Join(inventoryDir, "5.4.0-42-generic", "test-version")).Return(nil, nil)          // inventory directory exists
			osMock.EXPECT().Stat(filepath.Join(inventoryDir, "5.4.0-42-generic", "test-version.checksum")).Return(nil, nil) // checksum file exists
			// Stored package checksum
			osMock.EXPECT().ReadFile(filepath.Join(inventoryDir, "5.4.0-42-generic", "test-version.checksum")).Return([]byte("abc123def456"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("abc123def456", "", nil)
			// Build config fingerprint: Stat confirms file exists, ReadFile returns matching fingerprint
			osMock.EXPECT().Stat(filepath.Join(inventoryDir, "5.4.0-42-generic", "test-version.buildconfig")).Return(nil, nil)
			osMock.EXPECT().ReadFile(filepath.Join(inventoryDir, "5.4.0-42-generic", "test-version.buildconfig")).
				Return([]byte(dm.currentBuildConfigFingerprint()), nil)

			// Mock installDriver calls (now always called even when skipping build)
			// Mock kernel modules directory creation
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42-generic").Return(nil, os.ErrNotExist)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", "/lib/modules/5.4.0-42-generic").Return("", "", nil)

			// Mock touch commands for modules.order and modules.builtin
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.order").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.builtin").Return("", "", nil)

			// Mock installUbuntuDriver calls
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "apt-cache show") && strings.Contains(cmd, "linux-modules-extra-5.4.0-42-generic")
			})).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "apt-get install -y") && strings.Contains(cmd, "*.deb")
			})).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "5.4.0-42-generic").Return("", "", nil)

			// Mock ubuntuSyncNetworkConfigurationTools
			osMock.EXPECT().Stat("/etc/network/interfaces").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/sbin/ifup").Return(nil, nil) // /sbin/ifup exists
			cmdMock.EXPECT().RunCommand(ctx, "mv", "/sbin/ifup", "/sbin/ifup.bk").Return("", "", nil)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should trigger rebuild when .buildconfig file is absent (backward-compat with old cache)", func() {
			inventoryDir := filepath.Join(tempDir, "inventory")
			Expect(os.MkdirAll(inventoryDir, 0755)).To(Succeed())
			cfg.NvidiaNicDriversInventoryPath = inventoryDir
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			inventoryPath := filepath.Join(inventoryDir, "5.4.0-42-generic", "test-version")
			checksumPath := inventoryPath + ".checksum"
			buildConfigPath := inventoryPath + ".buildconfig"

			osMock.EXPECT().Stat(inventoryPath).Return(nil, nil)                                  // inventory dir exists
			osMock.EXPECT().Stat(checksumPath).Return(nil, nil)                                   // checksum file exists
			osMock.EXPECT().ReadFile(checksumPath).Return([]byte("abc123"), nil)                  // stored checksum
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("abc123", "", nil) // computed checksum matches
			osMock.EXPECT().Stat(buildConfigPath).Return(nil, os.ErrNotExist)                     // .buildconfig absent → old cache

			shouldBuild, path, err := dm.checkDriverInventory(ctx, "5.4.0-42-generic")
			Expect(err).NotTo(HaveOccurred())
			Expect(shouldBuild).To(BeTrue(), "expected rebuild when .buildconfig is absent")
			Expect(path).To(Equal(inventoryPath))
		})

		It("should trigger rebuild when build config fingerprint has changed", func() {
			inventoryDir := filepath.Join(tempDir, "inventory")
			Expect(os.MkdirAll(inventoryDir, 0755)).To(Succeed())
			// Enable NFS RDMA in the current config; the stored fingerprint will reflect the old config (ENABLE_NFSRDMA=false)
			cfg.NvidiaNicDriversInventoryPath = inventoryDir
			cfg.EnableNfsRdma = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			inventoryPath := filepath.Join(inventoryDir, "5.4.0-42-generic", "test-version")
			checksumPath := inventoryPath + ".checksum"
			buildConfigPath := inventoryPath + ".buildconfig"

			staleConfig := "ENABLE_NFSRDMA=false\nUSE_DKMS=false\nAPPEND_DRIVER_BUILD_FLAGS="

			osMock.EXPECT().Stat(inventoryPath).Return(nil, nil)                                  // inventory dir exists
			osMock.EXPECT().Stat(checksumPath).Return(nil, nil)                                   // checksum file exists
			osMock.EXPECT().ReadFile(checksumPath).Return([]byte("abc123"), nil)                  // stored checksum
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("abc123", "", nil) // computed checksum matches
			osMock.EXPECT().Stat(buildConfigPath).Return(nil, nil)                                // .buildconfig exists
			osMock.EXPECT().ReadFile(buildConfigPath).Return([]byte(staleConfig), nil)            // but reflects old flags

			shouldBuild, path, err := dm.checkDriverInventory(ctx, "5.4.0-42-generic")
			Expect(err).NotTo(HaveOccurred())
			Expect(shouldBuild).To(BeTrue(), "expected rebuild when ENABLE_NFSRDMA changed from false to true")
			Expect(path).To(Equal(inventoryPath))
		})

		It("should build driver successfully for Ubuntu", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock checkDriverInventory to return true (build needed) - no inventory path set
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installUbuntuPrerequisites
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// UseDKMS false by default → install.pl must include --without-dkms
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42-generic", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem-modules", "--without-iser-modules",
				"--without-isert-modules", "--without-srp-modules", "--without-kernel-mft-modules",
				"--without-mlnx-rdma-rxe-modules", "--disable-kmp", "--without-dkms",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma-modules",
				"--without-mlnx-nvme-modules").Return("", "", nil)

			// Mock copyBuildArtifacts - debug logging and copy
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la source directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // find .deb files
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la destination directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // cp command

			// Note: storeBuildChecksum is not called when NvidiaNicDriversInventoryPath is empty

			// Mock fixSourceLink
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			osMock.EXPECT().Readlink(mock.Anything).Return("", errors.New("not found"))

			// Mock installDriver - check if kernel modules directory exists
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42-generic").Return(nil, os.ErrNotExist)
			// Mock creating kernel modules directory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", "/lib/modules/5.4.0-42-generic").Return("", "", nil)
			// Mock creating modules.order and modules.builtin files
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.order").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.builtin").Return("", "", nil)
			// Mock Ubuntu driver installation
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "apt-get install -y") && strings.Contains(cmd, "*.deb")
			})).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "5.4.0-42-generic").Return("", "", nil)

			// Mock ubuntuSyncNetworkConfigurationTools
			osMock.EXPECT().Stat("/etc/network/interfaces").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/sbin/ifup").Return(nil, os.ErrNotExist)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should build driver successfully for Ubuntu with DKMS enabled", func() {
			cfg.UseDKMS = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock checkDriverInventory to return true (build needed) - no inventory path set
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installUbuntuPrerequisites
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// UseDKMS true → install.pl must NOT include --without-dkms
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42-generic", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem-dkms", "--without-iser-dkms",
				"--without-isert-dkms", "--without-srp-dkms", "--without-kernel-mft-dkms",
				"--without-mlnx-rdma-rxe-dkms", "--disable-kmp",
				"--without-xpmem", "--without-xpmem-modules", "--without-xpmem-dkms",
				"--without-mlnx-nfsrdma-dkms",
				"--without-mlnx-nvme-dkms").Return("", "", nil)

			// Mock copyBuildArtifacts - debug logging and copy
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la source directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // find .deb files
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la destination directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // cp command

			// Mock fixSourceLink
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			osMock.EXPECT().Readlink(mock.Anything).Return("", errors.New("not found"))

			// Mock installDriver - check if kernel modules directory exists
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42-generic").Return(nil, os.ErrNotExist)
			// Mock creating kernel modules directory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", "/lib/modules/5.4.0-42-generic").Return("", "", nil)
			// Mock creating modules.order and modules.builtin files
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.order").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.builtin").Return("", "", nil)
			// Mock Ubuntu driver installation
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "apt-get install -y") && strings.Contains(cmd, "*.deb")
			})).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "5.4.0-42-generic").Return("", "", nil)

			// Mock ubuntuSyncNetworkConfigurationTools
			osMock.EXPECT().Stat("/etc/network/interfaces").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/sbin/ifup").Return(nil, os.ErrNotExist)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should build driver successfully for SLES", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-default", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeSLES, nil)

			// Mock checkDriverInventory to return true (build needed) - no inventory path set
			// This will cause checkDriverInventory to return true
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)

			// Mock createInventoryDirectory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installSLESPrerequisites
			osMock.EXPECT().RemoveAll(slesWritableReposDir).Return(nil)
			osMock.EXPECT().MkdirAll(slesWritableReposDir, os.FileMode(0o700)).Return(nil)
			osMock.EXPECT().ReadDir(slesDefaultReposDir).Return([]os.DirEntry{}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "zypper", "--non-interactive", "--reposd-dir", slesWritableReposDir, "install", "--no-recommends", "kernel-default-devel=5.4.0-42").Return("", "", nil)

			// Mock buildDriverFromSource - SLES specific arguments
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42-default", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem", "--without-iser",
				"--without-isert", "--without-srp", "--without-kernel-mft",
				"--without-mlnx-rdma-rxe",
				"--disable-kmp", "--without-dkms", "--kernel-sources",
				"/lib/modules/5.4.0-42-default/build",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma", "--without-mlnx-nvme").Return("", "", nil)

			// Mock copyBuildArtifacts - debug logging and copy
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la source directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // find .deb files
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la destination directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // cp command

			// Note: storeBuildChecksum is not called when NvidiaNicDriversInventoryPath is empty

			// Mock fixSourceLink
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			osMock.EXPECT().Readlink(mock.Anything).Return("", errors.New("not found"))

			// Mock installDriver - check if kernel modules directory exists
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42-default").Return(nil, os.ErrNotExist)
			// Mock creating kernel modules directory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", "/lib/modules/5.4.0-42-default").Return("", "", nil)
			// Mock creating modules.order and modules.builtin files
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-default/modules.order").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-default/modules.builtin").Return("", "", nil)
			// Mock RedHat driver installation (SLES uses RPM)
			cmdMock.EXPECT().RunCommand(ctx, "rpm", "-ivh", "--replacepkgs", "--nodeps", mock.Anything).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "5.4.0-42-default").Return("", "", nil)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should build driver successfully for RedHat", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)

			// Mock checkDriverInventory to return true (build needed) - no inventory path set
			// This will cause checkDriverInventory to return true
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)

			// Mock createInventoryDirectory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installRedHatPrerequisites
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     8,
				FullVersion:      "8.4",
				OpenShiftVersion: "",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil).Twice()
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-8-for-x86_64-baseos-eus-rpms").Return("", "", nil)
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42/build").Return(nil, os.ErrNotExist)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-headers-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-core-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "--allowerasing").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "kernel-modules-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=8.4").Return("", "", nil)

			// Mock buildDriverFromSource - RedHat specific arguments
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem", "--without-iser",
				"--without-isert", "--without-srp", "--without-kernel-mft",
				"--without-mlnx-rdma-rxe", "--disable-kmp", "--without-dkms",
				"--distro", "rhel8.4",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma",
				"--without-mlnx-nvme").Return("", "", nil)

			// Mock copyBuildArtifacts - debug logging and copy
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la source directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // find .deb files
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la destination directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // cp command

			// Note: storeBuildChecksum is not called when NvidiaNicDriversInventoryPath is empty

			// Mock fixSourceLink
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			osMock.EXPECT().Readlink(mock.Anything).Return("", errors.New("not found"))

			// Mock installDriver - check if kernel modules directory exists
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42").Return(nil, os.ErrNotExist)
			// Mock creating kernel modules directory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", "/lib/modules/5.4.0-42").Return("", "", nil)
			// Mock creating modules.order and modules.builtin files
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42/modules.order").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42/modules.builtin").Return("", "", nil)
			// Mock RedHat driver installation
			cmdMock.EXPECT().RunCommand(ctx, "rpm", "-ivh", "--replacepkgs", "--nodeps", mock.Anything).Return("", "", nil)
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42/extra/mlnx-ofa_kernel").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/lib/modules/5.4.0-42/extra/mlnx-ofa_kernel").Return(nil, os.ErrNotExist)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "5.4.0-42").Return("", "", nil)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should build driver successfully for OpenShift", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeOpenShift, nil)

			// Mock checkDriverInventory to return true (build needed) - no inventory path set
			// This will cause checkDriverInventory to return true
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)

			// Mock createInventoryDirectory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installRedHatPrerequisites for OpenShift
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     8,
				FullVersion:      "8.4",
				OpenShiftVersion: "4.9",
			}
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(versionInfo, nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhocp-4.9-for-rhel-8-x86_64-rpms").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "makecache", "--releasever=8.4").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "config-manager", "--set-enabled", "rhel-8-for-x86_64-baseos-eus-rpms").Return("", "", nil)
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42/build").Return(nil, os.ErrNotExist)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-headers-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-core-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "--allowerasing").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "kernel-devel-5.4.0-42", "kernel-modules-5.4.0-42").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dnf", "-q", "-y", "--setopt=skip_if_unavailable=True", "--releasever=8.4", "install", "elfutils-libelf-devel", "kernel-rpm-macros", "numactl-libs", "lsof", "rpm-build", "patch", "hostname").Return("", "", nil)
			// Note: dnf makecache --releasever=8.4 is already called by setupOpenShiftRepositories

			// Mock buildDriverFromSource - OpenShift specific arguments (no --disable-kmp for OpenShift)
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem", "--without-iser",
				"--without-isert", "--without-srp", "--without-kernel-mft",
				"--without-mlnx-rdma-rxe",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma",
				"--without-mlnx-nvme").Return("", "", nil)

			// Mock copyBuildArtifacts - debug logging and copy
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la source directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // find .deb files
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la destination directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // cp command

			// Note: storeBuildChecksum is not called when NvidiaNicDriversInventoryPath is empty

			// Mock fixSourceLink
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			osMock.EXPECT().Readlink(mock.Anything).Return("", errors.New("not found"))

			// Mock installDriver - check if kernel modules directory exists
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42").Return(nil, os.ErrNotExist)
			// Mock creating kernel modules directory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", "/lib/modules/5.4.0-42").Return("", "", nil)
			// Mock creating modules.order and modules.builtin files
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42/modules.order").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42/modules.builtin").Return("", "", nil)
			// Mock RedHat driver installation (OpenShift uses RPM)
			cmdMock.EXPECT().RunCommand(ctx, "rpm", "-ivh", "--replacepkgs", "--nodeps", mock.Anything).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "5.4.0-42").Return("", "", nil)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should not install kernel prerequisites for a DTK build", func() {
			// Regression test: installPrerequisitesForOS must be skipped entirely for
			// DTK builds. The DTK sidecar handles compilation; kernel headers are not
			// needed and the container repos may not carry the kernel packages.
			//
			// No mock for GetRedHatVersionInfo is registered.  If
			// installPrerequisitesForOS were called it would invoke GetRedHatVersionInfo,
			// which the mock framework would report as an unexpected call — catching the
			// regression immediately.
			cfg.DtkOcpDriverBuild = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.14.0-570.78.1.el9_6.x86_64", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeOpenShift, nil)

			// No NvidiaNicDriversInventoryPath set → checkDriverInventory returns
			// shouldBuild=true immediately, without any Stat/ReadFile calls.
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)

			// DTK setup: done flag absent, no compile is in progress, then MkdirAll fails.
			osMock.EXPECT().Stat(mock.Anything).Return(nil, os.ErrNotExist)
			osMock.EXPECT().ReadFile("/proc/sys/kernel/random/boot_id").Return([]byte("boot-1\n"), nil)
			osMock.EXPECT().ReadFile(mock.Anything).Return(nil, os.ErrNotExist)
			osMock.EXPECT().MkdirAll(mock.Anything, mock.Anything).Return(errors.New("mkdir failed"))

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to setup DTK build"))
		})

		It("should return error when createInventoryDirectory fails", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock installUbuntuPrerequisites (now runs before cache check)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// Mock createInventoryDirectory failure
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)
			expectedError := errors.New("mkdir failed")
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", expectedError)

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to create inventory directory"))
		})

		It("should return error when installPrerequisitesForOS fails", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock installUbuntuPrerequisites failure (now runs before cache check)
			expectedError := errors.New("apt update failed")
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", expectedError)

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to install prerequisites"))
		})

		It("should return error when buildDriverFromSource fails", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock checkDriverInventory to return true (build needed) - no inventory path set
			// This will cause checkDriverInventory to return true

			// Mock createInventoryDirectory
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installUbuntuPrerequisites
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// Mock buildDriverFromSource failure - Ubuntu specific arguments
			expectedError := errors.New("install.pl failed")
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42-generic", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem-modules", "--without-iser-modules",
				"--without-isert-modules", "--without-srp-modules", "--without-kernel-mft-modules",
				"--without-mlnx-rdma-rxe-modules", "--disable-kmp", "--without-dkms",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma-modules",
				"--without-mlnx-nvme-modules").Return("", "", expectedError)

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to build driver from source"))
		})

		It("should return error when copyBuildArtifacts fails", func() {
			// Set up inventory path
			inventoryDir := filepath.Join(tempDir, "inventory")
			Expect(os.MkdirAll(inventoryDir, 0755)).To(Succeed())
			cfg.NvidiaNicDriversInventoryPath = inventoryDir
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock checkDriverInventory to return true (build needed) - inventory directory doesn't exist
			osMock.EXPECT().Stat(mock.Anything).Return(nil, os.ErrNotExist) // inventory directory doesn't exist
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)

			// Mock createInventoryDirectory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installUbuntuPrerequisites
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// Mock buildDriverFromSource - Ubuntu specific arguments
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42-generic", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem-modules", "--without-iser-modules",
				"--without-isert-modules", "--without-srp-modules", "--without-kernel-mft-modules",
				"--without-mlnx-rdma-rxe-modules", "--disable-kmp", "--without-dkms",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma-modules",
				"--without-mlnx-nvme-modules").Return("", "", nil)

			// Mock copyBuildArtifacts failure - debug logging and copy failure
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "ls -la") && strings.Contains(cmd, "DEBS")
			})).Return("", "", nil) // ls -la source directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "find") && strings.Contains(cmd, "*.deb")
			})).Return("", "", nil) // find .deb files
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "ls -la") && !strings.Contains(cmd, "DEBS")
			})).Return("", "", nil) // ls -la destination directory
			expectedError := errors.New("cp failed")
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "cp")
			})).Return("", "", expectedError) // cp command fails

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to copy build artifacts"))
		})

		It("should return error when storeBuildChecksum fails", func() {
			// Set up inventory path
			inventoryDir := filepath.Join(tempDir, "inventory")
			Expect(os.MkdirAll(inventoryDir, 0755)).To(Succeed())
			cfg.NvidiaNicDriversInventoryPath = inventoryDir
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock checkDriverInventory to return true (build needed) - inventory directory doesn't exist
			osMock.EXPECT().Stat(mock.Anything).Return(nil, os.ErrNotExist) // inventory directory doesn't exist
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)

			// Mock createInventoryDirectory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installUbuntuPrerequisites
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// Mock buildDriverFromSource - Ubuntu specific arguments
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42-generic", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem-modules", "--without-iser-modules",
				"--without-isert-modules", "--without-srp-modules", "--without-kernel-mft-modules",
				"--without-mlnx-rdma-rxe-modules", "--disable-kmp", "--without-dkms",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma-modules",
				"--without-mlnx-nvme-modules").Return("", "", nil)

			// Mock copyBuildArtifacts - debug logging and copy
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil).Times(4)

			// Mock fixSourceLink
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			osMock.EXPECT().Readlink(mock.Anything).Return("/usr/src/ofa_kernel/x86_64/5.4.0-42-generic", nil)

			// Mock storeBuildChecksum - return valid checksum
			// Use a more specific matcher for the command to avoid matching other sh -c calls
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "md5sum")
			})).Return("abc123def456", "", nil)

			// Mock WriteFile failure
			osMock.EXPECT().WriteFile(mock.Anything, mock.Anything, os.FileMode(0o644)).Return(errors.New("write failed"))

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to store build checksum"))
		})

		It("should continue when fixSourceLink fails (non-fatal)", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock checkDriverInventory to return true (build needed) - no inventory path set
			// This will cause checkDriverInventory to return true
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)

			// Mock createInventoryDirectory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installUbuntuPrerequisites
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// Mock buildDriverFromSource - Ubuntu specific arguments
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42-generic", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem-modules", "--without-iser-modules",
				"--without-isert-modules", "--without-srp-modules", "--without-kernel-mft-modules",
				"--without-mlnx-rdma-rxe-modules", "--disable-kmp", "--without-dkms",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma-modules",
				"--without-mlnx-nvme-modules").Return("", "", nil)

			// Mock copyBuildArtifacts - debug logging and copy
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la source directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // find .deb files
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la destination directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // cp command

			// Note: storeBuildChecksum is not called when NvidiaNicDriversInventoryPath is empty

			// Mock fixSourceLink failure (should not cause build to fail)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			expectedError := errors.New("readlink failed")
			osMock.EXPECT().Readlink(mock.Anything).Return("", expectedError)

			// Mock installDriver - check if kernel modules directory exists
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42-generic").Return(nil, os.ErrNotExist)
			// Mock creating kernel modules directory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", "/lib/modules/5.4.0-42-generic").Return("", "", nil)
			// Mock creating modules.order and modules.builtin files
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.order").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.builtin").Return("", "", nil)
			// Mock Ubuntu driver installation
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "apt-get install -y") && strings.Contains(cmd, "*.deb")
			})).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "5.4.0-42-generic").Return("", "", nil)

			// Mock ubuntuSyncNetworkConfigurationTools
			osMock.EXPECT().Stat("/etc/network/interfaces").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/sbin/ifup").Return(nil, os.ErrNotExist)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle unsupported OS type in installPrerequisitesForOS", func() {
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return("unsupported", nil)

			// installPrerequisitesForOS now runs before cache check and fails immediately
			// for unsupported OS types — no mkdir mock needed

			err := dm.Build(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to install prerequisites"))
		})

		It("should skip storeBuildChecksum when inventory path is not set", func() {
			// Don't set inventory path
			cfg.NvidiaNicDriversInventoryPath = ""
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock checkDriverInventory to return true (build needed) - no inventory path set
			// This will cause checkDriverInventory to return true
			osMock.EXPECT().RemoveAll(mock.Anything).Return(nil)

			// Mock createInventoryDirectory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", mock.Anything).Return("", "", nil)

			// Mock installUbuntuPrerequisites
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yq", "install", "pkg-config", "linux-headers-5.4.0-42-generic").Return("", "", nil)

			// Mock buildDriverFromSource - Ubuntu specific arguments
			cmdMock.EXPECT().RunCommand(ctx, "/test/driver/path/install.pl",
				"--without-depcheck", "--kernel", "5.4.0-42-generic", "--kernel-only", "--build-only",
				"--with-mlnx-tools", "--without-knem-modules", "--without-iser-modules",
				"--without-isert-modules", "--without-srp-modules", "--without-kernel-mft-modules",
				"--without-mlnx-rdma-rxe-modules", "--disable-kmp", "--without-dkms",
				"--without-xpmem", "--without-xpmem-modules",
				"--without-mlnx-nfsrdma-modules",
				"--without-mlnx-nvme-modules").Return("", "", nil)

			// Mock copyBuildArtifacts - debug logging and copy
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la source directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // find .deb files
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // ls -la destination directory
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil) // cp command

			// Mock fixSourceLink
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			osMock.EXPECT().Readlink(mock.Anything).Return("", errors.New("not found"))

			// Mock installDriver - check if kernel modules directory exists
			osMock.EXPECT().Stat("/lib/modules/5.4.0-42-generic").Return(nil, os.ErrNotExist)
			// Mock creating kernel modules directory
			cmdMock.EXPECT().RunCommand(ctx, "mkdir", "-p", "/lib/modules/5.4.0-42-generic").Return("", "", nil)
			// Mock creating modules.order and modules.builtin files
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.order").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "touch", "/lib/modules/5.4.0-42-generic/modules.builtin").Return("", "", nil)
			// Mock Ubuntu driver installation
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "update").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.MatchedBy(func(cmd string) bool {
				return strings.Contains(cmd, "apt-get install -y") && strings.Contains(cmd, "*.deb")
			})).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", "5.4.0-42-generic").Return("", "", nil)

			// Mock ubuntuSyncNetworkConfigurationTools
			osMock.EXPECT().Stat("/etc/network/interfaces").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/sbin/ifup").Return(nil, os.ErrNotExist)

			err := dm.Build(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Load", func() {
		BeforeEach(func() {
			// Create a temporary blacklist file for testing
			blacklistFile := filepath.Join(tempDir, "blacklist-ofed-modules.conf")
			cfg.OfedBlacklistModulesFile = blacklistFile
			cfg.OfedBlacklistModules = []string{"mlx5_core", "mlx5_ib", "ib_core"}

			// Use real OS wrapper for file operations, but mocks for other operations
			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}
		})

		It("should return false when modules match and no restart is needed", func() {
			// This test exercises the real OS wrapper for mountRootfs's MkdirAll call,
			// so point the mount config at a real (temp) directory rather than the
			// zero-value paths used elsewhere in this context.
			dm.cfg.MlxDriversMount = tempDir
			dm.cfg.SharedKernelHeadersDir = "/mnt-src/"

			// Mock checkLoadedKmodSrcverVsModinfo to return true (modules match)
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
				"ib_core":   {Name: "ib_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo calls for each module
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_ib").Return("srcversion: DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_ib/srcversion").Return("DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "ib_core").Return("srcversion: GHI789", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/ib_core/srcversion").Return("GHI789", "", nil)

			// Mock printLoadedDriverVersion
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("version: 5.0-1.0.0", "", nil)

			// Mock mountRootfs (mount already exists scenario)
			mountPath := filepath.Join(tempDir, "mnt-src")
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("/usr/src/ on /run/mellanox/drivers/usr/src/ type none", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", mountPath).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "/mnt-src/", mountPath).Return("", "", nil)

			result, err := dm.Load(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
			Expect(dm.newDriverLoaded).To(BeFalse())
		})

		It("should setup DKMS when UseDKMS is enabled and modules match", func() {
			cfg.UseDKMS = true
			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   osMock,
			}

			// Mock generateOfedModulesBlacklist (always called at start of Load)
			blacklistFile, err := os.CreateTemp(tempDir, "blacklist")
			Expect(err).NotTo(HaveOccurred())
			osMock.EXPECT().Create(cfg.OfedBlacklistModulesFile).Return(blacklistFile, nil)
			// Mock removeOfedModulesBlacklist (deferred cleanup)
			osMock.EXPECT().Stat(cfg.OfedBlacklistModulesFile).Return(nil, nil)
			osMock.EXPECT().RemoveAll(cfg.OfedBlacklistModulesFile).Return(nil)

			// Mock DKMS setup (called before module check in Load when UseDKMS is true)
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)
			// Mock discoverDKMSModule - ReadDir /usr/src/
			mockEntry := mockDirEntry{name: "mlnx-ofa_kernel-5.9-5.9.0.0.1.1.0", isDir: true}
			osMock.EXPECT().ReadDir("/usr/src/").Return([]os.DirEntry{mockEntry}, nil)
			// Mock Stat dkms.conf
			osMock.EXPECT().Stat("/usr/src/mlnx-ofa_kernel-5.9-5.9.0.0.1.1.0/dkms.conf").Return(nil, nil)
			// Mock ReadFile dkms.conf
			osMock.EXPECT().ReadFile("/usr/src/mlnx-ofa_kernel-5.9-5.9.0.0.1.1.0/dkms.conf").Return([]byte("PACKAGE_NAME=\"mlnx-ofa_kernel\"\nPACKAGE_VERSION=\"5.9.0.0.1.1.0\"\n"), nil)
			// Mock dkmsStatus - already installed
			cmdMock.EXPECT().RunCommand(ctx, "dkms", "status", "mlnx-ofa_kernel", "5.9.0.0.1.1.0").Return("mlnx-ofa_kernel/5.9.0.0.1.1.0, 5.4.0-42-generic: installed", "", nil)

			// Mock checkLoadedKmodSrcverVsModinfo to return true (modules match)
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
				"ib_core":   {Name: "ib_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo calls for each module
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_ib").Return("srcversion: DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_ib/srcversion").Return("DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "ib_core").Return("srcversion: GHI789", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/ib_core/srcversion").Return("GHI789", "", nil)

			// Mock printLoadedDriverVersion
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("version: 5.0-1.0.0", "", nil)

			// Mock mountRootfs (mount already exists scenario)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("/usr/src/ on /run/mellanox/drivers/usr/src/ type none", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "").Return("", "", nil)
			osMock.EXPECT().MkdirAll("", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "", "").Return("", "", nil)

			result, err := dm.Load(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
			Expect(dm.newDriverLoaded).To(BeFalse())
		})

		It("should setup DKMS when UseDKMS is enabled on RHEL and modules match", func() {
			cfg.UseDKMS = true
			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   osMock,
			}

			// Mock generateOfedModulesBlacklist (always called at start of Load)
			blacklistFile, err := os.CreateTemp(tempDir, "blacklist")
			Expect(err).NotTo(HaveOccurred())
			osMock.EXPECT().Create(cfg.OfedBlacklistModulesFile).Return(blacklistFile, nil)
			// Mock removeOfedModulesBlacklist (deferred cleanup)
			osMock.EXPECT().Stat(cfg.OfedBlacklistModulesFile).Return(nil, nil)
			osMock.EXPECT().RemoveAll(cfg.OfedBlacklistModulesFile).Return(nil)

			// Mock DKMS setup with RHEL kernel
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.14.0-284.32.1.el9_2.x86_64", nil)
			// Mock discoverDKMSModule - ReadDir /usr/src/
			mockEntry := mockDirEntry{name: "mlnx-ofa_kernel-5.9-5.9.0.0.1.1.0", isDir: true}
			osMock.EXPECT().ReadDir("/usr/src/").Return([]os.DirEntry{mockEntry}, nil)
			// Mock Stat dkms.conf
			osMock.EXPECT().Stat("/usr/src/mlnx-ofa_kernel-5.9-5.9.0.0.1.1.0/dkms.conf").Return(nil, nil)
			// Mock ReadFile dkms.conf
			osMock.EXPECT().ReadFile("/usr/src/mlnx-ofa_kernel-5.9-5.9.0.0.1.1.0/dkms.conf").Return([]byte("PACKAGE_NAME=\"mlnx-ofa_kernel\"\nPACKAGE_VERSION=\"5.9.0.0.1.1.0\"\n"), nil)
			// Mock dkmsStatus - already installed
			cmdMock.EXPECT().RunCommand(ctx, "dkms", "status", "mlnx-ofa_kernel", "5.9.0.0.1.1.0").Return("mlnx-ofa_kernel/5.9.0.0.1.1.0, 5.14.0-284.32.1.el9_2.x86_64: installed", "", nil)

			// Mock checkLoadedKmodSrcverVsModinfo to return true (modules match)
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
				"ib_core":   {Name: "ib_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo calls for each module
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_ib").Return("srcversion: DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_ib/srcversion").Return("DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "ib_core").Return("srcversion: GHI789", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/ib_core/srcversion").Return("GHI789", "", nil)

			// Mock printLoadedDriverVersion
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("version: 5.0-1.0.0", "", nil)

			// Mock mountRootfs (mount already exists scenario)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("/usr/src/ on /run/mellanox/drivers/usr/src/ type none", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "").Return("", "", nil)
			osMock.EXPECT().MkdirAll("", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "", "").Return("", "", nil)

			result, err := dm.Load(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
			Expect(dm.newDriverLoaded).To(BeFalse())
		})

		It("should skip dkms build/install when DtkOcpDriverBuild is true (kmod packages place modules)", func() {
			cfg.UseDKMS = true
			cfg.DtkOcpDriverBuild = true
			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   osMock,
			}

			// Mock generateOfedModulesBlacklist
			blacklistFile, err := os.CreateTemp(tempDir, "blacklist")
			Expect(err).NotTo(HaveOccurred())
			osMock.EXPECT().Create(cfg.OfedBlacklistModulesFile).Return(blacklistFile, nil)
			osMock.EXPECT().Stat(cfg.OfedBlacklistModulesFile).Return(nil, nil)
			osMock.EXPECT().RemoveAll(cfg.OfedBlacklistModulesFile).Return(nil)

			// DKMS setup for DTK path: discovers module, checks status, does dkms add —
			// then returns early without dkms build or dkms install.
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.14.0-570.78.1.el9_6.x86_64", nil)
			mockEntry := mockDirEntry{name: "mlnx-ofa_kernel-2604.0.43-1", isDir: true}
			osMock.EXPECT().ReadDir("/usr/src/").Return([]os.DirEntry{mockEntry}, nil)
			osMock.EXPECT().Stat("/usr/src/mlnx-ofa_kernel-2604.0.43-1/dkms.conf").Return(nil, nil)
			osMock.EXPECT().ReadFile("/usr/src/mlnx-ofa_kernel-2604.0.43-1/dkms.conf").
				Return([]byte("PACKAGE_NAME=\"mlnx-ofa_kernel\"\nPACKAGE_VERSION=\"2604.0.43-1\"\n"), nil)
			// Not yet installed — triggers dkms add path
			cmdMock.EXPECT().RunCommand(ctx, "dkms", "status", "mlnx-ofa_kernel", "2604.0.43-1").Return("", "", nil)
			// dkms add status check (already added check inside dkmsAdd)
			cmdMock.EXPECT().RunCommand(ctx, "dkms", "status", "mlnx-ofa_kernel", "2604.0.43-1").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "dkms", "add", "-m", "mlnx-ofa_kernel", "-v", "2604.0.43-1").Return("", "", nil)
			// dkms build and dkms install must NOT be called (DTK path returns after dkms add)

			// Mock checkLoadedKmodSrcverVsModinfo — modules match
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
				"ib_core":   {Name: "ib_core", RefCount: 1, UsedBy: []string{}},
			}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_ib").Return("srcversion: DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_ib/srcversion").Return("DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "ib_core").Return("srcversion: GHI789", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/ib_core/srcversion").Return("GHI789", "", nil)

			// Mock printLoadedDriverVersion
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("version: 5.0-1.0.0", "", nil)

			// Mock mountRootfs
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("/usr/src/ on /run/mellanox/drivers/usr/src/ type none", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "").Return("", "", nil)
			osMock.EXPECT().MkdirAll("", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "", "").Return("", "", nil)

			result, err := dm.Load(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
			Expect(dm.newDriverLoaded).To(BeFalse())
		})

		DescribeTable("patches the NVMe stop check before restarting mismatched modules", func(mode string, alreadyPatched bool) {
			cfg.NvidiaNicDriverVer = "26.07-0.7.7.0"
			dm = &driverMgr{
				cfg:                   cfg,
				containerMode:         mode,
				newDriverLoaded:       false,
				driverBuildIncomplete: false,
				cmd:                   cmdMock,
				host:                  hostMock,
				os:                    osMock,
			}

			// Precompiled startup needs no build or package installation to patch the script.
			if mode == constants.DriverContainerModePrecompiled {
				Expect(dm.Build(ctx)).To(Succeed())
			}
			const path = "/usr/share/mlnx_ofed/mod_load_funcs"
			const old = "for mod in ib_isert nvme_rdma nvmet_rdma nvme rpcrdma xprtrdma ib_srpt"
			const fixed = "for mod in ib_isert nvme_rdma nvmet_rdma rpcrdma xprtrdma ib_srpt"
			content := old
			if alreadyPatched {
				content = fixed
			}
			patchComplete := osMock.EXPECT().ReadFile(path).Return([]byte(content), nil).Once()
			if !alreadyPatched {
				patchComplete = cmdMock.EXPECT().RunCommand(ctx, "sed", "-i", "s/"+old+"/"+fixed+"/", path).
					Return("", "", nil).Once().NotBefore(patchComplete)
			}

			// Mock generateOfedModulesBlacklist
			blacklistFile, err := os.CreateTemp(tempDir, "blacklist")
			Expect(err).NotTo(HaveOccurred())
			osMock.EXPECT().Create(cfg.OfedBlacklistModulesFile).Return(blacklistFile, nil)
			// Mock removeOfedModulesBlacklist (deferred cleanup)
			osMock.EXPECT().Stat(cfg.OfedBlacklistModulesFile).Return(nil, nil)
			osMock.EXPECT().RemoveAll(cfg.OfedBlacklistModulesFile).Return(nil)

			// Mock checkLoadedKmodSrcverVsModinfo to return false (modules don't match)
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
				"ib_core":   {Name: "ib_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo calls - first module has different srcversion
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("XYZ789", "", nil)

			// Mock restartDriver - loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil).
				Once().NotBefore(patchComplete)

			// Mock printLoadedDriverVersion
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("version: 5.0-1.0.0", "", nil)

			// Mock mountRootfs (mount already exists scenario)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("/usr/src/ on /run/mellanox/drivers/usr/src/ type none", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "").Return("", "", nil)
			osMock.EXPECT().MkdirAll("", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "", "").Return("", "", nil)

			result, err := dm.Load(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
			Expect(dm.newDriverLoaded).To(BeTrue())
		}, Entry("dynamic image", constants.DriverContainerModeSources, false),
			Entry("precompiled image without Dockerfile patch", constants.DriverContainerModePrecompiled, false),
			Entry("precompiled image with existing Dockerfile patch", constants.DriverContainerModePrecompiled, true))

		It("should include NFS RDMA modules when enabled", func() {
			cfg.EnableNfsRdma = true
			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   osMock,
			}

			// Mock generateOfedModulesBlacklist
			blacklistFile, err := os.CreateTemp(tempDir, "blacklist")
			Expect(err).NotTo(HaveOccurred())
			osMock.EXPECT().Create(cfg.OfedBlacklistModulesFile).Return(blacklistFile, nil)
			// Mock removeOfedModulesBlacklist (deferred cleanup)
			osMock.EXPECT().Stat(cfg.OfedBlacklistModulesFile).Return(nil, nil)
			osMock.EXPECT().RemoveAll(cfg.OfedBlacklistModulesFile).Return(nil)

			// Mock checkLoadedKmodSrcverVsModinfo to return false (modules don't match)
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
				"ib_core":   {Name: "ib_core", RefCount: 1, UsedBy: []string{}},
				"nvme_rdma": {Name: "nvme_rdma", RefCount: 1, UsedBy: []string{}},
				"rpcrdma":   {Name: "rpcrdma", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo calls - first module has different srcversion
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("XYZ789", "", nil)

			// Mock restartDriver - loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)

			// Mock loadNfsRdma
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "rpcrdma").Return("", "", nil)

			// Mock installNfsUserspace - all binaries already present on host
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs4").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs4").Return(nil, nil)

			// Mock printLoadedDriverVersion
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("version: 5.0-1.0.0", "", nil)

			// Mock mountRootfs (mount already exists scenario)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("/usr/src/ on /run/mellanox/drivers/usr/src/ type none", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "").Return("", "", nil)
			osMock.EXPECT().MkdirAll("", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "", "").Return("", "", nil)

			result, err := dm.Load(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
			Expect(dm.newDriverLoaded).To(BeTrue())
		})

		It("should return error when checkLoadedKmodSrcverVsModinfo fails", func() {
			expectedError := errors.New("failed to get loaded modules")
			hostMock.EXPECT().LsMod(ctx).Return(nil, expectedError)

			result, err := dm.Load(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to check module versions"))
			Expect(result).To(BeFalse())
		})

		It("should return error when restartDriver fails", func() {
			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   osMock,
			}

			// Mock generateOfedModulesBlacklist
			blacklistFile, err := os.CreateTemp(tempDir, "blacklist")
			Expect(err).NotTo(HaveOccurred())
			osMock.EXPECT().Create(cfg.OfedBlacklistModulesFile).Return(blacklistFile, nil)
			// Mock removeOfedModulesBlacklist (deferred cleanup)
			osMock.EXPECT().Stat(cfg.OfedBlacklistModulesFile).Return(nil, nil)
			osMock.EXPECT().RemoveAll(cfg.OfedBlacklistModulesFile).Return(nil)

			// Mock checkLoadedKmodSrcverVsModinfo to return false (modules don't match)
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
				"ib_core":   {Name: "ib_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo calls - first module has different srcversion
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("XYZ789", "", nil)

			// Mock restartDriver failure - loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			expectedError := errors.New("openibd restart failed")
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", expectedError)

			result, err := dm.Load(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to restart driver"))
			Expect(result).To(BeFalse())
		})

		It("should continue when loadNfsRdma fails (non-fatal)", func() {
			cfg.EnableNfsRdma = true
			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   osMock,
			}

			// Mock generateOfedModulesBlacklist
			blacklistFile, err := os.CreateTemp(tempDir, "blacklist")
			Expect(err).NotTo(HaveOccurred())
			osMock.EXPECT().Create(cfg.OfedBlacklistModulesFile).Return(blacklistFile, nil)
			// Mock removeOfedModulesBlacklist (deferred cleanup)
			osMock.EXPECT().Stat(cfg.OfedBlacklistModulesFile).Return(nil, nil)
			osMock.EXPECT().RemoveAll(cfg.OfedBlacklistModulesFile).Return(nil)

			// Mock checkLoadedKmodSrcverVsModinfo to return false (modules don't match)
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
				"ib_core":   {Name: "ib_core", RefCount: 1, UsedBy: []string{}},
				"nvme_rdma": {Name: "nvme_rdma", RefCount: 1, UsedBy: []string{}},
				"rpcrdma":   {Name: "rpcrdma", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo calls - first module has different srcversion
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("XYZ789", "", nil)

			// Mock restartDriver - loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)

			// Mock loadNfsRdma failure (should not cause Load to fail)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "rpcrdma").Return("", "", errors.New("rpcrdma load failed"))

			// Mock installNfsUserspace - all binaries already present on host
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs4").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs4").Return(nil, nil)

			// Mock printLoadedDriverVersion
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("version: 5.0-1.0.0", "", nil)

			// Mock mountRootfs (mount already exists scenario)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("/usr/src/ on /run/mellanox/drivers/usr/src/ type none", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "").Return("", "", nil)
			osMock.EXPECT().MkdirAll("", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "", "").Return("", "", nil)

			result, err := dm.Load(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
			Expect(dm.newDriverLoaded).To(BeTrue())
		})

	})

	Context("checkLoadedKmodSrcverVsModinfo", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should return true when all modules match", func() {
			modules := []string{"mlx5_core", "mlx5_ib"}

			// Mock LsMod to return loaded modules
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
				"mlx5_ib":   {Name: "mlx5_ib", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo and sysfs calls for each module
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_ib").Return("srcversion: DEF456", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_ib/srcversion").Return("DEF456", "", nil)

			result, err := dm.checkLoadedKmodSrcverVsModinfo(ctx, modules)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
		})

		It("should return false when module is not loaded", func() {
			modules := []string{"mlx5_core", "mlx5_ib"}

			// Mock LsMod to return only one module loaded
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo and sysfs calls for the loaded module
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("ABC123", "", nil)

			result, err := dm.checkLoadedKmodSrcverVsModinfo(ctx, modules)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})

		It("should return false when modinfo fails", func() {
			modules := []string{"mlx5_core"}

			// Mock LsMod to return loaded module
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo failure
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("", "", errors.New("modinfo failed"))

			result, err := dm.checkLoadedKmodSrcverVsModinfo(ctx, modules)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})

		It("should return false when sysfs read fails", func() {
			modules := []string{"mlx5_core"}

			// Mock LsMod to return loaded module
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo success but sysfs failure
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("", "", errors.New("sysfs read failed"))

			result, err := dm.checkLoadedKmodSrcverVsModinfo(ctx, modules)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})

		It("should return false when srcversions don't match", func() {
			modules := []string{"mlx5_core"}

			// Mock LsMod to return loaded module
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo and sysfs with different srcversions
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("srcversion: ABC123", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("XYZ789", "", nil)

			result, err := dm.checkLoadedKmodSrcverVsModinfo(ctx, modules)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})

		It("should return error when LsMod fails", func() {
			modules := []string{"mlx5_core"}

			// Mock LsMod failure
			expectedError := errors.New("lsmod failed")
			hostMock.EXPECT().LsMod(ctx).Return(nil, expectedError)

			result, err := dm.checkLoadedKmodSrcverVsModinfo(ctx, modules)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get loaded modules"))
			Expect(result).To(BeFalse())
		})

		It("should handle modinfo output without srcversion", func() {
			modules := []string{"mlx5_core"}

			// Mock LsMod to return loaded module
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock modinfo output without srcversion line
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_core").Return("filename: /lib/modules/5.4.0-42-generic/kernel/drivers/net/ethernet/mellanox/mlx5/core/mlx5_core.ko", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cat", "/sys/module/mlx5_core/srcversion").Return("ABC123", "", nil)

			result, err := dm.checkLoadedKmodSrcverVsModinfo(ctx, modules)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse()) // Should return false when srcversion not found
		})
	})

	Context("restartDriver", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should restart driver successfully", func() {
			// Mock loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should load macsec when mlx5_ib depends on it", func() {
			// Mock loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("macsec", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "macsec").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should preload host inbox dependencies when mlx5_ib is not loaded yet", func() {
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx_compat 12288 0 - Live 0xffff\n"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx_compat").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("mlx5_core,mlx_compat,ib_core,ib_uverbs,macsec", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-b", "/host", "-n", "mlx5_core").Return("/host/lib/modules/6.12.0-211.31.1.el10_2.x86_64/extra/mlnx-ofa_kernel/drivers/net/ethernet/mellanox/mlx5/core/mlx5_core.ko", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-b", "/host", "-n", "mlx_compat").Return("/host/lib/modules/6.12.0-211.31.1.el10_2.x86_64/extra/mlnx-ofa_kernel/compat/mlx_compat.ko", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-b", "/host", "-n", "ib_core").Return("/host/lib/modules/6.12.0-211.31.1.el10_2.x86_64/extra/mlnx-ofa_kernel/drivers/infiniband/core/ib_core.ko", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-b", "/host", "-n", "ib_uverbs").Return("/host/lib/modules/6.12.0-211.31.1.el10_2.x86_64/extra/mlnx-ofa_kernel/drivers/infiniband/core/ib_uverbs.ko", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-b", "/host", "-n", "macsec").Return("/host/lib/modules/6.12.0-211.31.1.el10_2.x86_64/kernel/drivers/net/macsec.ko.xz", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "macsec").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_core").Return("tls,mlx_compat", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-b", "/host", "-n", "tls").Return("/host/lib/modules/6.12.0-211.31.1.el10_2.x86_64/kernel/net/tls/tls.ko.xz", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "tls").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-b", "/host", "-n", "mlx_compat").Return("/host/lib/modules/6.12.0-211.31.1.el10_2.x86_64/extra/mlnx-ofa_kernel/compat/mlx_compat.ko", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "ib_core").Return("mlx_compat", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-b", "/host", "-n", "mlx_compat").Return("/host/lib/modules/6.12.0-211.31.1.el10_2.x86_64/extra/mlnx-ofa_kernel/compat/mlx_compat.ko", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip pci-hyperv-intf on aarch64", func() {
			// Mock loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("aarch64", "", nil)
			// pci-hyperv-intf should not be called for aarch64
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should load mlx5_vdpa when available", func() {
			cfg.Mlx5AuxiliaryModules = []string{"mlx5_vdpa"}
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-r", "mlx5_vdpa").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_vdpa").Return("", "", nil) // Module exists
			// Mock GetOSType for non-SLES case
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "mlx5_vdpa").Return("", "", nil)

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should load mlx5_vdpa with --allow-unsupported on SLES", func() {
			cfg.Mlx5AuxiliaryModules = []string{"mlx5_vdpa"}
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-r", "mlx5_vdpa").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_vdpa").Return("", "", nil) // Module exists
			// Mock GetOSType for SLES case
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeSLES, nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "--allow-unsupported", "mlx5_vdpa").Return("", "", nil)

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should fail when a previously unloaded mlx5 auxiliary module cannot be reloaded", func() {
			cfg.Mlx5AuxiliaryModules = []string{"mlx5_fwctl"}
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-r", "mlx5_fwctl").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_fwctl").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "mlx5_fwctl").Return("", "", errors.New("reload failed"))

			err := dm.restartDriver(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to reload previously unloaded mlx5 auxiliary module mlx5_fwctl"))
		})

		It("should fail when a previously unloaded mlx5 auxiliary module is missing after restart", func() {
			cfg.Mlx5AuxiliaryModules = []string{"mlx5_fwctl"}
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-r", "mlx5_fwctl").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_fwctl").Return("", "", errors.New("not found"))

			err := dm.restartDriver(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to find previously unloaded mlx5 auxiliary module mlx5_fwctl after driver restart"))
		})

		It("should continue when a mlx5 auxiliary module that was not unloaded cannot be loaded", func() {
			cfg.Mlx5AuxiliaryModules = []string{"mlx5_fwctl"}
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-r", "mlx5_fwctl").Return("", "", errors.New("not loaded"))
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "mlx5_fwctl").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "mlx5_fwctl").Return("", "", errors.New("load failed"))

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should unload storage modules when enabled", func() {
			cfg.UnloadStorageModules = true
			cfg.StorageModules = []string{"ib_isert", "nvme_rdma"}
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)

			// Mock unloadStorageModules - first check if mod_load_funcs exists
			osMock.EXPECT().Stat("/usr/share/mlnx_ofed/mod_load_funcs").Return(nil, errors.New("not found"))
			// Then use /etc/init.d/openibd
			cmdMock.EXPECT().RunCommand(ctx, "sed", "-i", "-e", mock.Anything, "/etc/init.d/openibd").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", mock.Anything).Return("1", "", nil)

			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when openibd restart fails", func() {
			// Mock loadHostDependencies
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", nil)

			// Mock openibd restart failure
			expectedError := errors.New("openibd restart failed")
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", expectedError)

			err := dm.restartDriver(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to restart openibd service"))
		})

		It("should continue when non-critical modprobe commands fail", func() {
			// Mock loadHostDependencies - modinfo failure is non-critical
			osMock.EXPECT().ReadFile("/proc/modules").Return([]byte("mlx5_ib 12345 0 - Live 0xffff"), nil)
			cmdMock.EXPECT().RunCommand(ctx, "modinfo", "-F", "depends", "mlx5_ib").Return("", "", errors.New("modinfo failed"))
			cmdMock.EXPECT().RunCommand(ctx, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "-d", "/host", "pci-hyperv-intf").Return("", "", errors.New("pci-hyperv-intf load failed"))
			cmdMock.EXPECT().RunCommand(ctx, "/etc/init.d/openibd", "restart").Return("", "", nil)

			err := dm.restartDriver(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("loadNfsRdma", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should load rpcrdma when NFS RDMA is enabled", func() {
			cfg.EnableNfsRdma = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "rpcrdma").Return("", "", nil)

			err := dm.loadNfsRdma(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return nil when NFS RDMA is disabled", func() {
			cfg.EnableNfsRdma = false
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			err := dm.loadNfsRdma(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when rpcrdma load fails", func() {
			cfg.EnableNfsRdma = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			expectedError := errors.New("rpcrdma load failed")
			cmdMock.EXPECT().RunCommand(ctx, "modprobe", "rpcrdma").Return("", "", expectedError)

			err := dm.loadNfsRdma(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to load rpcrdma module"))
		})
	})

	Context("installNfsUserspace", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should skip when NFSRDMA is disabled", func() {
			cfg.EnableNfsRdma = false
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			dm.installNfsUserspace(ctx)
		})

		It("should skip binaries already present on host", func() {
			cfg.EnableNfsRdma = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// All binaries already exist on host
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs4").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs4").Return(nil, nil)

			dm.installNfsUserspace(ctx)
		})

		It("should copy NFS binaries from /usr/sbin/ to host", func() {
			cfg.EnableNfsRdma = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// No binaries exist on host
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs4").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs4").Return(nil, os.ErrNotExist)

			// All binaries found in /usr/sbin/
			osMock.EXPECT().Stat("/usr/sbin/mount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/usr/sbin/mount.nfs4").Return(nil, nil)
			osMock.EXPECT().Stat("/usr/sbin/umount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/usr/sbin/umount.nfs4").Return(nil, nil)

			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/mount.nfs", "/host/usr/sbin/mount.nfs").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/mount.nfs4", "/host/usr/sbin/mount.nfs4").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/umount.nfs", "/host/usr/sbin/umount.nfs").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/umount.nfs4", "/host/usr/sbin/umount.nfs4").Return("", "", nil)

			dm.installNfsUserspace(ctx)
		})

		It("should fallback to /sbin/ when /usr/sbin/ binary not found", func() {
			cfg.EnableNfsRdma = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// No binaries on host
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs4").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs4").Return(nil, os.ErrNotExist)

			// mount.nfs not in /usr/sbin/ but in /sbin/
			osMock.EXPECT().Stat("/usr/sbin/mount.nfs").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/sbin/mount.nfs").Return(nil, nil)
			// mount.nfs4 not found anywhere
			osMock.EXPECT().Stat("/usr/sbin/mount.nfs4").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/sbin/mount.nfs4").Return(nil, os.ErrNotExist)
			// umount.nfs in /usr/sbin/
			osMock.EXPECT().Stat("/usr/sbin/umount.nfs").Return(nil, nil)
			// umount.nfs4 not found anywhere
			osMock.EXPECT().Stat("/usr/sbin/umount.nfs4").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/sbin/umount.nfs4").Return(nil, os.ErrNotExist)

			cmdMock.EXPECT().RunCommand(ctx, "cp", "/sbin/mount.nfs", "/host/usr/sbin/mount.nfs").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/umount.nfs", "/host/usr/sbin/umount.nfs").Return("", "", nil)

			dm.installNfsUserspace(ctx)
		})

		It("should continue when cp fails for a binary", func() {
			cfg.EnableNfsRdma = true
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// No binaries on host
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/mount.nfs4").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs").Return(nil, os.ErrNotExist)
			osMock.EXPECT().Stat("/host/usr/sbin/umount.nfs4").Return(nil, os.ErrNotExist)

			// All binaries found in /usr/sbin/
			osMock.EXPECT().Stat("/usr/sbin/mount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/usr/sbin/mount.nfs4").Return(nil, nil)
			osMock.EXPECT().Stat("/usr/sbin/umount.nfs").Return(nil, nil)
			osMock.EXPECT().Stat("/usr/sbin/umount.nfs4").Return(nil, nil)

			// cp fails for mount.nfs but succeeds for others
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/mount.nfs", "/host/usr/sbin/mount.nfs").Return("", "", errors.New("permission denied"))
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/mount.nfs4", "/host/usr/sbin/mount.nfs4").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/umount.nfs", "/host/usr/sbin/umount.nfs").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/usr/sbin/umount.nfs4", "/host/usr/sbin/umount.nfs4").Return("", "", nil)

			// cp failure is non-fatal and must not panic
			dm.installNfsUserspace(ctx)
		})
	})

	Context("printLoadedDriverVersion", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should print driver version successfully", func() {
			// Mock LsMod to return mlx5_core loaded
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock getFirstMlxNetdevName
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)

			// Mock ethtool
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("version: 5.0-1.0.0", "", nil)

			err := dm.printLoadedDriverVersion(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return nil when mlx5_core is not loaded", func() {
			// Mock LsMod to return no mlx5_core
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"other_module": {Name: "other_module", RefCount: 1, UsedBy: []string{}},
			}, nil)

			err := dm.printLoadedDriverVersion(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when LsMod fails", func() {
			expectedError := errors.New("lsmod failed")
			hostMock.EXPECT().LsMod(ctx).Return(nil, expectedError)

			err := dm.printLoadedDriverVersion(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to check loaded modules"))
		})

		It("should return nil when no Mellanox device found", func() {
			// Mock LsMod to return mlx5_core loaded
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock getFirstMlxNetdevName to return no Mellanox device
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/other_driver", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth1/device/driver").Return("../../../../bus/pci/drivers/another_driver", "", nil)

			err := dm.printLoadedDriverVersion(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return nil when ethtool fails", func() {
			// Mock LsMod to return mlx5_core loaded
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock getFirstMlxNetdevName
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)

			// Mock ethtool failure
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("", "", errors.New("ethtool failed"))

			err := dm.printLoadedDriverVersion(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle ethtool output without version line", func() {
			// Mock LsMod to return mlx5_core loaded
			hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
				"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
			}, nil)

			// Mock getFirstMlxNetdevName
			cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("eth0 eth1", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "readlink", "/sys/class/net/eth0/device/driver").Return("../../../../bus/pci/drivers/mlx5_core", "", nil)

			// Mock ethtool output without version line
			cmdMock.EXPECT().RunCommand(ctx, "ethtool", "--driver", "eth0").Return("driver: mlx5_core\nbus-info: 0000:01:00.0", "", nil)

			err := dm.printLoadedDriverVersion(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("updateCACertificates", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should update CA certificates successfully for Ubuntu", func() {
			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock command existence check
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)

			// Mock CA certificate update command
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should update CA certificates successfully for SLES", func() {
			// Mock GetOSType to return SLES
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeSLES, nil)

			// Mock command existence check
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)

			// Mock CA certificate update command
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should update CA certificates successfully for RedHat", func() {
			// Mock GetOSType to return RedHat
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)

			// Mock command existence check for update-ca-trust
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-trust").Return("", "", nil)

			// Mock CA certificate update command
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-trust extract || true").Return("", "", nil)

			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should update CA certificates successfully for OpenShift", func() {
			// Mock GetOSType to return OpenShift
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeOpenShift, nil)

			// Mock command existence check for update-ca-trust
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-trust").Return("", "", nil)

			// Mock CA certificate update command
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-trust extract || true").Return("", "", nil)

			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip CA certificate update for unsupported OS", func() {
			// Mock GetOSType to return unsupported OS
			hostMock.EXPECT().GetOSType(ctx).Return("unsupported", nil)

			// No command execution should happen
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when GetOSType fails", func() {
			expectedError := errors.New("failed to get OS type")
			hostMock.EXPECT().GetOSType(ctx).Return("", expectedError)

			err := dm.updateCACertificates(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get OS type"))
		})

		It("should handle command not found gracefully for Ubuntu", func() {
			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock command existence check failure
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", errors.New("command not found"))

			// No CA certificate update command should be executed
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle command not found gracefully for RedHat", func() {
			// Mock GetOSType to return RedHat
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)

			// Mock command existence check failure
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-trust").Return("", "", errors.New("command not found"))

			// No CA certificate update command should be executed
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle CA certificate update command failure gracefully for Ubuntu", func() {
			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock command existence check
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)

			// Mock CA certificate update command failure
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", errors.New("update failed"))

			// Should not return error (non-fatal)
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle CA certificate update command failure gracefully for RedHat", func() {
			// Mock GetOSType to return RedHat
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)

			// Mock command existence check
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-trust").Return("", "", nil)

			// Mock CA certificate update command failure
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-trust extract || true").Return("", "", errors.New("update failed"))

			// Should not return error (non-fatal)
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle CA certificate update command failure gracefully for SLES", func() {
			// Mock GetOSType to return SLES
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeSLES, nil)

			// Mock command existence check
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)

			// Mock CA certificate update command failure
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", errors.New("update failed"))

			// Should not return error (non-fatal)
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle CA certificate update command failure gracefully for OpenShift", func() {
			// Mock GetOSType to return OpenShift
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeOpenShift, nil)

			// Mock command existence check
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-trust").Return("", "", nil)

			// Mock CA certificate update command failure
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-trust extract || true").Return("", "", errors.New("update failed"))

			// Should not return error (non-fatal)
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should use correct command for Ubuntu with arguments", func() {
			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock command existence check
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-certificates").Return("", "", nil)

			// Mock CA certificate update command - verify the exact command
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-certificates || true").Return("", "", nil)

			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should use correct command for RedHat with arguments", func() {
			// Mock GetOSType to return RedHat
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)

			// Mock command existence check
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-trust").Return("", "", nil)

			// Mock CA certificate update command - verify the exact command
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-trust extract || true").Return("", "", nil)

			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should extract base command correctly from command with arguments", func() {
			// This test verifies that strings.Fields(command)[0] works correctly
			// for extracting the base command from "update-ca-trust extract"

			// Mock GetOSType to return RedHat
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)

			// Mock command existence check - should check for "update-ca-trust" (base command)
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "command -v update-ca-trust").Return("", "", nil)

			// Mock CA certificate update command - should use full command with arguments
			cmdMock.EXPECT().RunCommand(ctx, "sh", "-c", "update-ca-trust extract || true").Return("", "", nil)

			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle empty OS type gracefully", func() {
			// Mock GetOSType to return empty string
			hostMock.EXPECT().GetOSType(ctx).Return("", nil)

			// No command execution should happen
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle nil OS type gracefully", func() {
			// Mock GetOSType to return empty string (nil would be handled by the interface)
			hostMock.EXPECT().GetOSType(ctx).Return("", nil)

			// No command execution should happen
			err := dm.updateCACertificates(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("extractGCCInfo", func() {
		Context("extractGCCVersion", func() {
			It("should extract GCC version from Ubuntu WSL2 format", func() {
				procVersion := "Linux version 6.6.87.1-microsoft-standard-WSL2 (root@af282157c79e) (gcc (GCC) 11.2.0, GNU ld (GNU Binutils) 2.37) #1 SMP PREEMPT_DYNAMIC Mon Apr 21 17:08:54 UTC 2025"
				version, err := dm.extractGCCVersion(procVersion)
				Expect(err).NotTo(HaveOccurred())
				Expect(version).To(Equal("11.2.0"))
			})

			It("should extract GCC version from SLES format", func() {
				procVersion := "Linux version 6.4.0-150600.21-default (geeko@buildhost) (gcc (SUSE Linux) 7.5.0, GNU ld (GNU Binutils; SUSE Linux Enterprise 15) 2.41.0.20230908-150100.7.46) #1 SMP PREEMPT_DYNAMIC Thu May 16 11:09:22 UTC 2024 (36c1e09)"
				version, err := dm.extractGCCVersion(procVersion)
				Expect(err).NotTo(HaveOccurred())
				Expect(version).To(Equal("7.5.0"))
			})

			It("should extract GCC version from RHEL format", func() {
				procVersion := "Linux version 5.14.0-570.12.1.el9_6.x86_64 (mockbuild@x86-64-03.build.eng.rdu2.redhat.com) (gcc (GCC) 11.5.0 20240719 (Red Hat 11.5.0-5), GNU ld version 2.35.2-63.el9) #1 SMP PREEMPT_DYNAMIC Fri Apr 4 10:41:31 EDT 2025"
				version, err := dm.extractGCCVersion(procVersion)
				Expect(err).NotTo(HaveOccurred())
				Expect(version).To(Equal("11.5.0"))
			})

			It("should extract GCC version from Ubuntu format with x86_64-linux-gnu-gcc", func() {
				procVersion := "Linux version 6.8.0-31-generic (buildd@lcy02-amd64-080) (x86_64-linux-gnu-gcc-13 (Ubuntu 13.2.0-23ubuntu4) 13.2.0, GNU ld (GNU Binutils for Ubuntu) 2.42) #31-Ubuntu SMP PREEMPT_DYNAMIC Sat Apr 20 00:40:06 UTC 2024"
				version, err := dm.extractGCCVersion(procVersion)
				Expect(err).NotTo(HaveOccurred())
				Expect(version).To(Equal("13.2.0"))
			})

			It("should handle GCC version with different patterns", func() {
				testCases := []struct {
					name     string
					input    string
					expected string
				}{
					{
						name:     "Direct GCC version",
						input:    "Linux version 5.4.0 (gcc 9.3.0)",
						expected: "9.3.0",
					},
					{
						name:     "GCC with dash",
						input:    "Linux version 5.4.0 (gcc-9 9.3.0)",
						expected: "9.3.0",
					},
					{
						name:     "GCC with parentheses",
						input:    "Linux version 5.4.0 (gcc (GCC) 8.4.0)",
						expected: "8.4.0",
					},
				}

				for _, tc := range testCases {
					By(tc.name)
					version, err := dm.extractGCCVersion(tc.input)
					Expect(err).NotTo(HaveOccurred())
					Expect(version).To(Equal(tc.expected))
				}
			})

			It("should return error when no GCC version found", func() {
				procVersion := "Linux version 5.4.0 (no gcc here)"
				_, err := dm.extractGCCVersion(procVersion)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("no GCC version found in /proc/version"))
			})

			It("should handle empty input", func() {
				_, err := dm.extractGCCVersion("")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("no GCC version found in /proc/version"))
			})
		})

		Context("extractMajorVersion", func() {
			It("should extract major version from full version string", func() {
				testCases := []struct {
					version  string
					expected int
				}{
					{"11.2.0", 11},
					{"7.5.0", 7},
					{"13.2.0", 13},
					{"9.3.0", 9},
					{"8.4.0", 8},
				}

				for _, tc := range testCases {
					major, err := dm.extractMajorVersion(tc.version)
					Expect(err).NotTo(HaveOccurred())
					Expect(major).To(Equal(tc.expected))
				}
			})

			It("should handle single digit major version", func() {
				major, err := dm.extractMajorVersion("5.4.0")
				Expect(err).NotTo(HaveOccurred())
				Expect(major).To(Equal(5))
			})

			It("should return error for invalid version format", func() {
				_, err := dm.extractMajorVersion("invalid")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to parse major version from invalid"))
			})

			It("should return error for empty version", func() {
				_, err := dm.extractMajorVersion("")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to parse major version from"))
			})
		})

	})

	Context("enableFIPSIfRequired", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should skip FIPS setup when UBUNTU_PRO_TOKEN is not set", func() {
			// Set empty token in config
			dm.cfg.UbuntuProToken = ""

			// No mocks should be called
			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip FIPS setup when not running on Ubuntu", func() {
			// Set Ubuntu Pro token in config
			dm.cfg.UbuntuProToken = "test-token-12345"

			// Mock GetOSType to return RedHat
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeRedHat, nil)

			// No FIPS commands should be executed
			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip FIPS setup when running on SLES", func() {
			// Set Ubuntu Pro token in config
			dm.cfg.UbuntuProToken = "test-token-12345"

			// Mock GetOSType to return SLES
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeSLES, nil)

			// No FIPS commands should be executed
			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should enable FIPS successfully on Ubuntu", func() {
			// Set Ubuntu Pro token in config
			dm.cfg.UbuntuProToken = "test-token-12345"

			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock update-ca-certificates command
			cmdMock.EXPECT().RunCommand(ctx, "update-ca-certificates").Return("", "", nil)

			// Mock pro attach command
			cmdMock.EXPECT().RunCommand(ctx, "pro", "attach", "--no-auto-enable", "test-token-12345").Return("", "", nil)

			// Mock pro enable command
			cmdMock.EXPECT().RunCommand(ctx, "pro", "enable", "--access-only", "--assume-yes", "fips-updates").Return("", "", nil)

			// Mock apt-get install command
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yqq", "install", "--no-install-recommends", "ubuntu-fips-userspace").Return("", "", nil)

			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when GetOSType fails", func() {
			// Set Ubuntu Pro token in config
			dm.cfg.UbuntuProToken = "test-token-12345"

			expectedError := errors.New("failed to get OS type")
			hostMock.EXPECT().GetOSType(ctx).Return("", expectedError)

			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get OS type"))
		})

		It("should return error when update-ca-certificates fails", func() {
			// Set Ubuntu Pro token in config
			dm.cfg.UbuntuProToken = "test-token-12345"

			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock update-ca-certificates command failure
			expectedError := errors.New("ca certificates update failed")
			cmdMock.EXPECT().RunCommand(ctx, "update-ca-certificates").Return("", "", expectedError)

			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to update CA certificates"))
		})

		It("should return error when pro attach fails", func() {
			// Set Ubuntu Pro token in config
			dm.cfg.UbuntuProToken = "test-token-12345"

			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock update-ca-certificates command
			cmdMock.EXPECT().RunCommand(ctx, "update-ca-certificates").Return("", "", nil)

			// Mock pro attach command failure
			expectedError := errors.New("pro attach failed")
			cmdMock.EXPECT().RunCommand(ctx, "pro", "attach", "--no-auto-enable", "test-token-12345").Return("", "", expectedError)

			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to attach Ubuntu Pro subscription"))
		})

		It("should return error when pro enable fips-updates fails", func() {
			// Set Ubuntu Pro token in config
			dm.cfg.UbuntuProToken = "test-token-12345"

			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock update-ca-certificates command
			cmdMock.EXPECT().RunCommand(ctx, "update-ca-certificates").Return("", "", nil)

			// Mock pro attach command
			cmdMock.EXPECT().RunCommand(ctx, "pro", "attach", "--no-auto-enable", "test-token-12345").Return("", "", nil)

			// Mock pro enable command failure
			expectedError := errors.New("pro enable failed")
			cmdMock.EXPECT().RunCommand(ctx, "pro", "enable", "--access-only", "--assume-yes", "fips-updates").Return("", "", expectedError)

			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to enable FIPS updates"))
		})

		It("should return error when apt-get install ubuntu-fips-userspace fails", func() {
			// Set Ubuntu Pro token in config
			dm.cfg.UbuntuProToken = "test-token-12345"

			// Mock GetOSType to return Ubuntu
			hostMock.EXPECT().GetOSType(ctx).Return(constants.OSTypeUbuntu, nil)

			// Mock update-ca-certificates command
			cmdMock.EXPECT().RunCommand(ctx, "update-ca-certificates").Return("", "", nil)

			// Mock pro attach command
			cmdMock.EXPECT().RunCommand(ctx, "pro", "attach", "--no-auto-enable", "test-token-12345").Return("", "", nil)

			// Mock pro enable command
			cmdMock.EXPECT().RunCommand(ctx, "pro", "enable", "--access-only", "--assume-yes", "fips-updates").Return("", "", nil)

			// Mock apt-get install command failure
			expectedError := errors.New("apt-get install failed")
			cmdMock.EXPECT().RunCommand(ctx, "apt-get", "-yqq", "install", "--no-install-recommends", "ubuntu-fips-userspace").Return("", "", expectedError)

			err := dm.enableFIPSIfRequired(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to install ubuntu-fips-userspace"))
		})
	})

	Context("mountRootfs", func() {
		It("should successfully mount when no mount exists", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock mount --make-runbindable /sys
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)

			// Mock mount --make-private /sys
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)

			// Mock mount -l to check if mount exists (returns no mellanox mounts)
			mountOutput := "/dev/sda1 on / type ext4 (rw,relatime)\n/dev/sdb1 on /data type ext4 (rw,relatime)\n"
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return(mountOutput, "", nil)

			// Mock mkdir -p for mount path
			osMock.EXPECT().MkdirAll("/run/mellanox/drivers/usr/src", os.FileMode(0o755)).Return(nil)

			// Mock mount --rbind
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "/usr/src/", "/run/mellanox/drivers/usr/src").Return("", "", nil)

			err := dm.mountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should unmount stale mount and remount when mellanox mount already exists", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock mount --make-runbindable /sys
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)

			// Mock mount --make-private /sys
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)

			// Mock mount -l to check if mount exists (returns existing mellanox mount,
			// which may be stale leftover from a previous, non-gracefully-terminated container)
			mountOutput := "/dev/sda1 on / type ext4 (rw,relatime)\n/usr/src/ on /run/mellanox/drivers/usr/src/ type none (rw,relatime)\n"
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return(mountOutput, "", nil)

			// Should unmount the existing (possibly stale) mount before recreating it
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "/run/mellanox/drivers/usr/src").Return("", "", nil)

			// Should still (re)create the mount directory and rbind mount fresh
			osMock.EXPECT().MkdirAll("/run/mellanox/drivers/usr/src", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "/usr/src/", "/run/mellanox/drivers/usr/src").Return("", "", nil)

			err := dm.mountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should proceed with remount even when unmounting the stale mount fails", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)

			mountOutput := "/dev/sda1 on / type ext4 (rw,relatime)\n/usr/src/ on /run/mellanox/drivers/usr/src/ type none (rw,relatime)\n"
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return(mountOutput, "", nil)

			// Unmount failure should be logged and not block the remount
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "/run/mellanox/drivers/usr/src").
				Return("", "target is busy", errors.New("umount failed"))

			osMock.EXPECT().MkdirAll("/run/mellanox/drivers/usr/src", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "/usr/src/", "/run/mellanox/drivers/usr/src").Return("", "", nil)

			err := dm.mountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip mount when mellanox tmpfs mount exists but not regular mount", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock mount --make-runbindable /sys
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)

			// Mock mount --make-private /sys
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)

			// Mock mount -l to check if mount exists (returns tmpfs mount - should be ignored)
			mountOutput := "/dev/sda1 on / type ext4 (rw,relatime)\ntmpfs on /run/mellanox/tmp type tmpfs (rw,nosuid,nodev,mode=755)\n"
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return(mountOutput, "", nil)

			// Should call mkdir and mount --rbind since tmpfs doesn't count
			osMock.EXPECT().MkdirAll("/run/mellanox/drivers/usr/src", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "/usr/src/", "/run/mellanox/drivers/usr/src").Return("", "", nil)

			err := dm.mountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should fail when mount --make-runbindable fails", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "permission denied", errors.New("mount failed"))

			err := dm.mountRootfs(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to make /sys runbindable"))
		})

		It("should fail when mount --make-private fails", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "permission denied", errors.New("mount failed"))

			err := dm.mountRootfs(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to make /sys private"))
		})

		It("should fail when mkdir fails", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("", "", nil)
			osMock.EXPECT().MkdirAll("/run/mellanox/drivers/usr/src", os.FileMode(0o755)).Return(errors.New("permission denied"))

			err := dm.mountRootfs(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to create mount directory"))
		})

		It("should fail when mount --rbind fails", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("", "", nil)
			osMock.EXPECT().MkdirAll("/run/mellanox/drivers/usr/src", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "/usr/src/", "/run/mellanox/drivers/usr/src").Return("", "mount failed", errors.New("mount error"))

			err := dm.mountRootfs(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to rbind mount"))
		})

		It("should handle mount -l failure gracefully and proceed with mount", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-runbindable", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--make-private", "/sys").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "-l").Return("", "", errors.New("mount command failed"))

			// Should proceed with mounting even if mount -l fails
			osMock.EXPECT().MkdirAll("/run/mellanox/drivers/usr/src", os.FileMode(0o755)).Return(nil)
			cmdMock.EXPECT().RunCommand(ctx, "mount", "--rbind", "/usr/src/", "/run/mellanox/drivers/usr/src").Return("", "", nil)

			err := dm.mountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("unmountRootfs", func() {
		It("should successfully unmount when mounts exist (count > 1)", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt -r -o TARGET
			findmntOutput := "/\n/sys\n/run/mellanox/drivers/usr/src\n/run/mellanox/drivers\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock umount -l -R
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "/run/mellanox/drivers").Return("", "", nil)

			// Mock rm -rf
			osMock.EXPECT().RemoveAll("/run/mellanox/drivers/usr/src").Return(nil)

			err := dm.unmountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip unmount when mount count is 1 or less", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt -r -o TARGET with only one mellanox occurrence
			findmntOutput := "/\n/sys\n/run/mellanox/drivers\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Should not call umount or RemoveAll when count <= 1

			err := dm.unmountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip unmount when no mellanox mounts exist", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt -r -o TARGET without any mellanox mounts
			findmntOutput := "/\n/sys\n/proc\n/dev\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Should not call umount or RemoveAll

			err := dm.unmountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle findmnt failure gracefully", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt failing
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return("", "command not found", errors.New("findmnt failed"))

			// Should not call umount or RemoveAll and should not return error

			err := dm.unmountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when umount fails", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt -r -o TARGET
			findmntOutput := "/\n/sys\n/run/mellanox/drivers/usr/src\n/run/mellanox/drivers\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock umount failing
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "/run/mellanox/drivers").Return("", "target busy", errors.New("umount failed"))

			// Should return error (matches mountRootfs pattern)
			err := dm.unmountRootfs(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to unmount"))
			Expect(err.Error()).To(ContainSubstring("target busy"))
		})

		It("should return error when RemoveAll fails", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt -r -o TARGET
			findmntOutput := "/\n/sys\n/run/mellanox/drivers/usr/src\n/run/mellanox/drivers\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock umount succeeding
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "/run/mellanox/drivers").Return("", "", nil)

			// Mock RemoveAll failing
			osMock.EXPECT().RemoveAll("/run/mellanox/drivers/usr/src").Return(errors.New("permission denied"))

			// Should return error (matches mountRootfs pattern)
			err := dm.unmountRootfs(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to remove directory"))
			Expect(err.Error()).To(ContainSubstring("permission denied"))
		})

		It("should return error when umount fails (RemoveAll not called)", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt -r -o TARGET
			findmntOutput := "/\n/sys\n/run/mellanox/drivers/usr/src\n/run/mellanox/drivers\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock umount failing - this will cause early return, RemoveAll won't be called
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "/run/mellanox/drivers").Return("", "target busy", errors.New("umount failed"))

			// Should return error on first failure (matches mountRootfs pattern)
			err := dm.unmountRootfs(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to unmount"))
		})

		It("should count multiple mellanox mount entries correctly", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt with 3 mellanox mount entries
			findmntOutput := "/\n/run/mellanox/drivers\n/run/mellanox/drivers/usr/src\n/run/mellanox/drivers/lib\n/sys\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Should unmount since count (3) > 1
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "/run/mellanox/drivers").Return("", "", nil)
			osMock.EXPECT().RemoveAll("/run/mellanox/drivers/usr/src").Return(nil)

			err := dm.unmountRootfs(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Clear", func() {
		It("should call unmountRootfs and skip cleanup when inventory is reusable and build is complete", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			cfg.NvidiaNicDriversInventoryPath = "/persistent/inventory" // Reusable
			cfg.NvidiaNicDriverVer = "test-version"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)
			dm.driverBuildIncomplete = false // Build completed

			// Mock findmnt (for unmountRootfs) - no mounts exist
			findmntOutput := "/\n/sys\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Should NOT call GetKernelVersion or cleanup methods because isReusable=true and buildIncomplete=false

			err := dm.Clear(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should cleanup temporary inventory when not reusable", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			cfg.NvidiaNicDriversInventoryPath = "" // Empty = not reusable (temporary)
			cfg.NvidiaNicDriverVer = "test-version"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)
			dm.driverBuildIncomplete = false // Build completed but inventory is temporary

			// Mock findmnt (for unmountRootfs)
			findmntOutput := "/\n/sys\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock inventory cleanup - GetKernelVersion
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)

			// When NvidiaNicDriversInventoryPath is empty, checkDriverInventory creates timestamped path
			// like /tmp/nvidia_nic_driver_03-12-2025_14-23-07 without calling Stat
			// We can't predict the timestamp, so we use a matcher for RemoveAll
			osMock.EXPECT().RemoveAll(mock.MatchedBy(func(path string) bool {
				return strings.HasPrefix(path, "/tmp/nvidia_nic_driver_")
			})).Return(nil)

			err := dm.Clear(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should cleanup persistent inventory when build is incomplete", func() {
			inventoryDir := filepath.Join(tempDir, "persistent-inventory")
			Expect(os.MkdirAll(inventoryDir, 0755)).To(Succeed())

			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			cfg.NvidiaNicDriversInventoryPath = inventoryDir // Persistent
			cfg.NvidiaNicDriverVer = "test-version"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)
			dm.driverBuildIncomplete = true // Build incomplete!

			// Mock findmnt (for unmountRootfs)
			findmntOutput := "/\n/sys\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock inventory cleanup - GetKernelVersion
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)

			// Mock checkDriverInventory
			inventoryPath := filepath.Join(inventoryDir, "5.4.0-42-generic", "test-version")
			osMock.EXPECT().Stat(inventoryPath).Return(nil, nil) // Directory exists
			osMock.EXPECT().Stat(inventoryPath+".checksum").Return(nil, os.ErrNotExist)

			// Should remove the inventory because build is incomplete
			osMock.EXPECT().RemoveAll(inventoryPath).Return(nil)

			err := dm.Clear(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle GetKernelVersion failure gracefully during cleanup", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			cfg.NvidiaNicDriversInventoryPath = "" // Temporary
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt (for unmountRootfs)
			findmntOutput := "/\n/sys\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock GetKernelVersion failure - should be handled gracefully
			hostMock.EXPECT().GetKernelVersion(ctx).Return("", errors.New("failed to get kernel version"))

			// Should not fail, just skip cleanup
			err := dm.Clear(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle checkDriverInventory failure gracefully during cleanup", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			cfg.NvidiaNicDriversInventoryPath = "" // Temporary
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt (for unmountRootfs)
			findmntOutput := "/\n/sys\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock GetKernelVersion
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)

			// When NvidiaNicDriversInventoryPath is empty, checkDriverInventory never fails
			// It just returns a timestamped path. So this test should cleanup successfully.
			osMock.EXPECT().RemoveAll(mock.MatchedBy(func(path string) bool {
				return strings.HasPrefix(path, "/tmp/nvidia_nic_driver_")
			})).Return(nil)

			err := dm.Clear(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when RemoveAll fails during cleanup", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			cfg.NvidiaNicDriversInventoryPath = "" // Temporary
			cfg.NvidiaNicDriverVer = "test-version"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt (for unmountRootfs)
			findmntOutput := "/\n/sys\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock GetKernelVersion
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)

			// Mock RemoveAll failure for timestamped temporary path
			expectedError := errors.New("permission denied")
			osMock.EXPECT().RemoveAll(mock.MatchedBy(func(path string) bool {
				return strings.HasPrefix(path, "/tmp/nvidia_nic_driver_")
			})).Return(expectedError)

			// Should return the error
			err := dm.Clear(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("permission denied"))
		})

		It("should cleanup when temporary inventory path is used", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			cfg.NvidiaNicDriversInventoryPath = "" // Temporary
			cfg.NvidiaNicDriverVer = "test-version"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt (for unmountRootfs)
			findmntOutput := "/\n/sys\n/proc\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock GetKernelVersion
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)

			// checkDriverInventory always returns a timestamped path when NvidiaNicDriversInventoryPath is empty
			// So cleanup should always happen for temporary inventory
			osMock.EXPECT().RemoveAll(mock.MatchedBy(func(path string) bool {
				return strings.HasPrefix(path, "/tmp/nvidia_nic_driver_")
			})).Return(nil)

			err := dm.Clear(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should continue with cleanup even when unmountRootfs has errors", func() {
			cfg.MlxDriversMount = "/run/mellanox/drivers"
			cfg.SharedKernelHeadersDir = "/usr/src/"
			cfg.NvidiaNicDriversInventoryPath = "" // Temporary
			cfg.NvidiaNicDriverVer = "test-version"
			dm = New(constants.DriverContainerModePrecompiled, cfg, cmdMock, hostMock, osMock).(*driverMgr)

			// Mock findmnt returning multiple mounts that need unmounting
			findmntOutput := "/\n/run/mellanox/drivers/usr/src\n/run/mellanox/drivers\n"
			cmdMock.EXPECT().RunCommand(ctx, "findmnt", "-r", "-o", "TARGET").Return(findmntOutput, "", nil)

			// Mock umount failing
			cmdMock.EXPECT().RunCommand(ctx, "umount", "-l", "-R", "/run/mellanox/drivers").Return("", "target busy", errors.New("umount failed"))

			// Should still continue with inventory cleanup even though unmount failed
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-42-generic", nil)

			osMock.EXPECT().RemoveAll(mock.MatchedBy(func(path string) bool {
				return strings.HasPrefix(path, "/tmp/nvidia_nic_driver_")
			})).Return(nil)

			err := dm.Clear(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("cleanupDriverInventory", func() {
		BeforeEach(func() {
			dm = New(constants.DriverContainerModeSources, cfg, cmdMock, hostMock, osMock).(*driverMgr)
		})

		It("should skip cleanup when inventory path is not set", func() {
			dm.cfg.NvidiaNicDriversInventoryPath = ""
			err := dm.cleanupDriverInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when GetKernelVersion fails", func() {
			dm.cfg.NvidiaNicDriversInventoryPath = "/inventory"
			expectedError := errors.New("failed to get kernel version")
			hostMock.EXPECT().GetKernelVersion(ctx).Return("", expectedError)

			err := dm.cleanupDriverInventory(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get kernel version"))
		})

		It("should return nil when inventory directory does not exist", func() {
			dm.cfg.NvidiaNicDriversInventoryPath = "/inventory"
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-generic", nil)
			osMock.EXPECT().ReadDir("/inventory").Return(nil, os.ErrNotExist)

			err := dm.cleanupDriverInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle ReadDir failure", func() {
			dm.cfg.NvidiaNicDriversInventoryPath = "/inventory"
			hostMock.EXPECT().GetKernelVersion(ctx).Return("5.4.0-generic", nil)
			expectedError := errors.New("readdir failed")
			osMock.EXPECT().ReadDir("/inventory").Return(nil, expectedError)

			err := dm.cleanupDriverInventory(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to list inventory directory"))
		})

		It("should cleanup old kernel versions and driver versions", func() {
			dm.cfg.NvidiaNicDriversInventoryPath = "/inventory"
			dm.cfg.NvidiaNicDriverVer = "1.0.0"
			kernelVer := "5.4.0-generic"

			hostMock.EXPECT().GetKernelVersion(ctx).Return(kernelVer, nil)

			// Mock inventory directory listing
			// Contains:
			// - 4.15.0-generic (Old kernel, should be removed)
			// - 5.4.0-generic (Current kernel, should be processed)
			// - some-file (Not a dir, should be ignored)
			rootEntries := []os.DirEntry{
				mockDirEntry{name: "4.15.0-generic", isDir: true},
				mockDirEntry{name: "5.4.0-generic", isDir: true},
				mockDirEntry{name: "some-file", isDir: false},
			}
			osMock.EXPECT().ReadDir("/inventory").Return(rootEntries, nil)

			// Expect removal of old kernel directory
			osMock.EXPECT().RemoveAll("/inventory/4.15.0-generic").Return(nil)

			// Mock current kernel directory listing
			// Contains:
			// - 0.9.0 (Old driver, should be removed)
			// - 1.0.0 (Current driver, should be kept)
			// - 1.0.0.checksum (Current checksum, should be kept)
			kernelDirEntries := []os.DirEntry{
				mockDirEntry{name: "0.9.0", isDir: true}, // readDir returns files/dirs, assuming drivers are dirs or files? Code says RemoveAll so it handles both.
				mockDirEntry{name: "1.0.0", isDir: true},
				mockDirEntry{name: "1.0.0.checksum", isDir: false},
			}
			osMock.EXPECT().ReadDir("/inventory/5.4.0-generic").Return(kernelDirEntries, nil)

			// Expect removal of old driver version
			osMock.EXPECT().RemoveAll("/inventory/5.4.0-generic/0.9.0").Return(nil)

			// Do NOT expect removal of current kernel directory because items remain (1.0.0, 1.0.0.checksum)

			err := dm.cleanupDriverInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should remove current kernel directory if all items are removed", func() {
			dm.cfg.NvidiaNicDriversInventoryPath = "/inventory"
			dm.cfg.NvidiaNicDriverVer = "1.0.0"
			kernelVer := "5.4.0-generic"

			hostMock.EXPECT().GetKernelVersion(ctx).Return(kernelVer, nil)

			// Mock inventory directory listing
			rootEntries := []os.DirEntry{
				mockDirEntry{name: "5.4.0-generic", isDir: true},
			}
			osMock.EXPECT().ReadDir("/inventory").Return(rootEntries, nil)

			// Mock current kernel directory listing containing only old versions
			kernelDirEntries := []os.DirEntry{
				mockDirEntry{name: "0.9.0", isDir: true},
			}
			osMock.EXPECT().ReadDir("/inventory/5.4.0-generic").Return(kernelDirEntries, nil)

			// Expect removal of old driver version
			osMock.EXPECT().RemoveAll("/inventory/5.4.0-generic/0.9.0").Return(nil)

			// Expect removal of kernel directory since all items were removed
			osMock.EXPECT().RemoveAll("/inventory/5.4.0-generic").Return(nil)

			err := dm.cleanupDriverInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle ReadDir failure for kernel directory gracefully", func() {
			dm.cfg.NvidiaNicDriversInventoryPath = "/inventory"
			kernelVer := "5.4.0-generic"

			hostMock.EXPECT().GetKernelVersion(ctx).Return(kernelVer, nil)

			rootEntries := []os.DirEntry{
				mockDirEntry{name: "5.4.0-generic", isDir: true},
			}
			osMock.EXPECT().ReadDir("/inventory").Return(rootEntries, nil)

			// Mock failure reading the kernel directory
			osMock.EXPECT().ReadDir("/inventory/5.4.0-generic").Return(nil, errors.New("readdir failed"))

			// Should continue without error
			err := dm.cleanupDriverInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should handle RemoveAll failure gracefully", func() {
			dm.cfg.NvidiaNicDriversInventoryPath = "/inventory"
			dm.cfg.NvidiaNicDriverVer = "1.0.0"
			kernelVer := "5.4.0-generic"

			hostMock.EXPECT().GetKernelVersion(ctx).Return(kernelVer, nil)

			rootEntries := []os.DirEntry{
				mockDirEntry{name: "4.15.0-generic", isDir: true}, // Old kernel
				mockDirEntry{name: "5.4.0-generic", isDir: true},
			}
			osMock.EXPECT().ReadDir("/inventory").Return(rootEntries, nil)

			// Expect removal of old kernel directory to fail
			osMock.EXPECT().RemoveAll("/inventory/4.15.0-generic").Return(errors.New("remove failed"))

			// Should continue to process other directories
			kernelDirEntries := []os.DirEntry{
				mockDirEntry{name: "0.9.0", isDir: true},
			}
			osMock.EXPECT().ReadDir("/inventory/5.4.0-generic").Return(kernelDirEntries, nil)
			osMock.EXPECT().RemoveAll("/inventory/5.4.0-generic/0.9.0").Return(nil)
			osMock.EXPECT().RemoveAll("/inventory/5.4.0-generic").Return(nil)

			err := dm.cleanupDriverInventory(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})

// Helper struct for mocking os.DirEntry
type mockDirEntry struct {
	name  string
	isDir bool
}

func (m mockDirEntry) Name() string               { return m.name }
func (m mockDirEntry) IsDir() bool                { return m.isDir }
func (m mockDirEntry) Type() os.FileMode          { return 0 }
func (m mockDirEntry) Info() (os.FileInfo, error) { return nil, nil }

var _ = Describe("Driver OFED Blacklist", func() {
	Context("generateOfedModulesBlacklist", func() {
		var (
			dm       *driverMgr
			cmdMock  *cmdMockPkg.Interface
			hostMock *hostMockPkg.Interface
			ctx      context.Context
			tempDir  string
		)

		BeforeEach(func() {
			cmdMock = cmdMockPkg.NewInterface(GinkgoT())
			hostMock = hostMockPkg.NewInterface(GinkgoT())
			ctx = context.Background()
			tempDir = GinkgoT().TempDir()
		})

		It("should create blacklist file with all modules", func() {
			blacklistFile := filepath.Join(tempDir, "blacklist-ofed-modules.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules: []string{
					"mlx5_core",
					"mlx5_ib",
					"ib_umad",
					"ib_uverbs",
					"ib_ipoib",
					"rdma_cm",
					"rdma_ucm",
					"ib_core",
					"ib_cm",
				},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Read and verify content
			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_core"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_ib"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_umad"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_uverbs"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_ipoib"))
			Expect(contentStr).To(ContainSubstring("blacklist rdma_cm"))
			Expect(contentStr).To(ContainSubstring("blacklist rdma_ucm"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_core"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_cm"))
		})

		It("should handle empty modules list", func() {
			blacklistFile := filepath.Join(tempDir, "empty-blacklist.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules:     []string{},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Read and verify content - should only have header
			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading"))

			// Count blacklist lines - should be 0 (only header comment)
			lines := strings.Split(contentStr, "\n")
			blacklistLines := 0
			for _, line := range lines {
				if strings.HasPrefix(strings.TrimSpace(line), "blacklist") {
					blacklistLines++
				}
			}
			Expect(blacklistLines).To(Equal(0))
		})

		It("should skip empty or whitespace-only module names", func() {
			blacklistFile := filepath.Join(tempDir, "filtered-blacklist.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules: []string{
					"mlx5_core",
					"",    // empty string
					"   ", // whitespace only
					"mlx5_ib",
					"\t\n", // whitespace with newlines
					"ib_umad",
				},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Read and verify content
			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_core"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_ib"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_umad"))

			// Count blacklist lines - should be 3 (empty and whitespace entries should be skipped)
			lines := strings.Split(contentStr, "\n")
			blacklistLines := 0
			for _, line := range lines {
				if strings.HasPrefix(strings.TrimSpace(line), "blacklist") {
					blacklistLines++
				}
			}
			Expect(blacklistLines).To(Equal(3))
		})

		It("should handle single module", func() {
			blacklistFile := filepath.Join(tempDir, "single-module.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules:     []string{"mlx5_core"},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Read and verify content
			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_core"))

			// Count blacklist lines - should be 1
			lines := strings.Split(contentStr, "\n")
			blacklistLines := 0
			for _, line := range lines {
				if strings.HasPrefix(strings.TrimSpace(line), "blacklist") {
					blacklistLines++
				}
			}
			Expect(blacklistLines).To(Equal(1))
		})

		It("should include third-party RDMA modules in blacklist when flag is true", func() {
			blacklistFile := filepath.Join(tempDir, "third-party-rdma-blacklist.conf")
			thirdPartyModules := []string{
				"bnxt_re", "efa", "erdma", "iw_cxgb4", "hfi1", "hns_roce",
				"ionic_rdma", "irdma", "ib_qib", "mana_ib", "ocrdma", "qedr",
				"rdma_rxe", "siw", "vmw_pvrdma",
			}
			cfg := config.Config{
				OfedBlacklistModulesFile:    blacklistFile,
				OfedBlacklistModules:        []string{"mlx5_core", "mlx5_ib"},
				ThirdPartyRDMAModules:       thirdPartyModules,
				UnloadThirdPartyRdmaModules: true,
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Read and verify content
			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_core"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_ib"))
			Expect(contentStr).To(ContainSubstring("# blacklist third-party RDMA modules to prevent reload conflicts"))
			// Verify a few representative third-party modules
			Expect(contentStr).To(ContainSubstring("blacklist bnxt_re"))
			Expect(contentStr).To(ContainSubstring("blacklist qedr"))
			Expect(contentStr).To(ContainSubstring("blacklist siw"))

			// Count blacklist lines - should be 2 OFED + len(thirdPartyModules)
			lines := strings.Split(contentStr, "\n")
			blacklistLines := 0
			for _, line := range lines {
				if strings.HasPrefix(strings.TrimSpace(line), "blacklist") {
					blacklistLines++
				}
			}
			Expect(blacklistLines).To(Equal(2 + len(thirdPartyModules)))
		})

		It("should not include third-party RDMA modules section when flag is false", func() {
			blacklistFile := filepath.Join(tempDir, "no-third-party-rdma-blacklist.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile:    blacklistFile,
				OfedBlacklistModules:        []string{"mlx5_core", "mlx5_ib"},
				UnloadThirdPartyRdmaModules: false,
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Read and verify content
			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_core"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_ib"))
			Expect(contentStr).NotTo(ContainSubstring("# blacklist third-party RDMA modules to prevent reload conflicts"))

			// Count blacklist lines - should be 2 (only OFED)
			lines := strings.Split(contentStr, "\n")
			blacklistLines := 0
			for _, line := range lines {
				if strings.HasPrefix(strings.TrimSpace(line), "blacklist") {
					blacklistLines++
				}
			}
			Expect(blacklistLines).To(Equal(2))
		})

		It("should include mlx5 auxiliary modules in blacklist when configured", func() {
			blacklistFile := filepath.Join(tempDir, "mlx5-auxiliary-blacklist.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules:     []string{"mlx5_core"},
				Mlx5AuxiliaryModules:     []string{"mlx5_vdpa", "mlx5_fwctl", "mlx5_dpll"},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist mlx5 auxiliary modules to prevent reload races"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_vdpa"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_fwctl"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_dpll"))
		})
	})

	Context("removeOfedModulesBlacklist", func() {
		var (
			dm       *driverMgr
			cmdMock  *cmdMockPkg.Interface
			hostMock *hostMockPkg.Interface
			ctx      context.Context
			tempDir  string
		)

		BeforeEach(func() {
			cmdMock = cmdMockPkg.NewInterface(GinkgoT())
			hostMock = hostMockPkg.NewInterface(GinkgoT())
			ctx = context.Background()
			tempDir = GinkgoT().TempDir()
		})

		It("should remove existing blacklist file", func() {
			blacklistFile := filepath.Join(tempDir, "blacklist.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules:     []string{"mlx5_core"},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			// First create the file
			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Now remove it
			err = dm.removeOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file is removed
			_, err = os.Stat(blacklistFile)
			Expect(err).To(HaveOccurred())
			Expect(os.IsNotExist(err)).To(BeTrue())
		})

		It("should handle file not existing gracefully", func() {
			blacklistFile := filepath.Join(tempDir, "nonexistent.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules:     []string{"mlx5_core"},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			// Try to remove non-existent file
			err := dm.removeOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should handle multiple remove operations", func() {
			blacklistFile := filepath.Join(tempDir, "multi-remove.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules:     []string{"mlx5_core"},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			// Create file
			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Remove it multiple times - should not error
			err = dm.removeOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			err = dm.removeOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			err = dm.removeOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("Integration tests", func() {
		var (
			dm       *driverMgr
			cmdMock  *cmdMockPkg.Interface
			hostMock *hostMockPkg.Interface
			ctx      context.Context
			tempDir  string
		)

		BeforeEach(func() {
			cmdMock = cmdMockPkg.NewInterface(GinkgoT())
			hostMock = hostMockPkg.NewInterface(GinkgoT())
			ctx = context.Background()
			tempDir = GinkgoT().TempDir()
		})

		It("should create and then remove blacklist file", func() {
			blacklistFile := filepath.Join(tempDir, "integration-test.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules:     []string{"mlx5_core", "mlx5_ib", "ib_umad"},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			// Test creation
			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists and has correct content
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_core"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_ib"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_umad"))

			// Test removal
			err = dm.removeOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file is removed
			_, err = os.Stat(blacklistFile)
			Expect(err).To(HaveOccurred())
			Expect(os.IsNotExist(err)).To(BeTrue())
		})

		It("should handle complex module list with mixed valid and invalid entries", func() {
			blacklistFile := filepath.Join(tempDir, "complex-test.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules: []string{
					"mlx5_core",
					"", // empty string
					"mlx5_ib",
					"   ", // whitespace only
					"ib_umad",
					"\t\n", // whitespace with newlines
					"ib_uverbs",
					"", // another empty string
					"rdma_cm",
				},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			// Test creation
			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Read and verify content
			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_core"))
			Expect(contentStr).To(ContainSubstring("blacklist mlx5_ib"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_umad"))
			Expect(contentStr).To(ContainSubstring("blacklist ib_uverbs"))
			Expect(contentStr).To(ContainSubstring("blacklist rdma_cm"))

			// Count blacklist lines - should be 5 (empty and whitespace entries should be skipped)
			lines := strings.Split(contentStr, "\n")
			blacklistLines := 0
			for _, line := range lines {
				if strings.HasPrefix(strings.TrimSpace(line), "blacklist") {
					blacklistLines++
				}
			}
			Expect(blacklistLines).To(Equal(5))

			// Test removal
			err = dm.removeOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file is removed
			_, err = os.Stat(blacklistFile)
			Expect(err).To(HaveOccurred())
			Expect(os.IsNotExist(err)).To(BeTrue())
		})

		It("should handle default configuration values", func() {
			blacklistFile := filepath.Join(tempDir, "default-config.conf")
			cfg := config.Config{
				OfedBlacklistModulesFile: blacklistFile,
				OfedBlacklistModules: []string{
					"mlx5_core",
					"mlx5_ib",
					"ib_umad",
					"ib_uverbs",
					"ib_ipoib",
					"rdma_cm",
					"rdma_ucm",
					"ib_core",
					"ib_cm",
				},
			}

			dm = &driverMgr{
				cfg:  cfg,
				cmd:  cmdMock,
				host: hostMock,
				os:   wrappers.NewOS(),
			}

			// Test creation with default modules
			err := dm.generateOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file exists
			_, err = os.Stat(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			// Read and verify content matches expected default modules
			content, err := os.ReadFile(blacklistFile)
			Expect(err).ToNot(HaveOccurred())

			contentStr := string(content)
			Expect(contentStr).To(ContainSubstring("# blacklist ofed-related modules on host to prevent inbox or host OFED driver loading"))

			// Verify all expected modules are present
			expectedModules := []string{
				"mlx5_core", "mlx5_ib", "ib_umad", "ib_uverbs", "ib_ipoib",
				"rdma_cm", "rdma_ucm", "ib_core", "ib_cm",
			}
			for _, module := range expectedModules {
				Expect(contentStr).To(ContainSubstring("blacklist " + module))
			}

			// Test removal
			err = dm.removeOfedModulesBlacklist(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Verify file is removed
			_, err = os.Stat(blacklistFile)
			Expect(err).To(HaveOccurred())
			Expect(os.IsNotExist(err)).To(BeTrue())
		})
	})
})

// fixedBootIDOS serves a constant boot ID so DTK setup tests do not depend on the host's /proc.
type fixedBootIDOS struct{ wrappers.OSWrapper }

func (f fixedBootIDOS) ReadFile(path string) ([]byte, error) {
	if strings.HasSuffix(path, "boot_id") {
		return []byte("test-boot-id\n"), nil
	}
	return f.OSWrapper.ReadFile(path)
}

var _ = Describe("Driver DTK setup", func() {
	var (
		cmdMock  *cmdMockPkg.Interface
		hostMock *hostMockPkg.Interface
		ctx      context.Context
		tempDir  string
	)

	BeforeEach(func() {
		cmdMock = cmdMockPkg.NewInterface(GinkgoT())
		hostMock = hostMockPkg.NewInterface(GinkgoT())
		ctx = context.Background()
		tempDir = GinkgoT().TempDir()
	})

	Context("dtkSetupDriverBuild dtk.env generation", func() {
		// mockCpCalls sets up the three RunCommand expectations for the cp invocations
		// inside dtkSetupDriverBuild (driver sources, entrypoint binary, build script).
		mockCpCalls := func(dm *driverMgr, sharedDir string) {
			srcDir := dm.cfg.NvidiaNicDriverPath
			destDir := filepath.Join(sharedDir, "MLNX_OFED_SRC-"+dm.cfg.NvidiaNicDriverVer)
			cmdMock.EXPECT().RunCommand(mock.Anything, "cp", "-rT", srcDir, destDir).Return("", "", nil)
			// Files are copied to a temp sibling and renamed so a running binary can be replaced.
			entrypointDest := filepath.Join(sharedDir, "entrypoint")
			cmdMock.EXPECT().RunCommand(mock.Anything, "cp", "/root/entrypoint", entrypointDest+".tmp").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(mock.Anything, "mv", "-f", entrypointDest+".tmp", entrypointDest).Return("", "", nil)
			scriptDest := filepath.Join(sharedDir, filepath.Base(constants.DtkOcpBuildScriptPath))
			cmdMock.EXPECT().RunCommand(mock.Anything, "cp", constants.DtkOcpBuildScriptPath, scriptDest+".tmp").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(mock.Anything, "mv", "-f", scriptDest+".tmp", scriptDest).Return("", "", nil)
		}

		It("should write USE_DKMS=true into dtk.env when UseDKMS is true", func() {
			cfg := config.Config{
				NvidiaNicDriverVer:  "26.04-0.5.3.0",
				NvidiaNicDriverPath: "/run/mellanox/src/MLNX_OFED_SRC-26.04-0.5.3.0",
				UseDKMS:             true,
				EnableNfsRdma:       true,
			}
			dm := &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: fixedBootIDOS{wrappers.NewOS()}}

			sharedDir := filepath.Join(tempDir, "dkms-true")
			startFlagPath := filepath.Join(sharedDir, "dtk_start_compile")
			doneFlagPath := filepath.Join(sharedDir, "dtk_done_compile_ver")
			kernelVersion := "5.14.0-687.13.1.el9_8.x86_64"

			mockCpCalls(dm, sharedDir)
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(&host.RedhatVersionInfo{
				MajorVersion:     4,
				FullVersion:      "4.18",
				RHELVersion:      "9.8",
				OpenShiftVersion: "4.18",
			}, nil)

			Expect(os.MkdirAll(sharedDir, 0o755)).To(Succeed())
			failFlag := filepath.Join(sharedDir, constants.DtkFailedCompileFlag)
			Expect(os.WriteFile(failFlag, []byte("previous failure"), 0o644)).To(Succeed())

			err := dm.dtkSetupDriverBuild(ctx, sharedDir, startFlagPath, doneFlagPath, kernelVersion)
			Expect(err).NotTo(HaveOccurred())

			content, err := os.ReadFile(filepath.Join(sharedDir, "dtk.env"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(content)).To(ContainSubstring(`export USE_DKMS="true"`))
			startBody, err := os.ReadFile(startFlagPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(startBody)).To(Equal("test-boot-id"))
			_, err = os.Stat(failFlag)
			Expect(os.IsNotExist(err)).To(BeTrue())
			Expect(string(content)).To(ContainSubstring(`export APPEND_DRIVER_BUILD_FLAGS="--kernel 5.14.0-687.13.1.el9_8.x86_64 --distro rhel9.8"`))
			// Sanity-check that other required fields are also present
			Expect(string(content)).NotTo(ContainSubstring("USE_NEW_ENTRYPOINT"))
			Expect(string(content)).To(ContainSubstring(`export NVIDIA_NIC_DRIVER_VER="26.04-0.5.3.0"`))
		})

		It("should write USE_DKMS=false into dtk.env when UseDKMS is false", func() {
			cfg := config.Config{
				NvidiaNicDriverVer:  "26.04-0.5.3.0",
				NvidiaNicDriverPath: "/run/mellanox/src/MLNX_OFED_SRC-26.04-0.5.3.0",
				UseDKMS:             false,
				EnableNfsRdma:       true,
			}
			dm := &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: fixedBootIDOS{wrappers.NewOS()}}

			sharedDir := filepath.Join(tempDir, "dkms-false")
			startFlagPath := filepath.Join(sharedDir, "dtk_start_compile")
			doneFlagPath := filepath.Join(sharedDir, "dtk_done_compile_ver")
			kernelVersion := "5.14.0-687.13.1.el9_8.x86_64"

			mockCpCalls(dm, sharedDir)
			hostMock.EXPECT().GetRedHatVersionInfo(ctx).Return(&host.RedhatVersionInfo{
				MajorVersion:     4,
				FullVersion:      "4.18",
				RHELVersion:      "9.8",
				OpenShiftVersion: "4.18",
			}, nil)

			err := dm.dtkSetupDriverBuild(ctx, sharedDir, startFlagPath, doneFlagPath, kernelVersion)
			Expect(err).NotTo(HaveOccurred())

			content, err := os.ReadFile(filepath.Join(sharedDir, "dtk.env"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(content)).To(ContainSubstring(`export USE_DKMS="false"`))
		})

		It("replaces the entrypoint by rename so a busy binary does not fail the copy", func() {
			dm := &driverMgr{cmd: cmdMock}
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/src", "/dst.tmp").Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "mv", "-f", "/dst.tmp", "/dst").Return("", "", nil)
			Expect(dm.copyFileReplacing(ctx, "/src", "/dst")).To(Succeed())
		})

		It("does not rename when the temporary copy fails", func() {
			dm := &driverMgr{cmd: cmdMock}
			cmdMock.EXPECT().RunCommand(ctx, "cp", "/src", "/dst.tmp").Return("", "", errors.New("no space"))
			Expect(dm.copyFileReplacing(ctx, "/src", "/dst")).To(MatchError("no space"))
		})

		It("discards a done flag that has no built RPMs", func() {
			cfg := config.Config{NvidiaNicDriverVer: "26.04-0.5.3.0"}
			dm := &driverMgr{cfg: cfg, os: wrappers.NewOS()}
			sharedDir := GinkgoT().TempDir()
			doneFlag := filepath.Join(sharedDir, "dtk_done_compile_26_04_0_5_3_0")
			Expect(os.WriteFile(doneFlag, nil, 0o644)).To(Succeed())

			Expect(dm.discardStaleDoneFlag(ctx, sharedDir, doneFlag)).To(Succeed())
			_, err := os.Stat(doneFlag)
			Expect(os.IsNotExist(err)).To(BeTrue())
		})

		It("keeps a done flag that has built RPMs behind it", func() {
			ver := "26.04-0.5.3.0"
			cfg := config.Config{NvidiaNicDriverVer: ver}
			dm := &driverMgr{cfg: cfg, os: wrappers.NewOS()}
			sharedDir := GinkgoT().TempDir()
			doneFlag := filepath.Join(sharedDir, "dtk_done_compile_26_04_0_5_3_0")
			Expect(os.WriteFile(doneFlag, nil, 0o644)).To(Succeed())
			rpmDir := filepath.Join(sharedDir, dtk.SourceDirName(ver), "RPMS", "redhat-release-9.8", "x86_64")
			Expect(os.MkdirAll(rpmDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(rpmDir, "a.rpm"), []byte("x"), 0o644)).To(Succeed())

			Expect(dm.discardStaleDoneFlag(ctx, sharedDir, doneFlag)).To(Succeed())
			_, err := os.Stat(doneFlag)
			Expect(err).NotTo(HaveOccurred())
		})

		It("returns an error when the stale done flag cannot be removed", func() {
			cfg := config.Config{NvidiaNicDriverVer: "26.04-0.5.3.0"}
			osMock := wrappersMockPkg.NewOSWrapper(GinkgoT())
			dm := &driverMgr{cfg: cfg, os: osMock}
			sharedDir := GinkgoT().TempDir()
			doneFlag := filepath.Join(sharedDir, "dtk_done_compile_26_04_0_5_3_0")
			osMock.EXPECT().Stat(doneFlag).Return(nil, nil)
			osMock.EXPECT().RemoveAll(doneFlag).Return(errors.New("eperm"))

			err := dm.discardStaleDoneFlag(ctx, sharedDir, doneFlag)
			Expect(err).To(MatchError(ContainSubstring("failed to remove stale done flag")))
		})

		It("stops waiting when the sidecar reports a failed build", func() {
			dm := &driverMgr{os: wrappers.NewOS()}
			dir := GinkgoT().TempDir()
			doneFlag := filepath.Join(dir, "done")
			startFlag := filepath.Join(dir, constants.DtkStartCompileFlag)
			Expect(os.WriteFile(filepath.Join(dir, constants.DtkFailedCompileFlag), []byte("produced no RPMs"), 0o644)).To(Succeed())

			err := dm.dtkWaitForBuild(context.Background(), doneFlag, startFlag)
			Expect(errors.Is(err, errDTKCompileFailed)).To(BeTrue())
			Expect(err).To(MatchError(ContainSubstring("produced no RPMs")))
		})

		It("should derive DTK distro version from kernel when RHCOS does not expose RHEL_VERSION", func() {
			versionInfo := &host.RedhatVersionInfo{
				MajorVersion:     4,
				FullVersion:      "4.18",
				OpenShiftVersion: "4.18",
			}

			Expect(redHatDistroVersion(versionInfo, "5.14.0-687.13.1.el9_8.x86_64")).To(Equal("9.8"))
		})
	})

	Context("when a DTK build must be retried", func() {
		const (
			driverVer     = "26.04-0.5.3.0"
			kernelVersion = "5.14.0-687.13.1.el9_8.x86_64"
			failReason    = "produced no RPMs"
		)

		var (
			dm         *driverMgr
			sharedDir  string
			startFlag  string
			failFlag   string
			doneFlag   string
			inventory  string
			attemptCtx context.Context
		)

		BeforeEach(func() {
			orig := dtkBuildPollInterval
			dtkBuildPollInterval = 2 * time.Millisecond
			DeferCleanup(func() { dtkBuildPollInterval = orig })

			var cancel context.CancelFunc
			attemptCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			DeferCleanup(cancel)

			cfg := config.Config{
				NvidiaNicDriverVer:  driverVer,
				NvidiaNicDriverPath: "/run/mellanox/src/MLNX_OFED_SRC-" + driverVer,
				DtkOcpNicSharedDir:  tempDir,
				EnableNfsRdma:       true,
				UseDKMS:             true,
			}
			dm = &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: fixedBootIDOS{wrappers.NewOS()}}
			sharedDir = filepath.Join(tempDir, sanitizeKernelVersion(kernelVersion))
			startFlag = filepath.Join(sharedDir, constants.DtkStartCompileFlag)
			failFlag = filepath.Join(sharedDir, constants.DtkFailedCompileFlag)
			verSanitized := strings.ReplaceAll(strings.ReplaceAll(driverVer, ".", "_"), "-", "_")
			doneFlag = filepath.Join(sharedDir, constants.DtkDoneCompileFlagPrefix+verSanitized)
			inventory = filepath.Join(tempDir, "inventory")
		})

		expectPreparations := func(times int) {
			destDir := filepath.Join(sharedDir, dtk.SourceDirName(driverVer))
			cmdMock.EXPECT().RunCommand(mock.Anything, "cp", "-rT", dm.cfg.NvidiaNicDriverPath, destDir).
				Return("", "", nil).Times(times)
			entrypointDest := filepath.Join(sharedDir, "entrypoint")
			cmdMock.EXPECT().RunCommand(mock.Anything, "cp", "/root/entrypoint", entrypointDest+".tmp").
				Return("", "", nil).Times(times)
			cmdMock.EXPECT().RunCommand(mock.Anything, "mv", "-f", entrypointDest+".tmp", entrypointDest).
				Return("", "", nil).Times(times)
			scriptDest := filepath.Join(sharedDir, filepath.Base(constants.DtkOcpBuildScriptPath))
			cmdMock.EXPECT().RunCommand(mock.Anything, "cp", constants.DtkOcpBuildScriptPath, scriptDest+".tmp").
				Return("", "", nil).Times(times)
			cmdMock.EXPECT().RunCommand(mock.Anything, "mv", "-f", scriptDest+".tmp", scriptDest).
				Return("", "", nil).Times(times)
			hostMock.EXPECT().GetRedHatVersionInfo(mock.Anything).Return(&host.RedhatVersionInfo{
				MajorVersion:     4,
				FullVersion:      "4.18",
				RHELVersion:      "9.8",
				OpenShiftVersion: "4.18",
			}, nil).Times(times)
		}

		// reportFailureThen writes the sidecar failure once the first start flag exists,
		// then runs afterClear after the retry deletes that failure flag.
		reportFailureThen := func(afterClear func(g Gomega)) {
			go func() {
				defer GinkgoRecover()
				g := NewWithT(GinkgoT())
				g.Eventually(startFlag).WithTimeout(4 * time.Second).WithPolling(2 * time.Millisecond).Should(BeAnExistingFile())
				g.Expect(os.WriteFile(failFlag, []byte(failReason), 0o644)).To(Succeed())
				g.Eventually(failFlag).WithTimeout(4 * time.Second).WithPolling(2 * time.Millisecond).ShouldNot(BeAnExistingFile())
				afterClear(g)
			}()
		}

		It("prepares sources again after the sidecar reports a failed build", func() {
			expectPreparations(2)
			cmdMock.EXPECT().RunCommand(mock.Anything, "mkdir", "-p", inventory).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(mock.Anything, "uname", "-m").Return("x86_64", "", nil)
			cmdMock.EXPECT().RunCommand(mock.Anything, "cp", "-f", mock.Anything, mock.Anything).Return("", "", nil)

			reportFailureThen(func(g Gomega) {
				rpmDir := filepath.Join(sharedDir, dtk.SourceDirName(driverVer), "RPMS", "redhat-release-9.8", "x86_64")
				g.Expect(os.MkdirAll(rpmDir, 0o755)).To(Succeed())
				g.Expect(os.WriteFile(filepath.Join(rpmDir, "a.rpm"), []byte("x"), 0o644)).To(Succeed())
				g.Expect(os.WriteFile(doneFlag, nil, 0o644)).To(Succeed())
			})

			Expect(dm.buildDriverDTK(attemptCtx, kernelVersion, inventory)).To(Succeed())
			Expect(doneFlag).To(BeAnExistingFile())
			Expect(failFlag).NotTo(BeAnExistingFile())
		})

		It("stops after the sidecar fails the retried build", func() {
			expectPreparations(2)

			reportFailureThen(func(g Gomega) {
				g.Expect(os.WriteFile(failFlag, []byte(failReason), 0o644)).To(Succeed())
			})

			err := dm.buildAndWaitDTK(attemptCtx, sharedDir, startFlag, doneFlag, kernelVersion)
			Expect(err).To(MatchError(ContainSubstring("failed waiting for DTK build")))
			Expect(errors.Is(err, errDTKCompileFailed)).To(BeTrue())
			Expect(err).To(MatchError(ContainSubstring(failReason)))
		})

		It("does not prepare sources again when compilation times out", func() {
			expectPreparations(1)

			err := dm.buildAndWaitDTK(attemptCtx, sharedDir, startFlag, doneFlag, kernelVersion)
			Expect(err).To(MatchError(ContainSubstring("timeout")))
			Expect(err).To(MatchError(ContainSubstring("awaiting DTK compilation")))
		})

		It("waits for a compile that is already running in this boot", func() {
			Expect(os.MkdirAll(sharedDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(startFlag, []byte("test-boot-id"), 0o644)).To(Succeed())
			Expect(os.WriteFile(doneFlag, nil, 0o644)).To(Succeed())

			Expect(dm.buildAndWaitDTK(attemptCtx, sharedDir, startFlag, doneFlag, kernelVersion)).To(Succeed())
			body, err := os.ReadFile(startFlag)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(body)).To(Equal("test-boot-id"))
		})

		It("prepares sources when the start flag is from a previous boot", func() {
			Expect(os.MkdirAll(sharedDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(startFlag, []byte("previous-boot"), 0o644)).To(Succeed())
			Expect(os.WriteFile(doneFlag, nil, 0o644)).To(Succeed())
			expectPreparations(1)

			Expect(dm.buildAndWaitDTK(attemptCtx, sharedDir, startFlag, doneFlag, kernelVersion)).To(Succeed())
			body, err := os.ReadFile(startFlag)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(body)).To(Equal("test-boot-id"))
		})

		It("prepares sources once when the resumed build has already failed", func() {
			Expect(os.MkdirAll(sharedDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(startFlag, []byte("test-boot-id"), 0o644)).To(Succeed())
			Expect(os.WriteFile(failFlag, []byte(failReason), 0o644)).To(Succeed())
			expectPreparations(1)

			go func() {
				defer GinkgoRecover()
				g := NewWithT(GinkgoT())
				g.Eventually(failFlag).WithTimeout(4 * time.Second).WithPolling(2 * time.Millisecond).ShouldNot(BeAnExistingFile())
				g.Expect(os.WriteFile(doneFlag, nil, 0o644)).To(Succeed())
			}()

			Expect(dm.buildAndWaitDTK(attemptCtx, sharedDir, startFlag, doneFlag, kernelVersion)).To(Succeed())
			Expect(doneFlag).To(BeAnExistingFile())
		})
	})
})

var _ = Describe("discoverDKMSModuleIn", func() {
	const dkmsConf = `PACKAGE_NAME="mlnx-ofa_kernel"
PACKAGE_VERSION="2604.0.43-1"
`

	var (
		dm      *driverMgr
		ctx     context.Context
		srcBase string
	)

	BeforeEach(func() {
		ctx = context.Background()
		srcBase = GinkgoT().TempDir()
		dm = &driverMgr{os: fixedBootIDOS{wrappers.NewOS()}}
	})

	It("finds dkms.conf directly under mlnx-ofa_kernel-* directory", func() {
		dir := filepath.Join(srcBase, "mlnx-ofa_kernel-2604.0.43-1")
		Expect(os.MkdirAll(dir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "dkms.conf"), []byte(dkmsConf), 0644)).To(Succeed())

		name, version, err := dm.discoverDKMSModuleIn(ctx, srcBase)
		Expect(err).NotTo(HaveOccurred())
		Expect(name).To(Equal("mlnx-ofa_kernel"))
		Expect(version).To(Equal("2604.0.43-1"))
	})

	It("finds dkms.conf via a symlink to source directory (OFED 26.04 layout)", func() {
		// Simulate: /usr/src/ofa_kernel-2604.0.43-1/source/dkms.conf
		//           /usr/src/mlnx-ofa_kernel-2604.0.43-1 -> ofa_kernel-2604.0.43-1/source
		realDir := filepath.Join(srcBase, "ofa_kernel-2604.0.43-1", "source")
		Expect(os.MkdirAll(realDir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(realDir, "dkms.conf"), []byte(dkmsConf), 0644)).To(Succeed())
		Expect(os.Symlink(realDir, filepath.Join(srcBase, "mlnx-ofa_kernel-2604.0.43-1"))).To(Succeed())

		name, version, err := dm.discoverDKMSModuleIn(ctx, srcBase)
		Expect(err).NotTo(HaveOccurred())
		Expect(name).To(Equal("mlnx-ofa_kernel"))
		Expect(version).To(Equal("2604.0.43-1"))
	})

	It("finds dkms.conf nested under source/ subdirectory", func() {
		// Simulate: /usr/src/ofa_kernel-2604.0.43-1/source/dkms.conf (no symlink)
		sourceDir := filepath.Join(srcBase, "ofa_kernel-2604.0.43-1", "source")
		Expect(os.MkdirAll(sourceDir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(sourceDir, "dkms.conf"), []byte(dkmsConf), 0644)).To(Succeed())

		name, version, err := dm.discoverDKMSModuleIn(ctx, srcBase)
		Expect(err).NotTo(HaveOccurred())
		Expect(name).To(Equal("mlnx-ofa_kernel"))
		Expect(version).To(Equal("2604.0.43-1"))
	})

	It("prefers mlnx-ofa_kernel-* over other directories", func() {
		// Place a generic module first
		genericDir := filepath.Join(srcBase, "some-other-module-1.0")
		Expect(os.MkdirAll(genericDir, 0755)).To(Succeed())
		genericConf := `PACKAGE_NAME="some-other-module"
PACKAGE_VERSION="1.0"
`
		Expect(os.WriteFile(filepath.Join(genericDir, "dkms.conf"), []byte(genericConf), 0644)).To(Succeed())

		// Place mlnx-ofa_kernel-* after
		mlnxDir := filepath.Join(srcBase, "mlnx-ofa_kernel-2604.0.43-1")
		Expect(os.MkdirAll(mlnxDir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(mlnxDir, "dkms.conf"), []byte(dkmsConf), 0644)).To(Succeed())

		name, version, err := dm.discoverDKMSModuleIn(ctx, srcBase)
		Expect(err).NotTo(HaveOccurred())
		Expect(name).To(Equal("mlnx-ofa_kernel"))
		Expect(version).To(Equal("2604.0.43-1"))
	})

	It("returns error when no dkms.conf found anywhere", func() {
		Expect(os.MkdirAll(filepath.Join(srcBase, "some-dir"), 0755)).To(Succeed())

		_, _, err := dm.discoverDKMSModuleIn(ctx, srcBase)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no DKMS module found"))
	})
})

var _ = Describe("Unload", func() {
	const (
		kernelVersion = "5.4.0-42-generic"
		moduleName    = "mlnx-ofa_kernel"
		moduleVersion = "5.9.0.0.1.1.0"
	)

	var (
		dm       *driverMgr
		cmdMock  *cmdMockPkg.Interface
		hostMock *hostMockPkg.Interface
		osMock   *wrappersMockPkg.OSWrapper
		ctx      context.Context
		cfg      config.Config
	)

	BeforeEach(func() {
		cmdMock = cmdMockPkg.NewInterface(GinkgoT())
		hostMock = hostMockPkg.NewInterface(GinkgoT())
		osMock = wrappersMockPkg.NewOSWrapper(GinkgoT())
		ctx = context.Background()
		cfg = config.Config{}
	})

	// helper that sets up the standard discoverDKMSModule mocks via osMock
	setupDiscoverDKMS := func() {
		mockEntry := mockDirEntry{name: "mlnx-ofa_kernel-5.9-" + moduleVersion, isDir: true}
		osMock.EXPECT().ReadDir("/usr/src/").Return([]os.DirEntry{mockEntry}, nil)
		osMock.EXPECT().Stat("/usr/src/mlnx-ofa_kernel-5.9-"+moduleVersion+"/dkms.conf").Return(nil, nil)
		osMock.EXPECT().ReadFile("/usr/src/mlnx-ofa_kernel-5.9-"+moduleVersion+"/dkms.conf").
			Return([]byte("PACKAGE_NAME=\""+moduleName+"\"\nPACKAGE_VERSION=\""+moduleVersion+"\"\n"), nil)
	}

	// helper that sets up printLoadedDriverVersion mocks
	setupPrintLoadedDriverVersion := func() {
		hostMock.EXPECT().LsMod(ctx).Return(map[string]host.LoadedModule{
			"mlx5_core": {Name: "mlx5_core", RefCount: 1, UsedBy: []string{}},
		}, nil)
		cmdMock.EXPECT().RunCommand(ctx, "ls", "/sys/class/net/").Return("", "", nil)
	}

	Context("when newDriverLoaded is false", func() {
		It("returns (false, nil) without any side-effects", func() {
			dm = &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: osMock}
			dm.newDriverLoaded = false

			result, err := dm.Unload(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})
	})

	Context("when newDriverLoaded is true but mlnxofedctl is absent", func() {
		It("returns (false, nil) without running mlnxofedctl", func() {
			dm = &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: osMock}
			dm.newDriverLoaded = true

			osMock.EXPECT().Stat("/usr/sbin/mlnxofedctl").Return(nil, errors.New("not found"))

			result, err := dm.Unload(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})
	})

	Context("when newDriverLoaded is true and mlnxofedctl is present", func() {
		BeforeEach(func() {
			osMock.EXPECT().Stat("/usr/sbin/mlnxofedctl").Return(nil, nil)
		})

		It("skips dkmsRemove and runs mlnxofedctl when UseDKMS is false", func() {
			cfg.UseDKMS = false
			dm = &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: osMock}
			dm.newDriverLoaded = true

			cmdMock.EXPECT().RunCommand(ctx, "env",
				"MLX5_LOAD=yes", "UMAD_LOAD=yes", "UVERBS_LOAD=yes", "IPOIB_LOAD=yes",
				"RDMA_CM_LOAD=yes", "RDMA_UCM_LOAD=yes",
				"/usr/sbin/mlnxofedctl", "--alt-mods", "force-restart").
				Return("", "", nil)
			setupPrintLoadedDriverVersion()

			result, err := dm.Unload(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
		})

		It("runs dkmsRemove then mlnxofedctl when UseDKMS is true", func() {
			cfg.UseDKMS = true
			dm = &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: osMock}
			dm.newDriverLoaded = true

			hostMock.EXPECT().GetKernelVersion(ctx).Return(kernelVersion, nil)
			setupDiscoverDKMS()
			cmdMock.EXPECT().RunCommand(ctx, "dkms", "remove",
				"-m", moduleName, "-v", moduleVersion, "-k", kernelVersion).
				Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "depmod", kernelVersion).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "env",
				"MLX5_LOAD=yes", "UMAD_LOAD=yes", "UVERBS_LOAD=yes", "IPOIB_LOAD=yes",
				"RDMA_CM_LOAD=yes", "RDMA_UCM_LOAD=yes",
				"/usr/sbin/mlnxofedctl", "--alt-mods", "force-restart").
				Return("", "", nil)
			setupPrintLoadedDriverVersion()

			result, err := dm.Unload(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
		})

		It("continues (non-fatal) when dkms remove returns non-zero", func() {
			cfg.UseDKMS = true
			dm = &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: osMock}
			dm.newDriverLoaded = true

			hostMock.EXPECT().GetKernelVersion(ctx).Return(kernelVersion, nil)
			setupDiscoverDKMS()
			cmdMock.EXPECT().RunCommand(ctx, "dkms", "remove",
				"-m", moduleName, "-v", moduleVersion, "-k", kernelVersion).
				Return("", "module not found", errors.New("exit status 6"))
			cmdMock.EXPECT().RunCommand(ctx, "depmod", kernelVersion).Return("", "", nil)
			cmdMock.EXPECT().RunCommand(ctx, "env",
				"MLX5_LOAD=yes", "UMAD_LOAD=yes", "UVERBS_LOAD=yes", "IPOIB_LOAD=yes",
				"RDMA_CM_LOAD=yes", "RDMA_UCM_LOAD=yes",
				"/usr/sbin/mlnxofedctl", "--alt-mods", "force-restart").
				Return("", "", nil)
			setupPrintLoadedDriverVersion()

			result, err := dm.Unload(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
		})

		It("skips dkms deregistration (non-fatal) when DKMS module discovery fails", func() {
			cfg.UseDKMS = true
			dm = &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: osMock}
			dm.newDriverLoaded = true

			hostMock.EXPECT().GetKernelVersion(ctx).Return(kernelVersion, nil)
			// discoverDKMSModule finds nothing under /usr/src/
			osMock.EXPECT().ReadDir("/usr/src/").Return([]os.DirEntry{}, nil)

			// No dkms remove or depmod — but mlnxofedctl still runs
			cmdMock.EXPECT().RunCommand(ctx, "env",
				"MLX5_LOAD=yes", "UMAD_LOAD=yes", "UVERBS_LOAD=yes", "IPOIB_LOAD=yes",
				"RDMA_CM_LOAD=yes", "RDMA_UCM_LOAD=yes",
				"/usr/sbin/mlnxofedctl", "--alt-mods", "force-restart").
				Return("", "", nil)
			setupPrintLoadedDriverVersion()

			result, err := dm.Unload(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
		})

		It("returns error when GetKernelVersion fails during DKMS teardown", func() {
			cfg.UseDKMS = true
			dm = &driverMgr{cfg: cfg, cmd: cmdMock, host: hostMock, os: osMock}
			dm.newDriverLoaded = true

			hostMock.EXPECT().GetKernelVersion(ctx).Return("", errors.New("uname failed"))

			result, err := dm.Unload(ctx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get kernel version for DKMS teardown"))
			Expect(result).To(BeFalse())
		})
	})
})
