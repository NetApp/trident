// Copyright 2026 NetApp, Inc. All Rights Reserved.

//go:generate mockgen -destination=../../mocks/mock_utils/mock_devices/mock_devices_client.go github.com/netapp/trident/utils/devices Devices
//go:generate mockgen -destination=../../mocks/mock_utils/mock_devices/mock_size_getter_client.go github.com/netapp/trident/utils/devices SizeGetter

package devices

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/spf13/afero"

	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/durations"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/exec"
	"github.com/netapp/trident/utils/models"
)

const (
	DevPrefix               = "/dev/"
	DevMapperRoot           = "/dev/mapper/"
	deviceOperationsTimeout = 5 * time.Second
)

var (
	// Non-persistent map to maintain flush delays/errors if any, for device path(s).
	volumeFlushExceptions = make(map[string]time.Time)
	maxFlushWaitDuration  = 6 * time.Minute

	duringScanTargetLunAfterFileOpen = fiji.Register("duringISCSIScanTargetLunAfterFileOpen", "iscsi")
	beforeFlushMultipathDevice       = fiji.Register("beforeFlushMultipathDevice", "devices")
	beforeRemoveFile                 = fiji.Register("beforeRemoveFile", "iscsi")

	LuksCloseDurations = durations.TimeDuration{}
)

type Devices interface {
	FlushDevice(ctx context.Context, deviceInfo *models.ScsiDeviceInfo, force bool) error
	FlushOneDevice(ctx context.Context, devicePath string) error
	EnsureDeviceReadable(ctx context.Context, device string) error
	IsDeviceUnformatted(ctx context.Context, device string) (bool, error)
	ListAllDevices(ctx context.Context)
	WaitForDevice(ctx context.Context, device string) error
	GetDeviceFSType(ctx context.Context, device string) (string, error)
	FindMultipathDeviceForDevice(ctx context.Context, device string) string
	FindDevicesForMultipathDevice(ctx context.Context, device string) []string
	VerifyMultipathDeviceSize(ctx context.Context, multipathDevice, device string) (int64, bool, error)
	GetDiskSize(ctx context.Context, devicePath string) (int64, error)
	MultipathFlushDevice(ctx context.Context, deviceInfo *models.ScsiDeviceInfo) error
	GetUnhealthyDevices(ctx context.Context, deviceInfo *models.ScsiDeviceInfo) ([]string, error)
	RemoveDevice(ctx context.Context, devices []string, ignoreErrors bool) error
	VerifyMultipathDevice(
		ctx context.Context, publishInfo *models.VolumePublishInfo,
		allPublishInfos []models.VolumePublishInfo, deviceInfo *models.ScsiDeviceInfo,
	) (bool, error)
	GetLunSerial(ctx context.Context, path string) (string, error)
	GetMultipathDeviceUUID(multipathDevicePath string) (string, error)
	GetLUKSDeviceForMultipathDevice(multipathDevice string) (string, error)
	GetLUKSDevicePathForDevicePath(ctx context.Context, devicePath string) (string, error)
	ScanTargetLUN(ctx context.Context, deviceAddresses []models.ScsiDeviceAddress) error
	CloseLUKSDevice(ctx context.Context, devicePath string) error
	EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx context.Context, luksDevicePath string) error
	EnsureLUKSDeviceClosed(ctx context.Context, devicePath string) error
	RemoveMultipathDeviceMapping(ctx context.Context, devicePath string) error
	WaitForDevicesRemoval(
		ctx context.Context, devicePathPrefix string, deviceNames []string,
		maxWaitTime time.Duration,
	) error
	RemoveMultipathDeviceMappingWithRetries(
		ctx context.Context, devicePath string, retries uint64,
		sleep time.Duration,
	) error
	ClearFormatting(ctx context.Context, devicePath string) error
	GetMultipathDeviceBySerial(ctx context.Context, hexSerial string) (string, error)
	RemoveGhostMultipathDevice(ctx context.Context, multipathDevice, expectedLUNSerial string) error
	AddMultipathPath(ctx context.Context, blockDevice string) error
	FailMultipathPath(ctx context.Context, blockDevice string) error
	// ExpandMultipathDevice expands a multipath device by resizing all dm-slaves then
	// resizing the multipath device-mapper and waiting for all devices sizes to converge.
	ExpandMultipathDevice(ctx context.Context, getter models.SCSIDeviceInfoGetter, targetSizeBytes int64, removeBrokenPaths bool) error
}

type SizeGetter interface {
	GetDiskSize(ctx context.Context, devicePath string) (int64, error)
}

type DiskSizeGetter struct{}

func NewDiskSizeGetter() *DiskSizeGetter {
	return &DiskSizeGetter{}
}

type Client struct {
	chrootPathPrefix string
	command          exec.Command
	osFs             afero.Afero
	SizeGetter
}

func New() *Client {
	return NewDetailed(exec.NewCommand(), afero.NewOsFs(), NewDiskSizeGetter())
}

func NewDetailed(command exec.Command, osFs afero.Fs, diskSizeGetter SizeGetter) *Client {
	chrootPathPrefix := ""
	if os.Getenv("DOCKER_PLUGIN_MODE") != "" {
		chrootPathPrefix = "/host"
	}
	return &Client{
		chrootPathPrefix: chrootPathPrefix,
		command:          command,
		osFs:             afero.Afero{Fs: osFs},
		SizeGetter:       diskSizeGetter,
	}
}

// EnsureDeviceReadable reads first 4 KiBs of the device to ensures it is readable
func (c *Client) EnsureDeviceReadable(ctx context.Context, device string) error {
	Logc(ctx).WithField("device", device).Debug(">>>> devices.EnsureDeviceReadable")
	defer Logc(ctx).Debug("<<<< devices.EnsureDeviceReadable")

	args := []string{"if=" + device, "bs=4096", "count=1", "status=none"}
	out, err := c.command.ExecuteWithTimeout(ctx, "dd", deviceOperationsTimeout, false, args...)
	if err != nil {
		Logc(ctx).WithFields(LogFields{"error": err, "device": device}).Error("failed to read the device")
		return err
	}

	// Ensure 4KiB of data read
	if len(out) != 4096 {
		Logc(ctx).WithFields(LogFields{"error": err, "device": device}).Error("read number of bytes not 4KiB")
		return fmt.Errorf("did not read 4KiB bytes from the device %v, instead read %d bytes", device, len(out))
	}

	return nil
}

// IsDeviceUnformatted reads first 2 MiBs of the device to identify if it is unformatted and contains all zeros
func (c *Client) IsDeviceUnformatted(ctx context.Context, device string) (bool, error) {
	Logc(ctx).WithField("device", device).Debug(">>>> devices.IsDeviceUnformatted")
	defer Logc(ctx).Debug("<<<< devices.IsDeviceUnformatted")

	args := []string{"if=" + device, "bs=4096", "count=512", "status=none"}
	out, err := c.command.ExecuteWithTimeout(ctx, "dd", deviceOperationsTimeout, false, args...)
	if err != nil {
		Logc(ctx).WithFields(LogFields{"error": err, "device": device}).Error("failed to read the device")
		return false, err
	}

	// Ensure 2MiB of data read
	if len(out) != 2097152 {
		Logc(ctx).WithFields(LogFields{"error": err, "device": device}).Error("read number of bytes not 2MiB")
		return false, fmt.Errorf("did not read 2MiB bytes from the device %v, instead read %d bytes; unable to "+
			"ensure if the device is actually unformatted", device, len(out))
	}

	Logc(ctx).WithField("device", device).Debug("Verified correct number of bytes read.")

	// Ensure all zeros
	if outWithoutZeros := bytes.Trim(out, "\x00"); len(outWithoutZeros) != 0 {
		Logc(ctx).WithFields(LogFields{"error": err, "device": device}).Error("device contains non-zero values")
		return false, nil
	}

	Logc(ctx).WithFields(LogFields{"device": device}).Info("Device is unformatted.")

	return true, nil
}

// WaitForDevicesRemoval waits for devices to be removed from the system.
func (c *Client) WaitForDevicesRemoval(
	ctx context.Context, devicePathPrefix string, deviceNames []string,
	maxWaitTime time.Duration,
) error {
	startTime := time.Now()
	for time.Since(startTime) < maxWaitTime {
		anyExist := false
		for _, device := range deviceNames {
			path := filepath.Join(devicePathPrefix, device)
			if _, err := c.osFs.Stat(path); !os.IsNotExist(err) {
				anyExist = true
				break
			}
		}
		if !anyExist {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}

	Logc(ctx).WithField("devices", deviceNames).Debug("Timed out waiting for devices to be removed.")
	return errors.TimeoutError("timed out waiting for devices to be removed")
}

// canFlushMultipathDevice determines whether device can be flushed.
//  1. Check the health of path by executing 'multipath -C <devicePath>'
//  2. If no error, return nil.
//  3. Else, error or 'no usable paths found'
//     Check for maxFlushWaitDuration expired, if expired return TimeoutError.
//     else, return FlushError.
func (c *Client) canFlushMultipathDevice(ctx context.Context, devicePath string) error {
	Logc(ctx).WithField("device", devicePath).Debug(">>>> devices.canFlushMultipathDevice")
	defer Logc(ctx).Debug("<<<< devices.canFlushMultipathDevice")

	out, err := c.command.ExecuteWithTimeout(ctx, "multipath", deviceOperationsTimeout, true, "-C", devicePath)
	if err == nil {
		delete(volumeFlushExceptions, devicePath)
		return nil
	}

	outString := string(out)
	Logc(ctx).WithFields(LogFields{
		"error":  err,
		"device": devicePath,
		"output": outString,
	}).Error("Flush pre-check failed for the device.")

	if !strings.Contains(outString, "no usable paths found") {
		return errors.ISCSIDeviceFlushError("multipath device is not ready for flush")
	}

	// Apply timeout only for the case LUN is made offline or deleted,
	// i.e., "no usable paths found" is returned on health check of the path.
	if volumeFlushExceptions[devicePath].IsZero() {
		volumeFlushExceptions[devicePath] = time.Now()
	} else {
		elapsed := time.Since(volumeFlushExceptions[devicePath])
		if elapsed > maxFlushWaitDuration {
			Logc(ctx).WithFields(
				LogFields{
					"device":  devicePath,
					"elapsed": elapsed,
					"maxWait": maxFlushWaitDuration,
				}).Debug("Volume is not safe to remove, but max flush wait time is expired, skip flush.")
			delete(volumeFlushExceptions, devicePath)
			return errors.TimeoutError(fmt.Sprintf("Max flush wait time expired. Elapsed: %v", elapsed))
		}
	}

	return errors.ISCSIDeviceFlushError("multipath device is unavailable")
}

// MultipathFlushDevice invokes the 'multipath' commands to flush paths for a single device.
func (c *Client) MultipathFlushDevice(ctx context.Context, deviceInfo *models.ScsiDeviceInfo) error {
	Logc(ctx).WithField("device", deviceInfo.MultipathDevice).Debug(">>>> devices.MultipathFlushDevice")
	defer Logc(ctx).Debug("<<<< devices.MultipathFlushDevice")

	if deviceInfo.MultipathDevice == "" {
		return nil
	}

	devicePath := DevPrefix + deviceInfo.MultipathDevice

	deviceErr := c.canFlushMultipathDevice(ctx, devicePath)
	if deviceErr != nil {
		if errors.IsISCSIDeviceFlushError(deviceErr) {
			Logc(ctx).WithFields(
				LogFields{
					"device": devicePath,
				}).WithError(deviceErr).Debug("Flush failed.")
			return deviceErr
		}
		if errors.IsTimeoutError(deviceErr) {
			Logc(ctx).WithFields(LogFields{
				"device": devicePath,
				"lun":    deviceInfo.LUN,
				"host":   deviceInfo.Host,
			}).WithError(deviceErr).Debug("Flush timed out.")
			return deviceErr
		}
	}

	err := c.FlushOneDevice(ctx, devicePath)
	if err != nil {
		// Ideally this should not be the case, otherwise, we may need
		// to add more checks in canFlushMultipathDevice()
		return err
	}

	if err = c.RemoveMultipathDeviceMapping(ctx, devicePath); err != nil {
		Logc(ctx).WithFields(LogFields{
			"device": devicePath,
			"lun":    deviceInfo.LUN,
			"host":   deviceInfo.Host,
		}).WithError(deviceErr).Debug("Error during multipath flush.")
		return err
	}
	return nil
}

// GetUnhealthyDevices checks device states for all known SCSI disks on a host for a single LUN.
// This should check and report if multipath paths are invalid.
func (c *Client) GetUnhealthyDevices(ctx context.Context, deviceInfo *models.ScsiDeviceInfo) ([]string, error) {
	mpathDevice := deviceInfo.MultipathDevice
	Logc(ctx).WithField("multipathDevice", mpathDevice).Debug(">>>> devices.GetUnhealthyDevices")
	defer Logc(ctx).Debug("<<<< devices.GetUnhealthyDevices")

	const deviceStateRunning = "running"

	badDevices := make([]string, 0)
	for _, device := range deviceInfo.Devices {
		// "/sys/block/sdd/device/state"
		path := c.chrootPathPrefix + fmt.Sprintf("/sys/block/%s/device/state", device)
		contents, err := c.osFs.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				Logc(ctx).WithField(
					"devicePath", path,
				).Warn("Device state file does not exist; device may have been removed.")
				continue
			}
			return nil, err
		}
		state := strings.TrimSpace(string(contents))

		// Check for faulty device states. Running is considered healthy / active.
		if state != deviceStateRunning {
			Logc(ctx).WithFields(LogFields{
				"devicePath":      path,
				"deviceState":     state,
				"multipathDevice": mpathDevice,
			}).Warn("Device is not running.")
			badDevices = append(badDevices, path)
		}
	}

	// Some paths being unhealthy don't matter; multipath should attempt to rectify unhealthy paths on its own.
	if len(badDevices) != 0 {
		Logc(ctx).WithFields(LogFields{
			"multipathDevice":  deviceInfo.MultipathDevice,
			"unhealthyDevices": badDevices,
		}).Warn("Some devices for multipath device are not healthy.")
	}

	// If all paths are unhealthy, no I/O can be active.
	if len(badDevices) == len(deviceInfo.Devices) {
		return badDevices, fmt.Errorf("devices [%v] for device '%s' are unhealthy", badDevices, mpathDevice)
	}

	return badDevices, nil
}

// FlushDevice flushes any outstanding I/O to all paths to a device.
func (c *Client) FlushDevice(ctx context.Context, deviceInfo *models.ScsiDeviceInfo, force bool) error {
	Logc(ctx).Debug(">>>> devices.FlushDevice")
	defer Logc(ctx).Debug("<<<< devices.FlushDevice")

	for _, device := range deviceInfo.Devices {
		err := c.FlushOneDevice(ctx, DevPrefix+device)
		if err != nil && !force {
			// Return error only if this is a standalone device, i.e. no multipath device is present for this device.
			// If a multipath device exists, then it should be flushed before flushing the device,
			// hence ignore the error for this device.
			if deviceInfo.MultipathDevice == "" {
				return err
			}
		}
	}

	return nil
}

// FindDevicesForMultipathDevice finds the constituent devices for a devicemapper parent device like /dev/dm-0.
func (c *Client) FindDevicesForMultipathDevice(ctx context.Context, device string) []string {
	Logc(ctx).WithField("device", device).Debug(">>>> devices.findDevicesForMultipathDevice")
	defer Logc(ctx).WithField("device", device).Debug("<<<< devices.findDevicesForMultipathDevice")

	devices := make([]string, 0)

	slavesDir := c.chrootPathPrefix + "/sys/block/" + device + "/slaves"
	if dirs, err := c.osFs.ReadDir(slavesDir); err == nil {
		for _, f := range dirs {
			name := f.Name()
			if strings.HasPrefix(name, "sd") {
				devices = append(devices, name)
			}
		}
	}

	if len(devices) == 0 {
		Logc(ctx).WithField("device", device).Debug("Could not find devices for multipath device.")
	} else {
		Logc(ctx).WithFields(LogFields{
			"device":  device,
			"devices": devices,
		}).Debug("Found devices for multipath device.")
	}

	return devices
}

// compareWithPublishedDevicePath verifies that published path matches the discovered device path.
// This function also checks if the discovered multipath device is a ghost device.
// When the tracking file carries an iSCSI LUN serial, a dm minor or SCSI path is used only if that
// serial matches. LUN numbers and dm minors are reused, so the recorded dm or the devices at the
// recorded LUN number may now belong to a live volume.
func (c *Client) compareWithPublishedDevicePath(
	ctx context.Context, publishInfo *models.VolumePublishInfo, deviceInfo *models.ScsiDeviceInfo,
) (bool, error) {
	isProbablyGhostDevice := false
	discoverMpath := strings.TrimPrefix(deviceInfo.MultipathDevice, DevPrefix)
	publishedMpath := strings.TrimPrefix(publishInfo.DevicePath, DevPrefix)
	lunSerial := publishInfo.IscsiLunSerial

	if discoverMpath != publishedMpath {
		Logc(ctx).WithFields(LogFields{
			"lunID":                     publishInfo.IscsiLunNumber,
			"recordedMultipathDevice":   publishedMpath,
			"discoveredMultipathDevice": discoverMpath,
		}).Debug("Discovered multipath device path differs from recorded device path.")

		switch {
		case c.multipathDeviceMatchesSerial(ctx, publishedMpath, lunSerial):
			// The recorded dm still belongs to this LUN (or the LUN has no serial to check).
			deviceInfo.MultipathDevice = publishedMpath
			deviceInfo.Devices = []string{}
		case c.multipathDeviceMatchesSerial(ctx, discoverMpath, lunSerial):
			Logc(ctx).WithFields(LogFields{
				"lunID":                     publishInfo.IscsiLunNumber,
				"recordedMultipathDevice":   publishedMpath,
				"discoveredMultipathDevice": discoverMpath,
			}).Debug("Recorded multipath device belongs to another LUN; keeping the discovered device.")
			deviceInfo.MultipathDevice = discoverMpath
		default:
			// Neither map is this LUN. Leave both alone; the caller removes only the tracking file.
			Logc(ctx).WithFields(LogFields{
				"lunID":                     publishInfo.IscsiLunNumber,
				"recordedMultipathDevice":   publishedMpath,
				"discoveredMultipathDevice": discoverMpath,
			}).Debug("Neither multipath device belongs to this LUN.")
			deviceInfo.MultipathDevice = ""
			deviceInfo.Devices = []string{}
			return false, nil
		}
	} else if !c.multipathDeviceMatchesSerial(ctx, discoverMpath, lunSerial) {
		// The LUN number and the dm minor were both reused by one live volume, so the paths match
		// and the mismatch above never fires.
		Logc(ctx).WithFields(LogFields{
			"lunID":           publishInfo.IscsiLunNumber,
			"multipathDevice": discoverMpath,
		}).Debug("Multipath device UUID does not contain the LUN serial.")
		deviceInfo.MultipathDevice = ""
		deviceInfo.Devices = []string{}
		return false, nil
	}

	devices, err := c.GetMultipathDeviceDisks(ctx, deviceInfo.MultipathDevice)
	if err != nil {
		return false, fmt.Errorf("failed to verify paths for '%v': %w", deviceInfo.MultipathDevice, err)
	}
	// With no LUN serial there is nothing to verify, so filterDevicesByLUNSerial returns every device and all of
	// them are removed. For iSCSI this path is reached with an empty serial only for SolidFire (which never
	// reports one; other serial-less iSCSI volumes are skipped earlier in PrepareDeviceForRemoval). FCP also
	// calls VerifyMultipathDevice with an empty IscsiLunSerial and preserves its historical behavior here.
	devicesToRemove := c.filterDevicesByLUNSerial(ctx, devices, lunSerial)
	if lunSerial != "" && len(devices) > 0 && len(devicesToRemove) == 0 {
		Logc(ctx).WithFields(LogFields{
			"lunID":           publishInfo.IscsiLunNumber,
			"multipathDevice": deviceInfo.MultipathDevice,
			"devices":         devices,
		}).Debug("All SCSI paths belong to another LUN.")
		deviceInfo.MultipathDevice = ""
		deviceInfo.Devices = []string{}
		return false, nil
	}
	deviceInfo.Devices = devicesToRemove
	isProbablyGhostDevice = len(devicesToRemove) == 0
	if isProbablyGhostDevice {
		Logc(ctx).WithFields(LogFields{
			"lunID":           publishInfo.IscsiLunNumber,
			"multipathDevice": deviceInfo.MultipathDevice,
		}).Warn("Multipath device has no paths; likely a ghost.")
	} else {
		Logc(ctx).WithFields(LogFields{
			"lunID":             publishInfo.IscsiLunNumber,
			"multipathDevice":   deviceInfo.MultipathDevice,
			"underlyingDevices": deviceInfo.Devices,
		}).Debug("Multipath device has active paths.")
	}

	return isProbablyGhostDevice, nil
}

// multipathDeviceMatchesSerial reports whether multipathDevice is the mpath map for lunSerial.
// An empty serial cannot be checked and is treated as a match, preserving the historical
// devicePath comparison. A missing device is not a match. Any other UUID read error is treated
// as a match so a transient sysfs failure does not skip cleanup of the volume's own device.
func (c *Client) multipathDeviceMatchesSerial(ctx context.Context, multipathDevice, lunSerial string) bool {
	if lunSerial == "" {
		return true
	}
	device := strings.TrimPrefix(multipathDevice, DevPrefix)
	if !strings.HasPrefix(device, "dm-") {
		return false
	}

	deviceUUID, err := c.GetMultipathDeviceUUID(device)
	if err != nil {
		if errors.IsNotFoundError(err) {
			Logc(ctx).WithField("multipathDevice", device).Debug("Multipath device UUID not found.")
			return false
		}
		Logc(ctx).WithField("multipathDevice", device).WithError(err).Warn(
			"Could not read multipath device UUID; assuming it belongs to the LUN.")
		return true
	}

	expectedSerialHex := hex.EncodeToString([]byte(lunSerial))
	if strings.HasPrefix(deviceUUID, "mpath-") && strings.Contains(deviceUUID, expectedSerialHex) {
		return true
	}
	Logc(ctx).WithFields(LogFields{
		"multipathDevice": device,
		"deviceUUID":      deviceUUID,
	}).Debug("Multipath device serial does not match the tracking file.")
	return false
}

// filterDevicesByLUNSerial returns the SCSI devices that may belong to this LUN. A device is dropped only
// when its VPD page 80 serial is readable and differs from lunSerial. Devices whose serial cannot be read
// are kept. An empty lunSerial keeps every device.
func (c *Client) filterDevicesByLUNSerial(
	ctx context.Context, deviceNames []string, lunSerial string,
) []string {
	if lunSerial == "" {
		return deviceNames
	}

	matched := make([]string, 0, len(deviceNames))
	for _, name := range deviceNames {
		serial, err := c.GetLunSerial(ctx, c.chrootPathPrefix+"/sys/block/"+name+"/device")
		if err != nil {
			Logc(ctx).WithError(err).WithField("device", name).Debug("SCSI path serial check skipped.")
			matched = append(matched, name)
			continue
		}
		if serial != lunSerial {
			Logc(ctx).WithFields(LogFields{
				"device":       name,
				"lunSerial":    lunSerial,
				"deviceSerial": serial,
			}).Debug("SCSI path serial does not match the LUN serial.")
			continue
		}
		matched = append(matched, name)
	}
	return matched
}

// compareWithPublishedSerialNumber verifies that device serial number matches the discovered LUNs
func (c *Client) compareWithPublishedSerialNumber(
	ctx context.Context, publishInfo *models.VolumePublishInfo, deviceInfo *models.ScsiDeviceInfo,
) (bool, error) {
	isProbablyGhostDevice := false
	lunSerialCheckPassed := false

	for _, path := range deviceInfo.DevicePaths {
		serial, err := c.GetLunSerial(ctx, path)
		if err != nil {
			// LUN either isn't scanned yet, or this kernel
			// doesn't support VPD page 80 in sysfs. Assume
			// correctness and move on
			Logc(ctx).WithError(err).WithFields(LogFields{
				"lun":  publishInfo.IscsiLunNumber,
				"path": path,
			}).Error("LUN serial check skipped.")
			continue
		}

		lunSerialCheckPassed = serial == publishInfo.IscsiLunSerial
		if !lunSerialCheckPassed {
			Logc(ctx).WithFields(LogFields{
				"lun":  publishInfo.IscsiLunNumber,
				"path": path,
			}).Error("LUN serial check failed.")
			break
		}
	}

	// It means the multipath device found was wrong
	if !lunSerialCheckPassed {

		// Clear the devices to protect removal of incorrect devices in case we return early.
		deviceInfo.Devices = []string{}

		// Get Device based on the serial number and at the same time identify if it is a ghost device.
		// Multipath UUID contains LUN serial in hex format
		lunSerialHex := hex.EncodeToString([]byte(publishInfo.IscsiLunSerial))
		multipathDevice, err := c.GetMultipathDeviceBySerial(ctx, lunSerialHex)
		if err != nil {
			// The LUN's own map is already gone. Devices was cleared above, so returning success
			// deletes nothing and lets the caller remove the tracking file. A sysfs read failure
			// is not "not found" and still fails the unstage.
			if errors.IsNotFoundError(err) {
				Logc(ctx).WithFields(LogFields{
					"lunID":     publishInfo.IscsiLunNumber,
					"lunSerial": publishInfo.IscsiLunSerial,
				}).Debug("No multipath device found for LUN serial.")
				deviceInfo.MultipathDevice = ""
				deviceInfo.Devices = []string{}
				return false, nil
			}
			return false, fmt.Errorf("failed to verify multipath device for serial '%v'; %w",
				publishInfo.IscsiLunSerial, err)
		}

		deviceInfo.MultipathDevice = strings.TrimPrefix(multipathDevice, DevPrefix)

		// Get Device based on the multipath value at the same time identify if it is a ghost device.
		devices, err := c.GetMultipathDeviceDisks(ctx, multipathDevice)
		if err != nil {
			return false, fmt.Errorf("failed to verify multipath disks for '%v', "+
				"serial '%v': %w", multipathDevice, publishInfo.IscsiLunSerial, err)
		}

		// Update the devices to the rediscovered ones.
		// If there are no devices, this will be nil/empty (expected).
		deviceInfo.Devices = devices

		isProbablyGhostDevice = len(devices) == 0
		if isProbablyGhostDevice {
			Logc(ctx).WithFields(LogFields{
				"lun":             publishInfo.IscsiLunNumber,
				"multipathDevice": multipathDevice,
			}).Debug("Multipath device may be a ghost device.")
		}
	} else {
		Logc(ctx).WithFields(LogFields{
			"lun":             publishInfo.IscsiLunNumber,
			"multipathDevice": deviceInfo.MultipathDevice,
			"devices":         deviceInfo.Devices,
		}).Debug("Discovered multipath device and devices have valid serial number.")
	}

	return isProbablyGhostDevice, nil
}

// compareWithAllPublishInfos comparing all publications (allPublishInfos) for
// LUN number uniqueness, if more than one publication exists with the same LUN number
// then it indicates a larger problem that user needs to manually fix
func (c *Client) compareWithAllPublishInfos(
	ctx context.Context, publishInfo *models.VolumePublishInfo,
	allPublishInfos []models.VolumePublishInfo, deviceInfo *models.ScsiDeviceInfo,
) error {
	// During unstaging at least 1 publish info should exist else
	// there is some issue on the node.
	if len(allPublishInfos) < 1 {
		Logc(ctx).WithFields(LogFields{
			"lun": publishInfo.IscsiLunNumber,
		}).Debug("Missing all the publish infos; re-requesting.")

		return errors.ISCSISameLunNumberError(fmt.Sprintf(
			"failed to verify multipath device '%v' with LUN number '%v' due to missing publish infos",
			deviceInfo.MultipathDevice, publishInfo.IscsiLunNumber))
	}

	// Identify if multiple publishInfos for a given targetIQN have the same LUN Number
	var count int
	for _, info := range allPublishInfos {
		if publishInfo.IscsiLunNumber == info.IscsiLunNumber && publishInfo.IscsiTargetIQN == info.IscsiTargetIQN {
			count++
		}
	}

	if count > 1 {
		c.ListAllDevices(ctx)

		Logc(ctx).WithFields(LogFields{
			"lun":   publishInfo.IscsiLunNumber,
			"count": count,
		}).Error("Found multiple publish infos with same LUN ID.")

		return fmt.Errorf("found multiple publish infos with same LUN ID '%d'; user need to correct the publish"+
			" information by including the missing 'devicePath' based on `multipath -ll` output",
			publishInfo.IscsiLunNumber)
	}

	Logc(ctx).WithFields(LogFields{
		"lun":   publishInfo.IscsiLunNumber,
		"count": count,
	}).Debug("Found publish info with the same LUN ID.")

	return nil
}

// VerifyMultipathDevice verifies that device being removed is correct based on published device path,
// device serial number (if present) or comparing all publications (allPublishInfos) for
// LUN number uniqueness.
func (c *Client) VerifyMultipathDevice(
	ctx context.Context, publishInfo *models.VolumePublishInfo,
	allPublishInfos []models.VolumePublishInfo, deviceInfo *models.ScsiDeviceInfo,
) (bool, error) {
	// Ensure a correct multipath device is being discovered.
	// Following steps can be performed:
	// 1. If DM device is known, compare it with deviceInfo.MultipathDevice
	//      If no match check if the DM device is a ghost device by checking /sys/block.../slaves and remove it.
	// 2. Else if LUN SerialNumber is available, compare it with deviceInfo.Devices Serial Number
	//      If no match, find a DM device with the matching serial number,
	//      if a ghost device by checking /sys/block.../uuid then remove it.
	// 3. Else if Check all tracking infos to ensure no more than 1 tracking files have the same LUN number.
	//      If multiple are found, then it requires user intervention.

	if publishInfo.DevicePath != "" {
		return c.compareWithPublishedDevicePath(ctx, publishInfo, deviceInfo)
	} else if publishInfo.IscsiLunSerial != "" {
		return c.compareWithPublishedSerialNumber(ctx, publishInfo, deviceInfo)
	}

	return false, c.compareWithAllPublishInfos(ctx, publishInfo, allPublishInfos, deviceInfo)
}

// RemoveMultipathDeviceMapping uses "multipath -f <devicePath>" to flush(remove) unused map.
// Unused maps can happen when Unstage is called on offline/deleted LUN.
func (c *Client) RemoveMultipathDeviceMapping(ctx context.Context, devicePath string) error {
	Logc(ctx).WithField("devicePath", devicePath).Debug(">>>> devices.RemoveMultipathDevicemapping")
	defer Logc(ctx).Debug("<<<< devices.RemoveMultipathDeviceMapping")

	if devicePath == "" {
		return nil
	}
	if err := beforeFlushMultipathDevice.Inject(); err != nil {
		return err
	}
	out, err := c.command.ExecuteWithTimeout(ctx, "multipath", 10*time.Second, false, "-f", devicePath)
	if err != nil {
		pathAlreadyRemoved := strings.Contains(string(out), fmt.Sprintf("'%s' is not a valid argument", devicePath))
		if pathAlreadyRemoved {
			Logc(ctx).WithFields(LogFields{
				"output":     string(out),
				"devicePath": devicePath,
			}).WithError(err).Debug("Multipath device already removed.")
		} else {
			Logc(ctx).WithFields(LogFields{
				"output":     string(out),
				"devicePath": devicePath,
			}).WithError(err).Error("Error encountered in multipath flush(remove) mapping command.")
			return fmt.Errorf("failed to flush multipath device: %w", err)
		}
	}

	return nil
}

// RemoveMultipathDeviceMappingWithRetries calls RemoveMultipathDeviceMapping with retries.
func (c *Client) RemoveMultipathDeviceMappingWithRetries(
	ctx context.Context, devicePath string, retries uint64,
	sleep time.Duration,
) error {
	operation := func() error {
		return c.RemoveMultipathDeviceMapping(ctx, devicePath)
	}

	// Create a ConstantBackOff instance
	constantBackOff := backoff.NewConstantBackOff(sleep)
	backOffWithMaxRetries := backoff.WithMaxRetries(constantBackOff, retries)

	err := backoff.Retry(operation, backOffWithMaxRetries)
	if err != nil {
		Logc(ctx).WithFields(LogFields{
			"attempts":   retries,
			"devicePath": devicePath,
		}).WithError(err).Error("Failed to remove multipath device mapping: maximum retries exceeded.")
		return err
	}

	return nil
}

// RemoveGhostMultipathDevice removes a ghost or orphan dm device via dmsetup remove.
// A ghost device can exist in /dev/ and /sys/block/ but have no slave devices, meaning
// multipathd can no longer manage it and the multipath CLI cannot operate on it.
// Safety gates (all must pass):
//  1. "dm-" prefix on device name
//  2. "/sys/block/<dev>/slaves/" is empty (no active paths)
//  3. UUID starts with "mpath-" (confirms multipath, not LUKS/LVM/other dm)
//  4. If expectedLUNSerial is non-empty, UUID must contain its hex encoding
//     (confirms this ghost belongs to the volume being unstaged, not another)
//  5. Kernel DM_DEV_REMOVE itself returns EBUSY if open_count > 0
func (c *Client) RemoveGhostMultipathDevice(
	ctx context.Context, multipathDevice, expectedLUNSerial string,
) error {
	Logc(ctx).WithField("device", multipathDevice).Debug(">>>> devices.RemoveGhostMultipathDevice")
	defer Logc(ctx).Debug("<<<< devices.RemoveGhostMultipathDevice")

	// Callers may have the full device path ("/dev/dm-#") or just the device name ("dm-#").
	// Always normalize the multipath device.
	device := strings.TrimPrefix(multipathDevice, DevPrefix)
	if !strings.HasPrefix(device, "dm-") {
		return fmt.Errorf("cannot remove non-dm device %q", multipathDevice)
	}

	slavesDir := c.chrootPathPrefix + "/sys/block/" + device + "/slaves"
	slaveDirs, err := c.osFs.ReadDir(slavesDir)
	if err != nil {
		if os.IsNotExist(err) {
			Logc(ctx).WithField("device", device).Debug("Device no longer exists in sysfs; nothing to remove.")
			return errors.NotFoundError("device no longer exists in sysfs; nothing to remove")
		}
		return fmt.Errorf("failed to read slaves dir for %q: %v", device, err)
	}
	if len(slaveDirs) > 0 {
		return fmt.Errorf("refusing to remove %q: device still has %d slave(s)", device, len(slaveDirs))
	}

	deviceUUID, err := c.GetMultipathDeviceUUID(device)
	if err != nil && !errors.IsNotFoundError(err) {
		Logc(ctx).WithField("device", device).WithError(err).Debug("Cannot read device UUID.")
		return fmt.Errorf("failed to get multipath device UUID for %q: %v", device, err)
	}
	if !strings.HasPrefix(deviceUUID, "mpath-") {
		return fmt.Errorf("cannot safely remove device %q: UUID %q has no 'mpath-' prefix", device, deviceUUID)
	}

	if expectedLUNSerial != "" {
		expectedHex := hex.EncodeToString([]byte(expectedLUNSerial))
		if !strings.Contains(deviceUUID, expectedHex) {
			return fmt.Errorf(
				"cannot safely remove device %q: device UUID %q does not contain expected serial hex %q",
				device, deviceUUID, expectedHex)
		}
	}

	devicePath := DevPrefix + device
	Logc(ctx).WithFields(LogFields{
		"devicePath": devicePath,
		"deviceUUID": deviceUUID,
	}).Info("Attempting to remove ghost multipath device.")

	out, err := c.command.ExecuteWithTimeout(ctx, "dmsetup", deviceOperationsTimeout, true,
		"remove", devicePath)
	if err != nil {
		outStr := strings.ToLower(strings.TrimSpace(string(out)))
		if strings.Contains(outStr, "device does not exist") {
			Logc(ctx).WithField("device", device).Debug("Ghost device already removed.")
			return nil
		}
		return fmt.Errorf("'dmsetup remove %s' failed: %v (output: %s)", devicePath, err, outStr)
	}

	Logc(ctx).WithField("device", device).Info("Successfully removed ghost multipath device.")
	return nil
}

// FindMultipathDeviceForDevice finds the devicemapper parent of a device name like /dev/sdx.
func (c *Client) FindMultipathDeviceForDevice(ctx context.Context, device string) string {
	Logc(ctx).WithField("device", device).Debug(">>>> iscsi.findMultipathDeviceForDevice")
	defer Logc(ctx).WithField("device", device).Debug("<<<< iscsi.findMultipathDeviceForDevice")

	holdersDir := c.chrootPathPrefix + "/sys/block/" + device + "/holders"
	if dirs, err := c.osFs.ReadDir(holdersDir); err == nil {
		for _, f := range dirs {
			name := f.Name()
			if strings.HasPrefix(name, "dm-") {
				return name
			}
		}
	}

	Logc(ctx).WithField("device", device).Debug("Could not find multipath device for device.")
	return ""
}

// GetMultipathDeviceDisks find the /sys/block/dmX/slaves/sdX disks.
func (c *Client) GetMultipathDeviceDisks(
	ctx context.Context, multipathDevicePath string,
) ([]string, error) {
	devices := make([]string, 0)
	multipathDevice := strings.TrimPrefix(multipathDevicePath, "/dev/")

	diskPath := c.chrootPathPrefix + fmt.Sprintf("/sys/block/%s/slaves/", multipathDevice)
	diskDirs, err := c.osFs.ReadDir(diskPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.NotFoundError("multipath device slaves dir '%s' not found", diskPath)
		}
		Logc(ctx).WithError(err).Errorf("Could not read %s", diskPath)
		return nil, fmt.Errorf("failed to identify multipath device disks; unable to read '%s'", diskPath)
	}

	for _, diskDir := range diskDirs {
		contentName := diskDir.Name()
		if !strings.HasPrefix(contentName, "sd") {
			continue
		}

		devices = append(devices, contentName)
	}

	return devices, nil
}

// GetMultipathDeviceBySerial finds the DM device whose /sys/block/dmX/dm/uuid contains serial in hex format.
// A missing UUID file is skipped. If a UUID cannot be read and no map matches, that read error is returned
// so the caller does not treat the LUN as absent.
func (c *Client) GetMultipathDeviceBySerial(ctx context.Context, hexSerial string) (string, error) {
	sysPath := c.chrootPathPrefix + "/sys/block/"

	blockDirs, err := c.osFs.ReadDir(sysPath)
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Could not read %s", sysPath)
		return "", fmt.Errorf("failed to find multipath device by serial; unable to read '%s'", sysPath)
	}

	var uuidReadErr error
	for _, blockDir := range blockDirs {
		dmDeviceName := blockDir.Name()
		if !strings.HasPrefix(dmDeviceName, "dm-") {
			continue
		}

		uuid, err := c.GetMultipathDeviceUUID(dmDeviceName)
		if err != nil {
			Logc(ctx).WithFields(LogFields{
				"UUID":            hexSerial,
				"multipathDevice": dmDeviceName,
			}).WithError(err).Error("Failed to get UUID of multipath device.")
			// A missing UUID means this map is already gone. Any other read error means the scan
			// cannot prove the LUN is absent. Keep looking, and return the read error if nothing matches.
			if uuidReadErr == nil && !errors.IsNotFoundError(err) {
				uuidReadErr = err
			}
			continue
		}

		// Find the matching UUID while filtering out child partitions (e.g. part1-mpath-3600a098038314461522451712f316969)
		if strings.Contains(uuid, hexSerial) {
			if strings.HasPrefix(uuid, "mpath-") {
				Logc(ctx).WithFields(LogFields{
					"serial":          hexSerial,
					"UUID":            uuid,
					"multipathDevice": dmDeviceName,
				}).Debug("Found multipath device by UUID.")
				return dmDeviceName, nil
			} else {
				Logc(ctx).WithFields(LogFields{
					"serial":          hexSerial,
					"UUID":            uuid,
					"multipathDevice": dmDeviceName,
				}).Debug("DM Device contains LUN serial, but is not a top-level multipath device.")
			}
		}
	}

	if uuidReadErr != nil {
		return "", fmt.Errorf("read multipath device UUID for serial '%s': %w", hexSerial, uuidReadErr)
	}

	return "", errors.NotFoundError("no multipath device found")
}

// GetMultipathDeviceUUID find the /sys/block/dmX/dm/uuid UUID that contains DM device serial in hex format.
func (c *Client) GetMultipathDeviceUUID(multipathDevicePath string) (string, error) {
	multipathDevice := strings.TrimPrefix(multipathDevicePath, "/dev/")

	deviceUUIDPath := c.chrootPathPrefix + fmt.Sprintf("/sys/block/%s/dm/uuid", multipathDevice)

	UUID, err := c.osFs.ReadFile(deviceUUIDPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", errors.NotFoundError("multipath device '%s' UUID not found", multipathDevice)
		}
		return "", err
	}

	return strings.TrimSpace(string(UUID)), nil
}

// RemoveDevice tells Linux that a device will be removed.
func (c *Client) RemoveDevice(ctx context.Context, devices []string, ignoreErrors bool) error {
	Logc(ctx).Debug(">>>> devices.removeDevice")
	defer Logc(ctx).Debug("<<<< devices.removeDevice")

	var (
		f   afero.File
		err error
	)

	c.ListAllDevices(ctx)
	for _, deviceName := range devices {

		filename := fmt.Sprintf(c.chrootPathPrefix+"/sys/block/%s/device/delete", deviceName)
		if f, err = c.osFs.OpenFile(filename, os.O_APPEND|os.O_WRONLY, 0o200); err != nil {
			Logc(ctx).WithField("file", filename).Warning("Could not open file for writing.")
			if ignoreErrors {
				continue
			}
			return err
		}

		if err := beforeRemoveFile.Inject(); err != nil {
			return err
		}
		if written, err := f.WriteString("1"); err != nil {
			Logc(ctx).WithFields(LogFields{"file": filename, "error": err}).Warning("Could not write to file.")
			f.Close()
			if ignoreErrors {
				continue
			}
			return err
		} else if written == 0 {
			Logc(ctx).WithField("file", filename).Warning("No data written to file.")
			f.Close()
			if ignoreErrors {
				continue
			}
			return errors.New("too few bytes written to sysfs file")
		}

		f.Close()

		Logc(ctx).WithField("scanFile", filename).Debug("Invoked device delete.")
	}
	c.ListAllDevices(ctx)

	return nil
}

// GetLunSerial get Linux's idea of what the LUN serial number is
func (c *Client) GetLunSerial(ctx context.Context, path string) (string, error) {
	Logc(ctx).WithField("path", path).Debug("Get LUN Serial")
	// We're going to read the SCSI VPD page 80 serial number
	// information. Linux helpfully provides this through sysfs
	// so we don't need to open the device and send the ioctl
	// ourselves.
	filename := filepath.Join(path, "vpd_pg80")
	b, err := c.osFs.ReadFile(filename)
	if err != nil {
		return "", err
	}
	if 4 > len(b) || 0x80 != b[1] {
		Logc(ctx).WithFields(LogFields{
			"data": b,
		}).Error("VPD page 80 format check failed")
		return "", fmt.Errorf("malformed VPD page 80 data")
	}
	length := int(binary.BigEndian.Uint16(b[2:4]))
	if len(b) != length+4 {
		Logc(ctx).WithFields(LogFields{
			"actual":   len(b),
			"expected": length + 4,
		}).Error("VPD page 80 length check failed")
		return "", fmt.Errorf("incorrect length for VPD page 80 serial number")
	}
	return string(b[4:]), nil
}

func (c *Client) GetLUKSDeviceForMultipathDevice(multipathDevice string) (string, error) {
	const luksDeviceUUIDPrefix = "CRYPT-LUKS2"
	const luksDeviceUUIDNameOffset = 45

	dmDevice := strings.TrimSuffix(strings.TrimPrefix(multipathDevice, "/dev/"), "/")

	// Get holder of mpath device
	holdersDir := fmt.Sprintf("/sys/block/%s/holders/", dmDevice)
	dirents, err := c.osFs.ReadDir(holdersDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", errors.NotFoundError("holders dir not found for %s", dmDevice)
		}
		return "", err
	}

	if len(dirents) == 0 {
		return "", errors.NotFoundError("no holders found for %s", dmDevice)
	} else if len(dirents) > 1 {
		return "", fmt.Errorf("%s has %v holders; expected 1", dmDevice, len(dirents))
	}
	holder := dirents[0].Name()

	// Verify holder is LUKS device
	b, err := c.osFs.ReadFile(fmt.Sprintf("/sys/block/%s/dm/uuid", holder))
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(string(b), luksDeviceUUIDPrefix) {
		return "", fmt.Errorf("%s is not a LUKS device", holder)
	}

	return DevMapperRoot + strings.TrimRight(string(b[luksDeviceUUIDNameOffset:]), "\n"), nil
}

// GetLUKSDevicePathForDevicePath finds the LUKS device path for a given device path. It looks through every
// dm-* device to find the correct LUKS mapper device and path based on the which dm-#/slaves entries.
// This should work even if the underlying devices are ripped out before closing the LUKS mapper,
// because the slaves dirs will have stale entries until the underlying device is removed first.
func (c *Client) GetLUKSDevicePathForDevicePath(ctx context.Context, devicePath string) (string, error) {
	fields := LogFields{"devicePath": devicePath}
	Logc(ctx).WithFields(fields).Debug(">>>> devices.GetLUKSDevicePathForDevicePath")
	defer Logc(ctx).WithFields(fields).Debug("<<<< devices.GetLUKSDevicePathForDevicePath")

	const luksUUIDPrefix = "CRYPT-LUKS2"

	// Clean the device path to get just the device name.
	// Example: "/dev/nvmeXnY" -> "nvmeXnY"; "/dev/dm-#" -> "dm-#"
	deviceName := strings.TrimPrefix(devicePath, DevPrefix)
	deviceName = strings.TrimPrefix(deviceName, "/")

	// Include chroot prefix in the pattern.
	// Glob the /sys/block/dm-* directories; we have to search them all.
	dmDevicePattern := c.chrootPathPrefix + "/sys/block/dm-*"
	dmDeviceDirs, err := afero.Glob(c.osFs, dmDevicePattern)
	if err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Warn("Could not read dm device directories.")
		return "", err
	}

	// Search every dm device and their slave devices for the target device.
	for _, deviceDir := range dmDeviceDirs {
		// Check if this dm device is a "CRYPT-LUKS2" device by inspecting the prefix of the uuid present in:
		// "/sys/block/dm-*/dm/uuid" file. This ensures we only consider LUKS devices.
		uuidPath := filepath.Join(deviceDir, "dm", "uuid")
		uuidBytes, err := c.osFs.ReadFile(uuidPath)
		if err != nil {
			Logc(ctx).WithField("device", deviceDir).WithFields(fields).WithError(err).Debug("Could not read dm uuid.")
			continue
		}
		uuid := strings.TrimSpace(string(uuidBytes))
		if !strings.HasPrefix(uuid, luksUUIDPrefix) {
			// Ignore non-LUKS dm devices.
			continue
		}

		// Check if this LUKS device is a holder of our supplied devicePath (directly or indirectly)
		// The correct dm-# device will have our device as a slave (directly or indirectly).
		// Example:
		//  "devicePath" -> "/dev/nvme0n1"
		//  "deviceName" -> "nvme0n1"
		//  "/sys/block/dm-0/slaves/nvme0n1" -> our LUKS device. The mapper name also lives under the dm-0 entry.
		if c.deviceIsSlaveOf(ctx, deviceName, filepath.Base(deviceDir), nil) {
			namePath := filepath.Join(deviceDir, "dm", "name")
			nameBytes, err := c.osFs.ReadFile(namePath)
			if err != nil {
				Logc(ctx).WithFields(fields).WithError(err).Error("Could not read LUKS device name.")
				continue
			}

			mapperDevice := strings.TrimSpace(string(nameBytes))
			Logc(ctx).WithFields(LogFields{
				"devicePath": devicePath,
				"mapperName": mapperDevice,
				"mapperNode": filepath.Base(deviceDir),
			}).Info("Found LUKS device for device path.")
			return DevMapperRoot + mapperDevice, nil
		}
	}

	return "", errors.NotFoundError("no LUKS mapper found for device path %s", devicePath)
}

// deviceIsSlaveOf is a helper function to check if a device is a slave of a dm device (recursively).
// For iSCSI and FCP, Trident supports nested dm-mappers (LUKS, Mpath) for a given LUN.
func (c *Client) deviceIsSlaveOf(
	ctx context.Context, deviceName, dmDevice string, visited map[string]bool,
) bool {
	// Initialize visited map on first call.
	// This keeps track of dm devices we've already visited in this recursion chain and aids in cycle detection.
	if visited == nil {
		visited = make(map[string]bool)
	}

	// This detects a cycle, which Trident doesn't support.
	// Bail out if we run into a cyclic reference.
	if visited[dmDevice] {
		return false
	}
	visited[dmDevice] = true

	// "/sys/block/dm-*/slaves/*"
	slavesDir := c.chrootPathPrefix + "/sys/block/" + dmDevice + "/slaves"
	slaveDirs, err := c.osFs.ReadDir(slavesDir)
	if err != nil {
		Logc(ctx).WithField("device", dmDevice).WithError(err).Debug("Could not read dm slaves.")
		return false
	}

	// Examine each slave entry:
	// If it matches our deviceName, return true.
	// If it is another dm device, recurse into it.
	// Otherwise, continue checking other slaves.
	for _, slaveDir := range slaveDirs {
		// Technically, the slaves here could be a physical or logical block device.
		// Examples of a physical device are: sdX, nvmeXnY, etc.
		// Examples of a logical device are: dm-#, etc.
		slaveName := slaveDir.Name()
		if slaveName == deviceName {
			Logc(ctx).WithFields(LogFields{
				"deviceName": slaveName,
				"mapperName": dmDevice,
			}).Debug("Found matching slave device.")
			return true
		}
		// Recursively check nested dm devices
		if strings.HasPrefix(slaveName, "dm-") {
			Logc(ctx).WithFields(LogFields{
				"deviceName": deviceName,
				"mapperName": dmDevice,
				"nestedName": slaveName,
			}).Debug("Found nested dm device; recursing.")
			if c.deviceIsSlaveOf(ctx, deviceName, slaveName, visited) {
				return true
			}
		}
	}

	Logc(ctx).WithField("device", dmDevice).WithError(err).Debug("No slave devices for this device.")
	return false
}

// ScanTargetLUN scans a single LUN or all the LUNs on an iSCSI target to discover it.
// If all the LUNs are to be scanned please pass -1 for lunID.
func (c *Client) ScanTargetLUN(ctx context.Context, deviceAddresses []models.ScsiDeviceAddress) error {
	fields := LogFields{"deviceAddresses": deviceAddresses}
	Logc(ctx).WithFields(fields).Debug(">>>> iscsi.scanTargetLUN")
	defer Logc(ctx).WithFields(fields).Debug("<<<< iscsi.scanTargetLUN")

	var (
		f   afero.File
		err error
	)

	c.ListAllDevices(ctx)
	for _, deviceAddress := range deviceAddresses {
		scanCmd := fmt.Sprintf("%s %s %s", deviceAddress.Channel, deviceAddress.Target, deviceAddress.LUN)

		filename := fmt.Sprintf(c.chrootPathPrefix+"/sys/class/scsi_host/host%s/scan", deviceAddress.Host)
		if f, err = c.osFs.OpenFile(filename, os.O_APPEND|os.O_WRONLY, 0o200); err != nil {
			Logc(ctx).WithField("file", filename).Warning("Could not open file for writing.")
			return err
		}

		if err = duringScanTargetLunAfterFileOpen.Inject(); err != nil {
			return err
		}

		if written, err := f.WriteString(scanCmd); err != nil {
			Logc(ctx).WithFields(LogFields{"file": filename, "error": err}).Warning("Could not write to file.")
			_ = f.Close()
			return err
		} else if written == 0 {
			Logc(ctx).WithField("file", filename).Warning("No data written to file.")
			_ = f.Close()
			return fmt.Errorf("no data written to %s", filename)
		}

		_ = f.Close()

		c.ListAllDevices(ctx)
		Logc(ctx).WithFields(LogFields{
			"scanCmd":  scanCmd,
			"scanFile": filename,
			"host":     deviceAddress.Host,
		}).Debug("Invoked SCSI scan for host.")

	}

	return nil
}

// ClearFormatting clears any formatting on the device. Use with caution.
// This is a destructive operation and should only be used when you are sure you want to clear the device.
// The original purpose for this was to clear incomplete LUKS formatting where the inital format errored or timed out.
// This allows us to retry the LUKS format. If we don't clear the formatting, we encounter an issue where we think
// the device is already formatted and don't attempt to format it again.
func (c *Client) ClearFormatting(ctx context.Context, devicePath string) error {
	err := c.wipeFs(ctx, devicePath)
	if err != nil {
		// Log happens in wipeFs()
		return err
	}
	err = c.zeroDeviceHeader(ctx, devicePath)
	if err != nil {
		// Log happens in zeroDeviceHeader()
		return err
	}
	return nil
}

// zeroDeviceHeader zeros the first 4 KiB of the device header.
func (c *Client) zeroDeviceHeader(ctx context.Context, devicePath string) error {
	Logc(ctx).WithField("device", devicePath).Debug(">>>> devices.zeroDeviceHeader")
	defer Logc(ctx).Debug("<<<< devices.zeroDeviceHeader")

	const zeroDeviceTimeout = 5 * time.Second
	args := []string{"if=/dev/zero", "of=" + devicePath, "bs=4096", "count=512", "status=none"}
	out, err := c.command.ExecuteWithTimeout(ctx, "dd", zeroDeviceTimeout, false, args...)
	if err != nil {
		Logc(ctx).WithFields(LogFields{"error": err, "output": string(out), "device": devicePath}).
			Error("Failed to zero the device.")
		return fmt.Errorf("failed to zero the device %v; %v", devicePath, string(out))
	}

	return nil
}

// wipeFs wipes the filesystem signature from the device. This is a destructive action.
func (c *Client) wipeFs(ctx context.Context, devicePath string) error {
	Logc(ctx).WithField("device", devicePath).Debug(">>>> devices.wipeFs")
	defer Logc(ctx).Debug("<<<< devices.wipeFs")

	const wipeFsTimeout = 10 * time.Second
	out, err := c.command.ExecuteWithTimeout(ctx, "wipefs", wipeFsTimeout, false, "-a", devicePath)
	if err != nil {
		Logc(ctx).WithFields(LogFields{"error": err, "output": string(out), "device": devicePath}).
			Error("Failed to wipe the filesystem signature.")
		return fmt.Errorf("failed to wipe FS %v: %v", devicePath, string(out))
	}
	return nil
}

// convertToDeviceAddressValue converts the device address value to string.
func convertToDeviceAddressValue(value int) string {
	if value < 0 {
		return "-"
	}
	return strconv.Itoa(value)
}
