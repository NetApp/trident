// Copyright 2024 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/afero"

	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	sa "github.com/netapp/trident/storage_attribute"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/exec"
	"github.com/netapp/trident/utils/mount"
)

var (
	transport          = "tcp"
	nvmeNQNRegex       = regexp.MustCompile(`^nvme([0-9]+)n([0-9]+)$`)
	nvmeRegex          = regexp.MustCompile(`^nvme([0-9]+)$`)
	nvmePartitionRegex = regexp.MustCompile(`^(nvme[0-9]+n[0-9]+)p[0-9]+$`)

	beforeNVMeDisconnect = fiji.Register("beforeNVMeDisconnect", "nvme_linux")
)

const (
	NVME_PATH  = "/sys/class/nvme-subsystem"
	SUBSYSNQN  = "/subsysnqn"
	nvmeTCPDir = "/sys/module/nvme_tcp"

	procMountInfoPath = "/proc/self/mountinfo"
	sysBlockPath      = "/sys/block"
)

// GetHostNqn returns the Nqn string of the k8s node.
func (nh *NVMeHandler) GetHostNqn(ctx context.Context) (string, error) {
	Logc(ctx).Debug(">>>> nvme_linux.GetHostNqn")
	defer Logc(ctx).Debug("<<<< nvme_linux.GetHostNqn")

	out, err := nh.command.Execute(ctx, "cat", "/etc/nvme/hostnqn")
	if err != nil {
		Logc(ctx).WithError(err).Warn("Could not read hostnqn; perhaps NVMe is not installed?")
		return "", fmt.Errorf("failed to get hostnqn; %v", err)
	}

	newout := strings.Split(string(out), "\n")
	return newout[0], nil
}

func (nh *NVMeHandler) NVMeActiveOnHost(ctx context.Context) (bool, error) {
	Logc(ctx).Debug(">>>> nvme_linux.NVMeActiveOnHost")
	defer Logc(ctx).Debug("<<<< nvme_linux.NVMeActiveOnHost")

	_, err := nh.command.ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "version")
	if err != nil {
		Logc(ctx).WithError(err).Warn("Could not read NVMe CLI version; perhaps NVMe CLI is not installed?")
		return false, fmt.Errorf("failed to get hostnqn: %v", err)
	}

	// /sys/module/nvme_tcp exists for a loaded module and for a transport built
	// into the kernel. A stat failure is not fatal; lsmod still runs below.
	switch present, statErr := nh.nvmeTCPDirPresent(); {
	case statErr != nil:
		Logc(ctx).WithError(statErr).Warn("Could not inspect the NVMe/TCP kernel module in sysfs.")
	case present:
		return true, nil
	}

	out, err := nh.command.ExecuteWithTimeout(ctx, "lsmod", NVMeListCmdTimeoutInSeconds*time.Second, false)
	if err != nil {
		Logc(ctx).WithError(err).Warn("Could not read the modules loaded on the host.")
		return false, fmt.Errorf("failed to get NVMe driver info; %v", err)
	}

	newout := strings.Split(string(out), "\n")
	for _, s := range newout {
		if strings.Contains(s, fmt.Sprintf("%s_%s", sa.NVMe, transport)) {
			return true, nil
		}
	}

	return false, fmt.Errorf("NVMe driver is not loaded on the host")
}

// nvmeTCPDirPresent reports whether the nvme_tcp sysfs directory exists.
// A missing path is false with a nil error. Non-directories are treated as absent.
func (nh *NVMeHandler) nvmeTCPDirPresent() (bool, error) {
	info, err := nh.osFs.Stat(nvmeTCPDir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

func (nh *NVMeHandler) listSubsystemsFromSysFs(ctx context.Context) (Subsystems, error) {
	Logc(ctx).Trace(">>>> nvme_linux.listSubsystemsFromSysFs")
	defer Logc(ctx).Trace("<<<< nvme_linux.listSubsystemsFromSysFs")

	var subsystems Subsystems
	subsystemDirs, err := afero.ReadDir(nh.osFs, NVME_PATH)
	if err != nil {
		return subsystems, fmt.Errorf("failed to open nvme subsystems directory: %v", err)
	}

	for _, subsystemDir := range subsystemDirs {
		subsystemDirPath := NVME_PATH + "/" + subsystemDir.Name()
		subsystemNqnPath := subsystemDirPath + SUBSYSNQN
		fileBytes, err := afero.ReadFile(nh.osFs, subsystemNqnPath)
		if err != nil {
			return subsystems, fmt.Errorf("failed to read subsystem nqn: %v", err)
		}

		fileContent := strings.TrimSpace(string(fileBytes))

		sub := NVMeSubsystem{
			NQN:     fileContent,
			Name:    subsystemDirPath,
			command: nh.command,
			osFs:    nh.osFs,
		}
		paths, err := GetNVMeSubsystemPaths(ctx, nh.osFs, subsystemDirPath)
		if err != nil {
			return subsystems, err
		}
		sub.Paths = paths
		subsystems.Subsystems = append(subsystems.Subsystems, sub)
	}

	return subsystems, nil
}

// GetNVMeSubsystemList returns the list of subsystems connected to the k8s node.
func GetNVMeSubsystemList(ctx context.Context, command exec.Command) (Subsystems, error) {
	Logc(ctx).Debug(">>>> nvme_linux.GetNVMeSubsystemList")
	defer Logc(ctx).Debug("<<<< nvme_linux.GetNVMeSubsystemList")

	var subs Subsystems

	out, err := command.ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-subsys", "-o", "json")
	if err != nil {
		Logc(ctx).WithError(err).Error("Failed to list subsystem.")
		return subs, fmt.Errorf("failed to list subsys %v", err)
	}

	// For RHEL, the output is present in array for this command.
	if string(out)[0] == '[' {
		var rhelSubs []Subsystems
		if err = json.Unmarshal(out, &rhelSubs); err != nil {
			Logc(ctx).WithError(err).Error("Failed to unmarshal ONTAP NVMe devices.")
			return subs, fmt.Errorf("failed to unmarshal ONTAP NVMe devices: %v", err)
		}

		if len(rhelSubs) > 0 {
			return rhelSubs[0], nil
		}
		// No subsystems are present.
		return subs, nil
	}

	if err = json.Unmarshal(out, &subs); err != nil {
		Logc(ctx).WithError(err).Error("Failed to unmarshal subsystem.")
		return subs, fmt.Errorf("failed to unmarshal subsystems; %v", err)
	}

	return subs, nil
}

// ConnectSubsystemToHost creates a path (or session) from the subsystem to the k8s node for the provided IP.
func (s *NVMeSubsystem) ConnectSubsystemToHost(ctx context.Context, IP string) error {
	Logc(ctx).Debug(">>>> nvme_linux.ConnectSubsystemToHost")
	defer Logc(ctx).Debug("<<<< nvme_linux.ConnectSubsystemToHost")

	// Specifying value of "l" (ctrl-loss-tmo) to -1 makes the NVMe session undroppable even if the IP goes down for infinity.
	// The connect is bounded because callers can hold the subsystem lock across it, and a data LIF that is down
	// would otherwise hold that lock for as long as the kernel keeps trying to reach it.
	_, err := s.command.ExecuteWithTimeout(ctx, "nvme", NVMeConnectTimeoutInSeconds*time.Second, false,
		"connect", "-t", "tcp", "-n", s.NQN, "-a", IP, "-s", "4420", "-l", "-1")
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Failed to connect subsystem %s to host.", s.NQN)
		return fmt.Errorf("failed to connect subsystem %s to %s; %v", s.NQN, IP, err)
	}

	return nil
}

// DisconnectSubsystemFromHost removes the subsystem from the k8s node.
func (s *NVMeSubsystem) DisconnectSubsystemFromHost(ctx context.Context) error {
	Logc(ctx).Debug(">>>> nvme_linux.DisconnectSubsystemFromHost")
	defer Logc(ctx).Debug("<<<< nvme_linux.DisconnectSubsystemFromHost")

	return s.runDisconnect(ctx, fmt.Sprintf("subsystem %s", s.NQN), "-n", s.NQN)
}

// runDisconnect runs `nvme disconnect`, bounded by NVMeDisconnectTimeoutInSeconds, for a subsystem
// (`-n <NQN>`) or a single controller (`-d <controller>`).
//
// At the deadline the process is killed, but a controller deletion that already started still completes
// in the kernel, so later callers can see that controller as deleting. A timed-out subsystem disconnect
// can stop before reaching every controller; the next disconnect removes the rest.
func (s *NVMeSubsystem) runDisconnect(ctx context.Context, description string, selector ...string) error {
	if err := beforeNVMeDisconnect.Inject(); err != nil {
		return err
	}

	args := append([]string{"disconnect"}, selector...)
	if _, err := s.command.ExecuteWithTimeout(ctx, "nvme", NVMeDisconnectTimeoutInSeconds*time.Second,
		false, args...); err != nil {
		Logc(ctx).WithError(err).Errorf("Failed to disconnect %s.", description)
		return fmt.Errorf("failed to disconnect %s; %v", description, err)
	}

	return nil
}

// DisconnectPathFromHost removes a single path of the subsystem from the k8s node, leaving the
// subsystem and its remaining paths in place.
//
// DisconnectSubsystemFromHost takes the NQN and so tears down every path at once, which is not
// usable for pruning one dead path out of a multipathed subsystem. The controller name that
// `nvme disconnect -d` expects is the last element of the path's sysfs directory.
func (s *NVMeSubsystem) DisconnectPathFromHost(ctx context.Context, path Path) error {
	Logc(ctx).Debug(">>>> nvme_linux.DisconnectPathFromHost")
	defer Logc(ctx).Debug("<<<< nvme_linux.DisconnectPathFromHost")

	controller := filepath.Base(path.Name)
	if controller == "" || controller == "." || controller == string(filepath.Separator) {
		return fmt.Errorf("could not determine the controller name from path %s", path.Name)
	}

	return s.runDisconnect(ctx, fmt.Sprintf("path %s of subsystem %s", controller, s.NQN), "-d", controller)
}

// hasInUseNamespaceDevice reports whether any namespace device of the subsystem, or one of its
// partitions, is mounted or is held by another device such as a device-mapper or LUKS mapping.
// Disconnecting the subsystem would pull such a device out from under whatever uses it. Use is
// reported, rather than left undetermined, only when every device's identity and every holders
// directory could be read.
func (s *NVMeSubsystem) hasInUseNamespaceDevice(ctx context.Context) (bool, error) {
	Logc(ctx).Trace(">>>> nvme_linux.hasInUseNamespaceDevice")
	defer Logc(ctx).Trace("<<<< nvme_linux.hasInUseNamespaceDevice")

	entries, err := afero.ReadDir(s.osFs, s.Name)
	if err != nil {
		return false, fmt.Errorf("failed to read subsystem directory %s; %w", s.Name, err)
	}
	var devices []string
	for _, entry := range entries {
		if !nvmeNQNRegex.MatchString(entry.Name()) {
			continue
		}
		namespaceDevices, err := blockDeviceWithPartitions(s.osFs, entry.Name())
		if err != nil {
			return false, err
		}
		devices = append(devices, namespaceDevices...)
	}
	if len(devices) == 0 {
		return false, nil
	}

	// Holders are cheap to read, and often settle the answer, so they are checked before the mount table.
	for _, device := range devices {
		holders, err := afero.ReadDir(s.osFs, blockDeviceSysfsDir(device)+"/holders")
		if err != nil && !os.IsNotExist(err) {
			return false, fmt.Errorf("failed to read the holders of %s; %w", device, err)
		}
		if len(holders) > 0 {
			return true, nil
		}
	}

	// The mount table of a node can have thousands of lines, so it is read and parsed once for all devices.
	mountInfo, err := afero.ReadFile(s.osFs, procMountInfoPath)
	if err != nil {
		return false, fmt.Errorf("failed to read %s; %w", procMountInfoPath, err)
	}
	mountedDevNums, boundDeviceNodes, err := parseMountInfo(mountInfo)
	if err != nil {
		return false, fmt.Errorf("failed to parse %s; %w", procMountInfoPath, err)
	}

	for _, device := range devices {
		if boundDeviceNodes[device] {
			return true, nil
		}
		devNum, err := blockDeviceNumber(s.osFs, device)
		if err != nil {
			return false, fmt.Errorf("failed to determine the device number of %s; %w", device, err)
		}
		if mountedDevNums[devNum] {
			return true, nil
		}
	}

	return false, nil
}

// blockDeviceSysfsDir returns the /sys/block directory of a whole namespace device, such as
// nvme0n1, or of one of its partitions, such as nvme0n1p1.
func blockDeviceSysfsDir(device string) string {
	namespace := nvmeNamespaceOfPartition(device)
	if namespace == device {
		return sysBlockPath + "/" + device
	}
	return sysBlockPath + "/" + namespace + "/" + device
}

// nvmeNamespaceOfPartition returns the whole namespace device that a partition device, such as
// nvme0n1p1, belongs to, or device unchanged when it is already a whole namespace device.
func nvmeNamespaceOfPartition(device string) string {
	if m := nvmePartitionRegex.FindStringSubmatch(device); m != nil {
		return m[1]
	}
	return device
}

// blockDeviceWithPartitions returns a namespace device, such as nvme0n1, followed by its partitions, such as
// nvme0n1p1, as found under its /sys/block directory. It returns nothing for a namespace device that was
// removed after the subsystem was listed, since nothing uses it any more.
func blockDeviceWithPartitions(fs afero.Fs, namespace string) ([]string, error) {
	entries, err := afero.ReadDir(fs, sysBlockPath+"/"+namespace)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read %s; %w", sysBlockPath+"/"+namespace, err)
	}
	devices := []string{namespace}
	for _, entry := range entries {
		if entry.IsDir() && nvmeNamespaceOfPartition(entry.Name()) == namespace {
			devices = append(devices, entry.Name())
		}
	}
	return devices, nil
}

// blockDeviceNumber returns the major:minor device number of a block device, read from its sysfs
// "dev" file, as found in /proc/self/mountinfo.
func blockDeviceNumber(fs afero.Fs, device string) (string, error) {
	devNum, err := afero.ReadFile(fs, blockDeviceSysfsDir(device)+"/dev")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(devNum)), nil
}

// parseMountInfo reads the mount table in /proc/self/mountinfo format, via the same parser the mount
// package uses, and returns the major:minor device numbers of every non-devtmpfs mount, and the names
// of device nodes, such as nvme0n1, that are bind mounted directly out of devtmpfs, as used for raw
// block volumes. A regular or bind mount of a device, however it is named or aliased on the mount's
// own command line, carries the real device's major:minor number in the mount table itself, so
// aliases such as /dev/disk/by-id/... need no resolution.
func parseMountInfo(mountInfo []byte) (mountedDevNums, boundDeviceNodes map[string]bool, err error) {
	mounts, err := mount.ParseProcMountInfo(mountInfo)
	if err != nil {
		return nil, nil, err
	}

	mountedDevNums = make(map[string]bool)
	boundDeviceNodes = make(map[string]bool)
	for _, mp := range mounts {
		if mp.FsType == "devtmpfs" {
			// The devtmpfs filesystem's own device number does not identify the device nodes inside
			// it, so a bind mount of one, such as for a raw block volume, is matched by its root path
			// instead. The devtmpfs mounted at /dev itself has the root "/".
			if deviceNode := strings.TrimPrefix(mp.Root, "/"); deviceNode != "" {
				boundDeviceNodes[deviceNode] = true
			}
			continue
		}
		mountedDevNums[mp.DeviceId] = true
	}

	return mountedDevNums, boundDeviceNodes, nil
}

// GetNamespaceCountForSubsDevice returns the number of namespaces present in a given subsystem device.
func (s *NVMeSubsystem) GetNamespaceCountForSubsDevice(ctx context.Context) (int, error) {
	Logc(ctx).Debug(">>>> nvme_linux.GetNamespaceCount")
	defer Logc(ctx).Debug("<<<< nvme_linux.GetNamespaceCount")

	out, err := s.command.ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-ns", s.Name)
	if err != nil {
		Logc(ctx).WithError(err).Error("Failed to get namespace count.")
		return 0, fmt.Errorf("failed to get namespace count; %v", err)
	}

	return strings.Count(string(out), "["), nil
}

func (nh *NVMeHandler) GetNVMeSubsystem(ctx context.Context, nqn string) (*NVMeSubsystem, error) {
	Logc(ctx).Trace(">>>> nvme_linux.GetNVMeSubsystem")
	defer Logc(ctx).Trace("<<<< nvme_linux.GetNVMeSubsystem")

	sub := NewNVMeSubsystem(nqn, nh.command, nh.osFs)
	subsystemDirs, err := afero.ReadDir(nh.osFs, NVME_PATH)
	if os.IsNotExist(err) {
		// The kernel has not registered any NVMe subsystem yet, so there is none to find.
		return sub, errors.NotFoundError("nvme subsystems directory %s not found", NVME_PATH)
	}
	if err != nil {
		return sub, fmt.Errorf("failed to open nvme subsystems directory: %v", err)
	}

	subsystemDirPath := ""
	for _, subsystemDir := range subsystemDirs {
		subsystemDirPath = NVME_PATH + "/" + subsystemDir.Name()
		subsystemNqnPath := subsystemDirPath + SUBSYSNQN

		// Example of subsysnqn file : nqn.1992-08.com.netapp:sn.6628417f7bec11ef9bf2005056b3e634:subsystem.scspa3014048001-b06e4d9a-6817-446b-8dc6-e819c100f935
		fileBytes, err := afero.ReadFile(nh.osFs, subsystemNqnPath)
		if os.IsNotExist(err) {
			// The subsystem was removed after the directory was listed; it cannot be the one sought.
			continue
		}
		if err != nil {
			return sub, fmt.Errorf("failed to read subsystem nqn: %v", err)
		}

		fileContent := strings.TrimSpace(string(fileBytes))
		// Ignore this subsystem because it doesn't have the right NQN.
		if nqn != fileContent {
			continue
		}

		// Gather the subsystem paths.
		sub.Name = subsystemDirPath
		paths, err := GetNVMeSubsystemPaths(ctx, nh.osFs, subsystemDirPath)
		if err != nil {
			return sub, err
		}
		sub.Paths = paths
	}

	if len(sub.Paths) == 0 {
		return sub, errors.NotFoundError("no subsystem paths found")
	}

	return sub, nil
}

func GetNVMeSubsystemPaths(ctx context.Context, fs afero.Fs, subsystemDirPath string) ([]Path, error) {
	Logc(ctx).Trace(">>>> nvme_linux.GetNVMeSubsystemPaths")
	defer Logc(ctx).Trace("<<<< nvme_linux.GetNVMeSubsystemPaths")

	var paths []Path

	subsystemDirContents, err := afero.ReadDir(fs, subsystemDirPath)
	if err != nil {
		return paths, fmt.Errorf("failed to read subsystem directory contents, %v", err)
	}

	for _, subsystemDirContent := range subsystemDirContents {
		if nvmeRegex.MatchString(subsystemDirContent.Name()) {
			path := Path{Name: subsystemDirPath + "/" + subsystemDirContent.Name()}
			if err := updateNVMeSubsystemPathAttributes(ctx, fs, &path); err != nil {
				if os.IsNotExist(err) {
					// The controller was removed after it was listed, so it is not a path of the subsystem
					// any more. Failing here would hide the controllers that remain.
					Logc(ctx).WithField("path", path.Name).Debug("Skipping a subsystem path that no longer exists.")
					continue
				}
				return paths, fmt.Errorf("failed to get path, %v", err)
			}

			paths = append(paths, path)
		}
	}

	return paths, nil
}

func updateNVMeSubsystemPathAttributes(ctx context.Context, fs afero.Fs, path *Path) error {
	Logc(ctx).Trace(">>>> nvme_linux.updateNVMeSubsystemPathAttributes")
	defer Logc(ctx).Trace("<<<< nvme_linux.updateNVMeSubsystemPathAttributes")

	if path == nil {
		return errors.New("path is nil")
	}
	var err error
	// A file that does not exist means the controller is being removed, which the caller handles. Any other
	// failure to read it is unexpected.
	logReadError := func(err error, message string) {
		if !os.IsNotExist(err) {
			Logc(ctx).WithError(err).Error(message)
		}
	}
	// Example of state: live
	if path.State, err = getSessionFileContent("state", path.Name, fs); err != nil {
		logReadError(err, "state is nil")
		return err
	}
	// Example of address: traddr=fd20:8b1e:b258:2014:9c83:2d91:44a:b618,trsvcid=4420
	if path.Address, err = getSessionFileContent("address", path.Name, fs); err != nil {
		logReadError(err, "address is nil")
		return err
	}
	// Example of transport: tcp
	if path.Transport, err = getSessionFileContent("transport", path.Name, fs); err != nil {
		logReadError(err, "transport is nil")
		return err
	}
	return nil
}

func getSessionFileContent(sessionFileName, pathName string, fs afero.Fs) (string, error) {
	fileBytes, err := afero.ReadFile(fs, pathName+"/"+sessionFileName)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(fileBytes)), nil
}

func (s *NVMeSubsystem) GetNVMeDeviceAt(ctx context.Context, nsUUID string) (*NVMeDevice, error) {
	Logc(ctx).Trace(">>>> nvme_linux.GetNVMeDeviceAt")
	defer Logc(ctx).Trace("<<<< nvme_linux.GetNVMeDeviceAt")

	pathContents, err := afero.ReadDir(s.osFs, s.Name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.NotFoundError("NVMe directory %s not found: %v", s.Name, err)
		}
		return nil, fmt.Errorf("failed to open %s directory, %v", s.Name, err)
	}

	for _, pathContent := range pathContents {
		if nvmeNQNRegex.MatchString(pathContent.Name()) {
			uuidPath := s.Name + "/" + pathContent.Name() + "/uuid"
			fileBytes, err := afero.ReadFile(s.osFs, uuidPath)
			if err != nil {
				return nil, fmt.Errorf("failed to read uuid, %v", err)
			}

			fileContent := strings.TrimSpace(string(fileBytes))

			if nsUUID == fileContent {
				return &NVMeDevice{UUID: nsUUID, Device: "/dev/" + pathContent.Name(), command: s.command}, nil
			}
		}
	}

	return nil, errors.NotFoundError("no device found for the given namespace %v", nsUUID)
}

// HasNamespacesOtherThan reports whether the subsystem has a namespace attached on this host other
// than the given one. A namespace whose UUID cannot be read counts as another namespace, since
// disconnecting the subsystem would tear down a device this host may still be using.
func (s *NVMeSubsystem) HasNamespacesOtherThan(ctx context.Context, nsUUID string) (bool, error) {
	Logc(ctx).Trace(">>>> nvme_linux.HasNamespacesOtherThan")
	defer Logc(ctx).Trace("<<<< nvme_linux.HasNamespacesOtherThan")

	if !s.hasLivePath() {
		return false, ErrNoLivePath
	}

	pathContents, err := afero.ReadDir(s.osFs, s.Name)
	if err != nil {
		if os.IsNotExist(err) {
			return false, errors.NotFoundError("NVMe directory %s not found: %v", s.Name, err)
		}
		return false, fmt.Errorf("failed to open %s directory, %v", s.Name, err)
	}

	for _, pathContent := range pathContents {
		if !nvmeNQNRegex.MatchString(pathContent.Name()) {
			continue
		}
		uuidPath := s.Name + "/" + pathContent.Name() + "/uuid"
		fileBytes, err := afero.ReadFile(s.osFs, uuidPath)
		if err != nil {
			Logc(ctx).WithField("namespace", pathContent.Name()).WithError(err).Debug(
				"Could not read namespace UUID; treating it as another namespace.",
			)
			return true, nil
		}
		if strings.TrimSpace(string(fileBytes)) != nsUUID {
			return true, nil
		}
	}

	return false, nil
}

// FlushNVMeDevice flushes any ongoing IOs present on the NVMe device.
func (d *NVMeDevice) FlushNVMeDevice(ctx context.Context) error {
	Logc(ctx).Debug(">>>> nvme_linux.FlushNVMeDevice")
	defer Logc(ctx).Debug("<<<< nvme_linux.FlushNVMeDevice")

	_, err := d.command.Execute(ctx, "nvme", "flush", d.Device)
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Failed to flush device: %s", d.Device)
		return fmt.Errorf("failed to flush device: %s; %v", d.Device, err)
	}

	return nil
}
