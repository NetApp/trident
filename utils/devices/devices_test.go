// Copyright 2026 NetApp, Inc. All Rights Reserved.

package devices

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/spf13/afero/mem"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	mockexec "github.com/netapp/trident/mocks/mock_utils/mock_exec"
	tridentError "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/exec"
	"github.com/netapp/trident/utils/models"
)

func TestRemoveMultipathDeviceMapping(t *testing.T) {
	mockCommand := mockexec.NewMockCommand(gomock.NewController(t))

	tests := []struct {
		name        string
		devicePath  string
		mockReturn  []byte
		mockError   error
		expectError bool
	}{
		{
			name:        "Happy Path",
			devicePath:  "/dev/mock-0",
			mockReturn:  []byte("mock output"),
			mockError:   nil,
			expectError: false,
		},
		{
			name:        "Blank Device Path",
			devicePath:  "",
			mockReturn:  nil,
			mockError:   nil,
			expectError: false,
		},
		{
			name:        "Device does not exist",
			devicePath:  "/dev/mapper/doesNotExist",
			mockReturn:  []byte("'/dev/mapper/doesNotExist' is not a valid argument"),
			mockError:   errors.New("error"),
			expectError: false,
		},
		{
			name:        "Negative case",
			devicePath:  "/dev/mock-0",
			mockReturn:  nil,
			mockError:   errors.New("error"),
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.devicePath != "" {
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, false, "-f", tt.devicePath).
					Return(tt.mockReturn, tt.mockError)
			}

			deviceClient := NewDetailed(mockCommand, afero.NewMemMapFs(), NewDiskSizeGetter())
			err := deviceClient.RemoveMultipathDeviceMapping(context.TODO(), tt.devicePath)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

type aferoWrapper struct {
	openFileError    error
	openFileResponse afero.File
	openResponse     afero.File
	openError        error
	afero.Fs
}

type aferoFileWrapper struct {
	WriteStringError error
	WriteStringCount int
	afero.File
}

func (a *aferoWrapper) OpenFile(_ string, _ int, _ os.FileMode) (afero.File, error) {
	return a.openFileResponse, a.openFileError
}

func (a *aferoWrapper) Open(_ string) (afero.File, error) {
	return a.openResponse, a.openError
}

func (a *aferoFileWrapper) WriteString(_ string) (ret int, err error) {
	return a.WriteStringCount, a.WriteStringError
}

func TestClient_scanTargetLUN(t *testing.T) {
	type parameters struct {
		assertError        assert.ErrorAssertionFunc
		getFileSystemUtils func() afero.Fs
	}

	const lunID = 0
	const host1 = 1
	const host2 = 2
	const lunIDStr = "0"
	const host1Str = "1"
	const host2Str = "2"

	tests := map[string]parameters{
		"scan files not present": {
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError: assert.Error,
		},
		"error writing to scan files": {
			getFileSystemUtils: func() afero.Fs {
				memFs := afero.NewMemMapFs()
				_, err := memFs.Create(fmt.Sprintf("/sys/class/scsi_host/host%d/scan", host1))
				assert.NoError(t, err)
				_, err = memFs.Create(fmt.Sprintf("/sys/class/scsi_host/host%d/scan", host2))
				assert.NoError(t, err)

				f := &aferoFileWrapper{
					WriteStringError: errors.New("some error"),
					File:             mem.NewFileHandle(&mem.FileData{}),
				}

				fs := &aferoWrapper{
					openFileResponse: f,
					openResponse:     f,
					Fs:               memFs,
				}

				return fs
			},
			assertError: assert.Error,
		},
		"failed to write to scan files": {
			getFileSystemUtils: func() afero.Fs {
				memFs := afero.NewMemMapFs()
				_, err := memFs.Create(fmt.Sprintf("/sys/class/scsi_host/host%d/scan", host1))
				assert.NoError(t, err)
				_, err = memFs.Create(fmt.Sprintf("/sys/class/scsi_host/host%d/scan", host2))
				assert.NoError(t, err)

				f := &aferoFileWrapper{
					WriteStringCount: 0,
					File:             mem.NewFileHandle(&mem.FileData{}),
				}

				fs := &aferoWrapper{
					openFileResponse: f,
					openResponse:     f,
					Fs:               memFs,
				}

				return fs
			},
			assertError: assert.Error,
		},
		"happy path": {
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_, err := fs.Create(fmt.Sprintf("/sys/class/scsi_host/host%d/scan", host1))
				assert.NoError(t, err)
				_, err = fs.Create(fmt.Sprintf("/sys/class/scsi_host/host%d/scan", host2))
				assert.NoError(t, err)
				return fs
			},
			assertError: assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			client := NewDetailed(nil, afero.Afero{Fs: params.getFileSystemUtils()}, NewDiskSizeGetter())

			deviceAddresses := make([]models.ScsiDeviceAddress, 0)
			deviceAddresses = append(deviceAddresses, models.ScsiDeviceAddress{Host: host1Str, LUN: lunIDStr})
			deviceAddresses = append(deviceAddresses, models.ScsiDeviceAddress{Host: host2Str, LUN: lunIDStr})
			err := client.ScanTargetLUN(context.TODO(), deviceAddresses)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func vpdpg80SerialBytes(serial string) []byte {
	return append([]byte{0, 128, 0, 20}, []byte(serial)...)
}

func TestClient_getLunSerial(t *testing.T) {
	type parameters struct {
		getFileSystemUtils func() afero.Fs
		expectedResponse   string
		assertError        assert.ErrorAssertionFunc
	}

	const devicePath = "/dev/sda"
	const vpdpg80Serial = "SYA5GZFJ8G1M905GVH7H"

	tests := map[string]parameters{
		"error reading serial file": {
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				return fs
			},
			expectedResponse: "",
			assertError:      assert.Error,
		},
		"invalid serial in file len < 4 bytes": {
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create(devicePath + "/vpd_pg80")
				assert.NoError(t, err)
				_, err = f.Write([]byte("123"))
				assert.NoError(t, err)
				return fs
			},
			expectedResponse: "",
			assertError:      assert.Error,
		},
		"invalid serial bytes[1] != 0x80": {
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create(devicePath + "/vpd_pg80")
				assert.NoError(t, err)
				_, err = f.Write([]byte{0x81, 0x00, 0x00, 0x00, 0x00})
				assert.NoError(t, err)
				return fs
			},
			expectedResponse: "",
			assertError:      assert.Error,
		},
		"invalid serial bad length": {
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create(devicePath + "/vpd_pg80")
				assert.NoError(t, err)
				_, err = f.Write([]byte{0x81, 0x80, 0x01, 0x01, 0x02})
				assert.NoError(t, err)
				return fs
			},
			expectedResponse: "",
			assertError:      assert.Error,
		},
		"happy path": {
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create(devicePath + "/vpd_pg80")
				assert.NoError(t, err)
				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)
				return fs
			},
			expectedResponse: vpdpg80Serial,
			assertError:      assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			client := NewDetailed(nil, afero.Afero{Fs: params.getFileSystemUtils()}, NewDiskSizeGetter())
			response, err := client.GetLunSerial(context.TODO(), devicePath)
			if params.assertError != nil {
				params.assertError(t, err)
			}
			assert.Equal(t, params.expectedResponse, response)
		})
	}
}

func TestClient_EnsureDeviceReadable(t *testing.T) {
	devicePath := "/dev/mock-0"
	tests := map[string]struct {
		getMockCmd  func() exec.Command
		expectError bool
	}{
		"Happy Path": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				outBytes := 4096
				out := make([]byte, outBytes)
				for i := range outBytes {
					out[i] = 0
				}
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "dd", 5*time.Second, false, "if="+devicePath,
					"bs=4096", "count=1", "status=none").Return(out, nil)
				return mockCommand
			},
			expectError: false,
		},
		"Fail to read device": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "dd", 5*time.Second, false, "if="+devicePath,
					"bs=4096", "count=1", "status=none").Return([]byte(""), errors.New("error"))
				return mockCommand
			},
			expectError: true,
		},
		"NoDataRead": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "dd", 5*time.Second, false, "if="+devicePath,
					"bs=4096", "count=1", "status=none").Return([]byte(""), nil)
				return mockCommand
			},
			expectError: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(params.getMockCmd(), afero.NewMemMapFs(), NewDiskSizeGetter())
			err := deviceClient.EnsureDeviceReadable(context.TODO(), devicePath)
			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCanFlushMultipathDevice(t *testing.T) {
	devicePath := "/dev/mock-0"
	tests := map[string]struct {
		getMockCmd  func() exec.Command
		expectError bool
	}{
		"Happy Path": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 5*time.Second, true,
					"-C", devicePath).Return([]byte(""), nil)
				return mockCommand
			},
			expectError: false,
		},
		"Device Not Ready For Flush": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 5*time.Second, true,
					"-C", devicePath).Return([]byte(""), errors.New("error"))
				return mockCommand
			},
			expectError: true,
		},
		"Device Unavailable": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 5*time.Second, true,
					"-C", devicePath).Return([]byte("no usable paths found"), errors.New("error"))
				return mockCommand
			},
			expectError: true,
		},
		"Flush timeout exceeded": {
			getMockCmd: func() exec.Command {
				volumeFlushExceptions[devicePath] = time.Now().Add(-1 * time.Hour)
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 5*time.Second, true,
					"-C", devicePath).Return([]byte("no usable paths found"), errors.New("error"))
				return mockCommand
			},
			expectError: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(params.getMockCmd(), afero.NewMemMapFs(), NewDiskSizeGetter())
			err := deviceClient.canFlushMultipathDevice(context.TODO(), devicePath)
			delete(volumeFlushExceptions, devicePath)
			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestFindDevicesForMultipathDevice(t *testing.T) {
	dm := "dm-0"
	device := "sda"
	tests := map[string]struct {
		getFs  func() afero.Fs
		expect []string
	}{
		"Happy Path": {
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				fs.Create(fmt.Sprintf("/sys/block/%s/slaves/%s", dm, device))
				return fs
			},
			expect: []string{device},
		},
		"Device Not Found": {
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				return fs
			},
			expect: []string{},
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(nil, params.getFs(), nil)
			s := deviceClient.FindDevicesForMultipathDevice(context.TODO(), dm)
			assert.Equal(t, params.expect, s)
		})
	}
}

func TestVerifyMultipathDevice(t *testing.T) {
	const matchingSerial = "yocwB?Wl7x2l"
	matchingSerialVPD := []byte{0, 128, 0, 12, 121, 111, 99, 119, 66, 63, 87, 108, 55, 120, 50, 108}
	matchingSerialUUID := "mpath-3600a0980796f6377423f576c3778326c"

	tests := map[string]struct {
		getFs           func() afero.Fs
		publishInfo     *models.VolumePublishInfo
		deviceInfo      *models.ScsiDeviceInfo
		allPublishInfos []models.VolumePublishInfo
		expectGhost     bool
		expectError     bool
		expectNotFound  bool
	}{
		"CompareWithPublishedDevicePath Happy Path": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "/dev/dm-0",
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/sda", 0o755)
				return fs
			},
			expectError: false,
		},
		"CompareWithPublishedDevicePath Matching Names, Ghost Device": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "/dev/dm-0",
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				return fs
			},
			expectGhost: true,
			expectError: false,
		},
		"CompareWithPublishedDevicePath Incorrect Multipath": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "/dev/dm-0",
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-1",
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/sda", 0o755)
				return fs
			},
			expectError: false,
		},
		"CompareWithPublishedDevicePath Incorrect Multipath, Ghost Device": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "/dev/dm-0",
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-1",
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				return fs
			},
			expectGhost: true,
			expectError: false,
		},
		"CompareWithPublishedDevicePath Missing Slaves Dir": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "/dev/dm-0",
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
			},
			getFs: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			expectError:    true,
			expectNotFound: true,
		},
		"CompareWithPublishedSerialNumber Happy Path": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: matchingSerial,
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				afero.WriteFile(fs, "/dev/sda/vpd_pg80", matchingSerialVPD, 0o755)
				return fs
			},
			expectError: false,
		},
		"CompareWithPublishedSerialNumber Serial Mismatch Rediscovery Succeeds": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: matchingSerial,
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// Discovered path has a different serial than published.
				afero.WriteFile(fs, "/dev/sda/vpd_pg80", append([]byte{0, 128, 0, 12}, []byte("otherSerial1")...), 0o755)
				afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte(matchingSerialUUID), 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/sda", 0o755)
				return fs
			},
			expectError: false,
		},
		"CompareWithPublishedSerialNumber Serial Mismatch Rediscovery Ghost": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: matchingSerial,
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				afero.WriteFile(fs, "/dev/sda/vpd_pg80", append([]byte{0, 128, 0, 12}, []byte("otherSerial1")...), 0o755)
				afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte(matchingSerialUUID), 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				return fs
			},
			expectGhost: true,
			expectError: false,
		},
		"CompareWithPublishedSerialNumber Missing Multipath Device": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: matchingSerial,
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// Serial mismatch forces rediscovery; published serial has no matching DM.
				afero.WriteFile(fs, "/dev/sda/vpd_pg80", append([]byte{0, 128, 0, 12}, []byte("otherSerial1")...), 0o755)
				_ = fs.MkdirAll("/sys/block", 0o755)
				return fs
			},
			expectError: false,
		},
		"CompareWithPublishedSerialNumber Unreadable UUID": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: matchingSerial,
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// Serial mismatch forces rediscovery. The UUID file exists, but opening it fails,
				// so the LUN must not be treated as absent.
				afero.WriteFile(fs, "/dev/sda/vpd_pg80", append([]byte{0, 128, 0, 12}, []byte("otherSerial1")...), 0o755)
				afero.WriteFile(fs, "/sys/block/dm-0/dm/uuid", []byte("mpath-unreadable"), 0o644)
				return uuidReadFailFs{Fs: fs, failPath: "/sys/block/dm-0/dm/uuid"}
			},
			expectError: true,
		},
		"CompareWithPublishedSerialNumber Fail Getting LUN Serial": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: matchingSerial,
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// LUN serial is not defined; rediscovery also finds nothing.
				_ = fs.MkdirAll("/sys/block", 0o755)
				return fs
			},
			expectError: false,
		},
		"CompareWithAllPublishInfos Happy Path": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: "",
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			allPublishInfos: []models.VolumePublishInfo{
				{
					VolumeAccessInfo: models.VolumeAccessInfo{
						IscsiAccessInfo: models.IscsiAccessInfo{
							IscsiLunNumber: 1,
						},
					},
				},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				afero.WriteFile(fs, "/dev/sda/vpd_pg80", []byte{
					0, 128, 0, 12, 121, 111, 99, 119, 66, 63, 87, 108,
					55, 120, 50, 108,
				}, 0o755)
				afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a0980796f6377423f576c3778326c"), 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/", 0o755)
				return fs
			},
			expectError: false,
		},
		"CompareWithAllPublishInfos Missing All Publish Info": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: "",
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			allPublishInfos: []models.VolumePublishInfo{},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				afero.WriteFile(fs, "/dev/sda/vpd_pg80", []byte{
					0, 128, 0, 12, 121, 111, 99, 119, 66, 63, 87, 108,
					55, 120, 50, 108,
				}, 0o755)
				afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a0980796f6377423f576c3778326c"), 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/", 0o755)
				return fs
			},
			expectError: true,
		},
		"CompareWithAllPublishInfos Duplicate LUNs": {
			publishInfo: &models.VolumePublishInfo{
				DevicePath: "",
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunSerial: "",
						IscsiLunNumber: 2,
					},
				},
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "/dev/dm-0",
				DevicePaths:     []string{"/dev/sda"},
			},
			allPublishInfos: []models.VolumePublishInfo{
				{
					VolumeAccessInfo: models.VolumeAccessInfo{
						IscsiAccessInfo: models.IscsiAccessInfo{
							IscsiLunNumber: 2,
						},
					},
				},
				{
					VolumeAccessInfo: models.VolumeAccessInfo{
						IscsiAccessInfo: models.IscsiAccessInfo{
							IscsiLunNumber: 2,
						},
					},
				},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				afero.WriteFile(fs, "/dev/sda/vpd_pg80", []byte{
					0, 128, 0, 12, 121, 111, 99, 119, 66, 63, 87, 108,
					55, 120, 50, 108,
				}, 0o755)
				afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a0980796f6377423f576c3778326c"), 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/", 0o755)
				return fs
			},
			expectError: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(nil, params.getFs(), nil)
			isGhost, err := deviceClient.VerifyMultipathDevice(context.TODO(), params.publishInfo,
				params.allPublishInfos,
				params.deviceInfo)
			if params.expectError {
				assert.Error(t, err)
				if params.expectNotFound {
					assert.True(t, tridentError.IsNotFoundError(err), "expected NotFoundError, got: %v", err)
				} else {
					assert.False(t, tridentError.IsNotFoundError(err), "expected a non-NotFound error, got: %v", err)
				}
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, params.expectGhost, isGhost)
		})
	}
}

// uuidReadFailFs is a filesystem whose Stat succeeds for failPath but whose Open fails.
// GetMultipathDeviceUUID then returns a read error rather than "not found".
type uuidReadFailFs struct {
	afero.Fs
	failPath string
}

func (f uuidReadFailFs) Open(name string) (afero.File, error) {
	if name == f.failPath {
		return nil, fmt.Errorf("read %s: input/output error", name)
	}
	return f.Fs.Open(name)
}

func vpdPage80(serial string) []byte {
	page := make([]byte, 4+len(serial))
	page[1] = 0x80
	binary.BigEndian.PutUint16(page[2:4], uint16(len(serial)))
	copy(page[4:], serial)
	return page
}

func writeMultipathFixture(fs afero.Fs, dm, serial string, slaves ...string) {
	uuid := "mpath-" + hex.EncodeToString([]byte(serial))
	_ = afero.WriteFile(fs, "/sys/block/"+dm+"/dm/uuid", []byte(uuid), 0o644)
	for _, slave := range slaves {
		_ = fs.MkdirAll("/sys/block/"+dm+"/slaves/"+slave, 0o755)
		_ = afero.WriteFile(fs, "/sys/block/"+slave+"/device/vpd_pg80", vpdPage80(serial), 0o644)
	}
}

// TestVerifyMultipathDevice_SerialBeforeDelete covers force-detach of a stale tracking file whose
// LUN number or dm minor has been reused by a live volume. The live volume's paths must not be selected.
func TestVerifyMultipathDevice_SerialBeforeDelete(t *testing.T) {
	const (
		ownSerial     = "own-lun-serial"
		foreignSerial = "other-lun-serial"
	)

	tests := map[string]struct {
		lunNumber  int32
		recorded   string
		discovered string
		fixture    func(afero.Fs)
		wantDevice string
		wantSlaves []string
		wantGhost  bool
		wantError  bool
	}{
		"recorded dm reused by another LUN": {
			lunNumber:  5,
			recorded:   "/dev/dm-23",
			discovered: "dm-27",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-23", foreignSerial, "sds", "sdt")
				writeMultipathFixture(fs, "dm-27", foreignSerial, "sdu", "sdv")
			},
		},
		"LUN number reused and discovered dm is another volume": {
			lunNumber:  1,
			recorded:   "/dev/dm-21",
			discovered: "dm-19",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-21", foreignSerial, "sds")
				writeMultipathFixture(fs, "dm-19", foreignSerial, "sdt")
			},
		},
		"LUN number and dm minor both reused": {
			lunNumber:  23,
			recorded:   "/dev/dm-11",
			discovered: "dm-11",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-11", foreignSerial, "sdl")
			},
		},
		"own LUN absent and recorded dm is gone": {
			lunNumber:  23,
			recorded:   "/dev/dm-11",
			discovered: "dm-30",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-30", foreignSerial, "sdl")
			},
		},
		"LUN 0 omitted from the tracking file": {
			lunNumber:  0,
			recorded:   "/dev/dm-5",
			discovered: "dm-0",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-5", foreignSerial, "sda")
				writeMultipathFixture(fs, "dm-0", foreignSerial, "sdb")
			},
		},
		"recorded dm still belongs to this LUN": {
			lunNumber:  5,
			recorded:   "/dev/dm-30",
			discovered: "dm-11",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-30", ownSerial, "sda", "sdb")
				writeMultipathFixture(fs, "dm-11", foreignSerial, "sdl")
			},
			wantDevice: "dm-30",
			wantSlaves: []string{"sda", "sdb"},
		},
		"discovered dm belongs to this LUN when the recorded dm does not": {
			lunNumber:  5,
			recorded:   "/dev/dm-23",
			discovered: "dm-27",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-23", foreignSerial, "sds", "sdt")
				writeMultipathFixture(fs, "dm-27", ownSerial, "sdl")
			},
			wantDevice: "dm-27",
			wantSlaves: []string{"sdl"},
		},
		"own LUN present and dm path unchanged": {
			lunNumber:  7,
			recorded:   "/dev/dm-22",
			discovered: "dm-22",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-22", ownSerial, "sdc")
			},
			wantDevice: "dm-22",
			wantSlaves: []string{"sdc"},
		},
		"dm uuid matches but each SCSI path belongs to another LUN": {
			lunNumber:  5,
			recorded:   "/dev/dm-23",
			discovered: "dm-23",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-23", ownSerial)
				_ = fs.MkdirAll("/sys/block/dm-23/slaves/sds", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/sds/device/vpd_pg80", vpdPage80(foreignSerial), 0o644)
			},
		},
		"unreadable SCSI serial is still removed with its own dm": {
			lunNumber:  5,
			recorded:   "/dev/dm-23",
			discovered: "dm-23",
			fixture: func(fs afero.Fs) {
				writeMultipathFixture(fs, "dm-23", ownSerial)
				_ = fs.MkdirAll("/sys/block/dm-23/slaves/sds", 0o755)
			},
			wantDevice: "dm-23",
			wantSlaves: []string{"sds"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			tc.fixture(fs)
			deviceClient := NewDetailed(nil, fs, nil)
			deviceInfo := &models.ScsiDeviceInfo{
				MultipathDevice: tc.discovered,
				Devices:         []string{"sds", "sdt"},
			}
			publishInfo := &models.VolumePublishInfo{
				DevicePath: tc.recorded,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiLunNumber: tc.lunNumber,
						IscsiLunSerial: ownSerial,
					},
				},
			}

			isGhost, err := deviceClient.VerifyMultipathDevice(context.Background(), publishInfo, nil, deviceInfo)
			if tc.wantError {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.wantGhost, isGhost)
			assert.Equal(t, tc.wantDevice, deviceInfo.MultipathDevice)
			assert.ElementsMatch(t, tc.wantSlaves, deviceInfo.Devices)
		})
	}
}

// TestMultipathDeviceMatchesSerial covers the dm UUID check that decides whether a recorded or discovered
// multipath device may be removed for this LUN.
func TestMultipathDeviceMatchesSerial(t *testing.T) {
	const (
		ownSerial     = "own-lun-serial"
		foreignSerial = "other-lun-serial"
	)

	tests := map[string]struct {
		device string
		serial string
		getFs  func() afero.Fs
		want   bool
	}{
		"empty serial cannot be checked": {
			device: "/dev/dm-1",
			serial: "",
			getFs:  afero.NewMemMapFs,
			want:   true,
		},
		"path is not a dm device": {
			device: "/dev/sda",
			serial: ownSerial,
			getFs:  afero.NewMemMapFs,
			want:   false,
		},
		"dm device no longer exists": {
			device: "/dev/dm-1",
			serial: ownSerial,
			getFs:  afero.NewMemMapFs,
			want:   false,
		},
		"uuid contains the LUN serial": {
			device: "/dev/dm-1",
			serial: ownSerial,
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				writeMultipathFixture(fs, "dm-1", ownSerial)
				return fs
			},
			want: true,
		},
		"uuid belongs to another LUN": {
			device: "/dev/dm-1",
			serial: ownSerial,
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				writeMultipathFixture(fs, "dm-1", foreignSerial)
				return fs
			},
			want: false,
		},
		"uuid is not an mpath uuid": {
			device: "/dev/dm-1",
			serial: ownSerial,
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid",
					[]byte("part1-"+hex.EncodeToString([]byte(ownSerial))), 0o644)
				return fs
			},
			want: false,
		},
		"uuid read error is treated as a match": {
			device: "/dev/dm-1",
			serial: ownSerial,
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				writeMultipathFixture(fs, "dm-1", ownSerial)
				return uuidReadFailFs{Fs: fs, failPath: "/sys/block/dm-1/dm/uuid"}
			},
			want: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(nil, tc.getFs(), nil)
			assert.Equal(t, tc.want, deviceClient.multipathDeviceMatchesSerial(context.Background(), tc.device, tc.serial))
		})
	}
}

func TestGetMultipathDeviceUUID(t *testing.T) {
	t.Run("returns trimmed UUID when present", func(t *testing.T) {
		fs := afero.NewMemMapFs()
		_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a0980\n"), 0o644)

		client := NewDetailed(nil, fs, nil)
		uuid, err := client.GetMultipathDeviceUUID("/dev/dm-1")
		assert.NoError(t, err)
		assert.Equal(t, "mpath-3600a0980", uuid)
	})

	t.Run("returns NotFoundError when UUID file does not exist", func(t *testing.T) {
		client := NewDetailed(nil, afero.NewMemMapFs(), nil)
		_, err := client.GetMultipathDeviceUUID("/dev/dm-1")
		assert.Error(t, err)
		assert.True(t, tridentError.IsNotFoundError(err))
	})

	t.Run("preserves non-ENOENT error instead of collapsing to NotFoundError", func(t *testing.T) {
		fs := uuidReadFailFs{Fs: afero.NewMemMapFs(), failPath: "/sys/block/dm-1/dm/uuid"}
		client := NewDetailed(nil, fs, nil)
		_, err := client.GetMultipathDeviceUUID("/dev/dm-1")
		assert.Error(t, err)
		assert.False(t, tridentError.IsNotFoundError(err))
	})
}

// TestVerifyMultipathDevice_MissingSerialMapSkipsRemoval covers a tracking file with no devicePath whose
// LUN serial is no longer present on the node. The disks found by LUN number belong to another volume and
// must not be removed, and the missing map is not an error so the caller can delete the tracking file.
func TestVerifyMultipathDevice_MissingSerialMapSkipsRemoval(t *testing.T) {
	const (
		ownSerial     = "818f0+/L8rMP"
		foreignSerial = "other-lun-serial"
	)

	fs := afero.NewMemMapFs()
	writeMultipathFixture(fs, "dm-27", foreignSerial, "sds", "sdt")
	_ = afero.WriteFile(fs, "/sys/class/scsi_device/2:0:0:5/device/vpd_pg80", vpdPage80(foreignSerial), 0o644)

	deviceClient := NewDetailed(nil, fs, nil)
	deviceInfo := &models.ScsiDeviceInfo{
		MultipathDevice: "dm-27",
		Devices:         []string{"sds", "sdt"},
		DevicePaths:     []string{"/sys/class/scsi_device/2:0:0:5/device"},
	}
	publishInfo := &models.VolumePublishInfo{
		VolumeAccessInfo: models.VolumeAccessInfo{
			IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiLunNumber: 5,
				IscsiLunSerial: ownSerial,
			},
		},
	}

	isGhost, err := deviceClient.VerifyMultipathDevice(context.Background(), publishInfo, nil, deviceInfo)
	assert.NoError(t, err)
	assert.False(t, isGhost)
	assert.Empty(t, deviceInfo.MultipathDevice)
	assert.Empty(t, deviceInfo.Devices)
}

func TestRemoveDevice(t *testing.T) {
	tests := map[string]struct {
		getFs       func() afero.Fs
		deviceInfo  *models.ScsiDeviceInfo
		expectError bool
	}{
		"Happy Path": {
			deviceInfo: &models.ScsiDeviceInfo{
				Devices: []string{"sda"},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				fs.Create("/sys/block/sda/device/delete")
				return fs
			},
			expectError: false,
		},
		"Error Opening File": {
			deviceInfo: &models.ScsiDeviceInfo{
				Devices: []string{"sda"},
			},
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				return fs
			},
			expectError: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(nil, params.getFs(), NewDiskSizeGetter())
			err := deviceClient.RemoveDevice(context.TODO(), params.deviceInfo.Devices, false)
			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestGetLUKSDeviceForMultipathDevice(t *testing.T) {
	tests := map[string]struct {
		multipathDevice string
		getFs           func() afero.Fs
		expectError     bool
		expectNotFound  bool
		expectResult    string
	}{
		"Happy Path": {
			multipathDevice: "/dev/dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				fs.Create("/sys/block/dm-0/holders/dm-1")
				afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("CRYPT-LUKS2-b600e061186e46ac8b05590f389da249-luks-trident_pvc_4b7874ba_58d7_4d93_8d36_09a09b837f81"), 0o755)
				return fs
			},
			expectResult: "/dev/mapper/luks-trident_pvc_4b7874ba_58d7_4d93_8d36_09a09b837f81",
		},
		"No Holders Found": {
			multipathDevice: "/dev/dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/holders/", 0o755)
				return fs
			},
			expectError:    true,
			expectNotFound: true,
		},
		"Multiple Holders Found": {
			multipathDevice: "/dev/dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				fs.Create("/sys/block/dm-0/holders/dm-1")
				fs.Create("/sys/block/dm-0/holders/dm-2")
				return fs
			},
			expectError:    true,
			expectNotFound: false,
		},
		"Not LUKS Device": {
			multipathDevice: "/dev/dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				fs.Create("/sys/block/dm-0/holders/dm-1")
				afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("not-a-luks-uuid"), 0o755)
				return fs
			},
			expectError:    true,
			expectNotFound: false,
		},
		"Error Reading UUID": {
			multipathDevice: "/dev/dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				fs.Create("/sys/block/dm-0/holders/dm-1")
				return fs
			},
			expectError:    true,
			expectNotFound: false,
		},
		"device gone from sysfs returns NotFoundError": {
			multipathDevice: "/dev/dm-0",
			getFs: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			expectError:    true,
			expectNotFound: true,
		},
		"legacy LUKS mapper path returns NotFoundError": {
			multipathDevice: "/dev/mapper/luks-trident_pvc_4b7874ba_58d7_4d93_8d36_09a09b837f81",
			getFs: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			expectError:    true,
			expectNotFound: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(nil, params.getFs(), NewDiskSizeGetter())
			result, err := deviceClient.GetLUKSDeviceForMultipathDevice(params.multipathDevice)
			if params.expectError {
				assert.Error(t, err)
				if params.expectNotFound {
					assert.True(t, tridentError.IsNotFoundError(err),
						"expected NotFoundError, got: %v", err)
				} else {
					assert.False(t, tridentError.IsNotFoundError(err),
						"expected non-NotFoundError, got: %v", err)
				}
			} else {
				assert.NoError(t, err)
				assert.Equal(t, params.expectResult, result)
			}
		})
	}
}

func TestFindMultipathDeviceForDevice(t *testing.T) {
	device := "sda"
	tests := map[string]struct {
		getFs  func() afero.Fs
		expect string
	}{
		"Happy Path": {
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				fs.Create(fmt.Sprintf("/sys/block/%s/holders/dm-1", device))
				afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("CRYPT-LUKS2-b600e061186e46ac8b05590f389da249-luks-trident_pvc_4b7874ba_58d7_4d93_8d36_09a09b837f81"), 0o755)
				return fs
			},
			expect: "dm-1",
		},
		"Not Found": {
			getFs: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			expect: "",
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(nil, params.getFs(), NewDiskSizeGetter())
			foundDevice := deviceClient.FindMultipathDeviceForDevice(context.TODO(), device)
			assert.Equal(t, params.expect, foundDevice)
		})
	}
}

func TestWaitForDevicesRemoval(t *testing.T) {
	errMsg := "timed out waiting for devices to be removed"
	tests := map[string]struct {
		name             string
		devicePathPrefix string
		deviceNames      []string
		getOsFs          func() (afero.Fs, error)
		maxWaitTime      time.Duration
		expectedError    error
	}{
		"Devices removed successfully": {
			devicePathPrefix: "/dev",
			deviceNames:      []string{"sda", "sdb"},
			getOsFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			maxWaitTime:   1 * time.Second,
			expectedError: nil,
		},
		"Timeout waiting for devices to be removed": {
			devicePathPrefix: "/dev",
			deviceNames:      []string{"sda", "sdb"},
			getOsFs: func() (afero.Fs, error) {
				osFs := afero.NewMemMapFs()
				_, err := osFs.Create("/dev/sda")
				if err != nil {
					return nil, err
				}
				_, err = osFs.Create("/dev/sdb")
				if err != nil {
					return nil, err
				}
				return osFs, nil
			},
			maxWaitTime:   1 * time.Second,
			expectedError: tridentError.TimeoutError(errMsg),
		},
		"Timeout waiting for last device to be removed": {
			devicePathPrefix: "/dev",
			deviceNames:      []string{"sda", "sdb"},
			getOsFs: func() (afero.Fs, error) {
				osFs := afero.NewMemMapFs()
				_, err := osFs.Create("/dev/sdb")
				if err != nil {
					return nil, err
				}
				return osFs, nil
			},
			maxWaitTime:   1 * time.Second,
			expectedError: tridentError.TimeoutError(errMsg),
		},
		"Timeout waiting for first device to be removed": {
			devicePathPrefix: "/dev",
			deviceNames:      []string{"sda", "sdb"},
			getOsFs: func() (afero.Fs, error) {
				osFs := afero.NewMemMapFs()
				_, err := osFs.Create("/dev/sda")
				if err != nil {
					return nil, err
				}
				return osFs, nil
			},
			maxWaitTime:   1 * time.Second,
			expectedError: tridentError.TimeoutError(errMsg),
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			fs, err := params.getOsFs()
			assert.NoError(t, err)
			devices := NewDetailed(nil, fs, nil)
			err = devices.WaitForDevicesRemoval(context.Background(), params.devicePathPrefix, params.deviceNames,
				params.maxWaitTime)
			if params.expectedError != nil {
				assert.EqualError(t, err, params.expectedError.Error())
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestRemoveMultipathDeviceMappingWithRetries(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFs := afero.NewMemMapFs()
	devicePath := "/dev/mock-0"

	tests := map[string]struct {
		retries     uint64
		sleep       time.Duration
		getCommand  func() exec.Command
		expectError bool
	}{
		"Successful removal on first attempt": {
			retries: 3,
			sleep:   10 * time.Millisecond,
			getCommand: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, false, "-f", "/dev/mock-0").Return([]byte{}, nil).Times(1)
				return mockCommand
			},
			expectError: false,
		},
		"Successful removal after retries": {
			retries: 2,
			sleep:   10 * time.Millisecond,
			getCommand: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, false, "-f",
					"/dev/mock-0").Return([]byte{}, errors.New("error"))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, false, "-f", "/dev/mock-0").Return([]byte{}, nil).Times(1)
				return mockCommand
			},
			expectError: false,
		},
		"Failed removal after all retries": {
			retries: 2,
			sleep:   10 * time.Millisecond,
			getCommand: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, false, "-f",
					"/dev/mock-0").Return([]byte{}, errors.New("error")).Times(3)
				return mockCommand
			},
			expectError: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCommand := params.getCommand()
			client := NewDetailed(mockCommand, mockFs, nil)
			err := client.RemoveMultipathDeviceMappingWithRetries(context.TODO(), devicePath, params.retries,
				params.sleep)
			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestRemoveOrphanedMultipathDevice(t *testing.T) {
	ctx := context.Background()

	tests := map[string]struct {
		multipathDevice   string
		expectedLUNSerial string
		setupFs           func(fs afero.Fs)
		mockCmd           func(cmd *mockexec.MockCommand)
		expectError       bool
		errorContains     string
		expectNotFound    bool
	}{
		"success: ghost device removed (no serial)": {
			multipathDevice: "dm-1",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a098038314461\n"), 0o644)
			},
			mockCmd: func(cmd *mockexec.MockCommand) {
				cmd.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "dmsetup", deviceOperationsTimeout, true, "remove", "/dev/dm-1",
				).Return([]byte(""), nil)
			},
			expectError: false,
		},
		"success: ghost device removed (serial matches UUID)": {
			multipathDevice:   "dm-1",
			expectedLUNSerial: "81DaN?Qa0gRQ",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				// UUID contains hex of "81DaN?Qa0gRQ" = 383144614e3f516130675251
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid",
					[]byte("mpath-3600a0980383144614e3f516130675251\n"), 0o644)
			},
			mockCmd: func(cmd *mockexec.MockCommand) {
				cmd.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "dmsetup", deviceOperationsTimeout, true, "remove", "/dev/dm-1",
				).Return([]byte(""), nil)
			},
			expectError: false,
		},
		"error: serial does not match UUID": {
			multipathDevice:   "dm-1",
			expectedLUNSerial: "WRONG_SERIAL",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a098038314461\n"), 0o644)
			},
			mockCmd:       func(cmd *mockexec.MockCommand) {},
			expectError:   true,
			errorContains: "expected serial hex",
		},
		"success: empty serial skips serial check": {
			multipathDevice:   "dm-1",
			expectedLUNSerial: "",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a098038314461\n"), 0o644)
			},
			mockCmd: func(cmd *mockexec.MockCommand) {
				cmd.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "dmsetup", deviceOperationsTimeout, true, "remove", "/dev/dm-1",
				).Return([]byte(""), nil)
			},
			expectError: false,
		},
		"error: device already gone (sysfs missing)": {
			multipathDevice: "dm-99",
			setupFs:         func(fs afero.Fs) {},
			mockCmd:         func(cmd *mockexec.MockCommand) {},
			expectError:     true,
			expectNotFound:  true,
		},
		"success: device already gone (dmsetup says so)": {
			multipathDevice: "dm-1",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a098038314461\n"), 0o644)
			},
			mockCmd: func(cmd *mockexec.MockCommand) {
				cmd.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "dmsetup", deviceOperationsTimeout, true, "remove", "/dev/dm-1",
				).Return([]byte("Device does not exist."), fmt.Errorf("exit status 1"))
			},
			expectError: false,
		},
		"error: UUID file missing rejected by mpath prefix check": {
			multipathDevice: "dm-1",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
			},
			mockCmd:       func(cmd *mockexec.MockCommand) {},
			expectError:   true,
			errorContains: "no 'mpath-' prefix",
		},
		"error: UUID read failure propagated": {
			multipathDevice: "dm-1",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte(""), 0o644)
			},
			mockCmd:       func(cmd *mockexec.MockCommand) {},
			expectError:   true,
			errorContains: "no 'mpath-' prefix",
		},
		"error: non-dm device rejected": {
			multipathDevice: "sda",
			setupFs:         func(fs afero.Fs) {},
			mockCmd:         func(cmd *mockexec.MockCommand) {},
			expectError:     true,
			errorContains:   "non-dm device",
		},
		"error: device still has slaves": {
			multipathDevice: "dm-1",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/sdb", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a098038314461\n"), 0o644)
			},
			mockCmd:       func(cmd *mockexec.MockCommand) {},
			expectError:   true,
			errorContains: "still has",
		},
		"error: UUID not mpath prefix": {
			multipathDevice: "dm-1",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("CRYPT-LUKS2-abc123\n"), 0o644)
			},
			mockCmd:       func(cmd *mockexec.MockCommand) {},
			expectError:   true,
			errorContains: "no 'mpath-' prefix",
		},
		"error: dmsetup remove fails (EBUSY)": {
			multipathDevice: "dm-1",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-3600a098038314461\n"), 0o644)
			},
			mockCmd: func(cmd *mockexec.MockCommand) {
				cmd.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "dmsetup", deviceOperationsTimeout, true, "remove", "/dev/dm-1",
				).Return([]byte("device-mapper: remove ioctl on dm-1 failed: Device or resource busy"),
					fmt.Errorf("exit status 1"))
			},
			expectError:   true,
			errorContains: "dmsetup remove",
		},
		"success: /dev/ prefix stripped correctly": {
			multipathDevice: "/dev/dm-5",
			setupFs: func(fs afero.Fs) {
				_ = fs.MkdirAll("/sys/block/dm-5/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-5/dm/uuid", []byte("mpath-360000\n"), 0o644)
			},
			mockCmd: func(cmd *mockexec.MockCommand) {
				cmd.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "dmsetup", deviceOperationsTimeout, true, "remove", "/dev/dm-5",
				).Return([]byte(""), nil)
			},
			expectError: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockCmd := mockexec.NewMockCommand(ctrl)
			fs := afero.NewMemMapFs()
			tt.setupFs(fs)
			tt.mockCmd(mockCmd)

			client := NewDetailed(mockCmd, fs, NewDiskSizeGetter())
			err := client.RemoveGhostMultipathDevice(ctx, tt.multipathDevice, tt.expectedLUNSerial)
			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
				if tt.expectNotFound {
					assert.True(t, tridentError.IsNotFoundError(err), "expected NotFoundError, got: %v", err)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestClearFormatting(t *testing.T) {
	devicePath := "/dev/mock-0"
	tests := map[string]struct {
		getMockCmd  func() exec.Command
		expectError bool
	}{
		"Formatting cleared successfully": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "wipefs", 10*time.Second, false, "-a", devicePath).
					Return([]byte{}, nil).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "dd", 5*time.Second, false, "if=/dev/zero", "of="+devicePath, "bs=4096", "count=512", "status=none").
					Return([]byte{}, nil).Times(1)
				return mockCommand
			},
			expectError: false,
		},
		"Error clearing filesystem signature": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "wipefs", 10*time.Second, false, "-a", devicePath).
					Return(nil, errors.New("wipefs error")).Times(1)
				return mockCommand
			},
			expectError: true,
		},
		"Error zeroing device header": {
			getMockCmd: func() exec.Command {
				mockCommand := mockexec.NewMockCommand(gomock.NewController(t))
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "wipefs", 10*time.Second, false, "-a", devicePath).
					Return([]byte{}, nil).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "dd", 5*time.Second, false, "if=/dev/zero", "of="+devicePath, "bs=4096", "count=512", "status=none").
					Return(nil, errors.New("dd error")).Times(1)
				return mockCommand
			},
			expectError: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(params.getMockCmd(), afero.NewMemMapFs(), NewDiskSizeGetter())
			err := deviceClient.ClearFormatting(context.Background(), devicePath)
			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestGetLUKSDevicePathForDevicePath(t *testing.T) {
	tests := map[string]struct {
		devicePath   string
		getFs        func() afero.Fs
		expectResult string
		assertError  assert.ErrorAssertionFunc
	}{
		"Happy Path - Direct slave": {
			devicePath: "/dev/nvme0n1",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// Create LUKS dm-0 device with nvme0n1 as slave
				_ = fs.MkdirAll("/sys/block/dm-0/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/uuid", []byte("CRYPT-LUKS2-abc123-luks-device\n"), 0o644)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/name", []byte("luks-abc123\n"), 0o644)
				// Create symlink for slave (represented as directory in test)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/nvme0n1", 0o755)
				return fs
			},
			expectResult: "/dev/mapper/luks-abc123",
			assertError:  assert.NoError,
		},
		"Happy Path - Nested dm devices": {
			devicePath: "/dev/sda",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// Create LUKS dm-2 that has dm-1 as slave
				_ = fs.MkdirAll("/sys/block/dm-2/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-2/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-2/dm/uuid", []byte("CRYPT-LUKS2-nested-luks\n"), 0o644)
				_ = afero.WriteFile(fs, "/sys/block/dm-2/dm/name", []byte("luks-nested\n"), 0o644)
				_ = fs.MkdirAll("/sys/block/dm-2/slaves/dm-1", 0o755)

				// Create intermediate dm-1 that has sda as slave
				_ = fs.MkdirAll("/sys/block/dm-1/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("mpath-abc123\n"), 0o644)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/sda", 0o755)

				return fs
			},
			expectResult: "/dev/mapper/luks-nested",
			assertError:  assert.NoError,
		},
		"Device path without /dev prefix": {
			devicePath: "nvme0n1",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/uuid", []byte("CRYPT-LUKS2-test\n"), 0o644)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/name", []byte("luks-test\n"), 0o644)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/nvme0n1", 0o755)
				return fs
			},
			expectResult: "/dev/mapper/luks-test",
			assertError:  assert.NoError,
		},
		"No LUKS device found": {
			devicePath: "/dev/sdb",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// Create non-LUKS dm device
				_ = fs.MkdirAll("/sys/block/dm-0/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/uuid", []byte("mpath-123\n"), 0o644)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/sdb", 0o755)
				return fs
			},
			expectResult: "",
			assertError:  assert.Error,
		},
		"Multiple LUKS devices - returns first match": {
			devicePath: "/dev/nvme0n1",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// First LUKS device
				_ = fs.MkdirAll("/sys/block/dm-0/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/uuid", []byte("CRYPT-LUKS2-first\n"), 0o644)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/name", []byte("luks-first\n"), 0o644)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/nvme0n1", 0o755)

				// Second LUKS device with same slave (shouldn't happen in practice)
				_ = fs.MkdirAll("/sys/block/dm-1/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("CRYPT-LUKS2-second\n"), 0o644)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/name", []byte("luks-second\n"), 0o644)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/nvme0n1", 0o755)

				return fs
			},
			expectResult: "/dev/mapper/luks-first",
			assertError:  assert.NoError,
		},
		"Error reading dm directories": {
			devicePath: "/dev/sda",
			getFs: func() afero.Fs {
				// Return empty filesystem to simulate glob error
				return afero.NewReadOnlyFs(afero.NewMemMapFs())
			},
			expectResult: "",
			assertError:  assert.Error, // Glob returns empty list on error
		},
		"UUID file missing - skip device": {
			devicePath: "/dev/sda",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				// No UUID file
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/sda", 0o755)
				return fs
			},
			expectResult: "",
			assertError:  assert.Error,
		},
		"Name file missing - continue to next device": {
			devicePath: "/dev/sda",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// First device with missing name file
				_ = fs.MkdirAll("/sys/block/dm-0/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/uuid", []byte("CRYPT-LUKS2-noname\n"), 0o644)
				// No name file
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/sda", 0o755)

				// Second device with everything correct
				_ = fs.MkdirAll("/sys/block/dm-1/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/uuid", []byte("CRYPT-LUKS2-withname\n"), 0o644)
				_ = afero.WriteFile(fs, "/sys/block/dm-1/dm/name", []byte("luks-good\n"), 0o644)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/sda", 0o755)

				return fs
			},
			expectResult: "/dev/mapper/luks-good",
			assertError:  assert.NoError,
		},
		"Broken symlink scenario": {
			devicePath: "/dev/nvme0n1",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// LUKS device with broken symlink (simulated as directory entry)
				_ = fs.MkdirAll("/sys/block/dm-0/dm", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/uuid", []byte("CRYPT-LUKS2-broken\n"), 0o644)
				_ = afero.WriteFile(fs, "/sys/block/dm-0/dm/name", []byte("luks-broken\n"), 0o644)
				// This represents a broken symlink - the entry exists but points nowhere
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/nvme0n1", 0o755)
				return fs
			},
			expectResult: "/dev/mapper/luks-broken",
			assertError:  assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(nil, params.getFs(), nil)
			result, err := deviceClient.GetLUKSDevicePathForDevicePath(context.TODO(), params.devicePath)
			params.assertError(t, err)
			assert.Equal(t, params.expectResult, result)
		})
	}
}

func TestDeviceIsSlaveOf(t *testing.T) {
	tests := map[string]struct {
		deviceName   string
		dmDevice     string
		getFs        func() afero.Fs
		expectResult bool
	}{
		"Direct slave": {
			deviceName: "sda",
			dmDevice:   "dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/sda", 0o755)
				return fs
			},
			expectResult: true,
		},
		"Not a slave": {
			deviceName: "sdb",
			dmDevice:   "dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/sda", 0o755)
				return fs
			},
			expectResult: false,
		},
		"Nested slave - one level": {
			deviceName: "sda",
			dmDevice:   "dm-1",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// dm-1 has dm-0 as slave
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/dm-0", 0o755)
				// dm-0 has sda as slave
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/sda", 0o755)
				return fs
			},
			expectResult: true,
		},
		"Nested slave - multiple levels": {
			deviceName: "nvme0n1",
			dmDevice:   "dm-3",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// dm-3 -> dm-2 -> dm-1 -> nvme0n1
				_ = fs.MkdirAll("/sys/block/dm-3/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-3/slaves/dm-2", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-2/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-2/slaves/dm-1", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/nvme0n1", 0o755)
				return fs
			},
			expectResult: true,
		},
		"Cycle detection": {
			deviceName: "sda",
			dmDevice:   "dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// Create a cycle: dm-0 -> dm-1 -> dm-0
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-0/slaves/dm-1", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/dm-0", 0o755)
				return fs
			},
			expectResult: false,
		},
		"No slaves directory": {
			deviceName: "sda",
			dmDevice:   "dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// No slaves directory created
				return fs
			},
			expectResult: false,
		},
		"Empty slaves directory": {
			deviceName: "sda",
			dmDevice:   "dm-0",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/block/dm-0/slaves", 0o755)
				// No slave entries
				return fs
			},
			expectResult: false,
		},
		"Mixed devices and dm slaves": {
			deviceName: "sdc",
			dmDevice:   "dm-2",
			getFs: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// dm-2 has both regular devices and dm devices as slaves
				_ = fs.MkdirAll("/sys/block/dm-2/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-2/slaves/sda", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-2/slaves/sdb", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-2/slaves/dm-1", 0o755)
				// dm-1 has sdc as slave
				_ = fs.MkdirAll("/sys/block/dm-1/slaves", 0o755)
				_ = fs.MkdirAll("/sys/block/dm-1/slaves/sdc", 0o755)
				return fs
			},
			expectResult: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			deviceClient := NewDetailed(nil, params.getFs(), nil)
			result := deviceClient.deviceIsSlaveOf(context.TODO(), params.deviceName, params.dmDevice, nil)
			assert.Equal(t, params.expectResult, result)
		})
	}
}
