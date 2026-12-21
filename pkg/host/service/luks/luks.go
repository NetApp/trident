// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package luks provides a protocol agnostic LUKS device service layer.
// It composes multiple host adapters to manage the lifecycle of LUKS2
// devices.
//
// Higher transport protocols such as iSCSI, NVMe, and FCP drivers may
// consume this package indiscriminately.
package luks

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/netapp/trident/config"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/cryptsetup"
	"github.com/netapp/trident/utils/errors"
)

const (
	MetadataSize = 18874368

	msgFailedConstructor       = "failed to construct LUKS service"
	msgFailedHelperConstructor = "failed to construct LUKS helper"
	defaultMapperNamePrefix    = "luks-"

	ensureMapInterval = 1 * time.Second
	ensureMapTimeout  = 10 * time.Second
	closeMapInterval  = 1 * time.Second
	closeMapTimeout   = 10 * time.Second
)

var (
	// ErrEmptyPassphrase is returned when the current LUKS passphrase is empty.
	ErrEmptyPassphrase = errors.New("LUKS passphrase cannot be empty")
	// ErrEmptyPassphraseName is returned when the current LUKS passphrase name is empty.
	ErrEmptyPassphraseName = errors.New("LUKS passphrase name cannot be empty")

	errDeviceNotEmpty = errors.New("device is not empty")
)

type (
	FormatOptions = cryptsetup.FormatOptions
	OpenOptions   = cryptsetup.OpenOptions
)

// Secret holds the name and passphrase for a LUKS secret.
type Secret struct {
	Name       string
	Passphrase string
}

func (s Secret) PassphraseName() string  { return s.Name }
func (s Secret) PassphraseValue() string { return s.Passphrase }

func (s Secret) Validate() error {
	if s.Passphrase == "" {
		return ErrEmptyPassphrase
	}
	if s.Name == "" {
		return ErrEmptyPassphraseName
	}
	return nil
}

const (
	SecretKeyPassphraseName         = "luks-passphrase-name"          //nolint:gosec // G101: map keys, not secret material
	SecretKeyPassphrase             = "luks-passphrase"               //nolint:gosec // G101: map keys, not secret material
	SecretKeyPreviousPassphraseName = "previous-luks-passphrase-name" //nolint:gosec // G101: map keys, not secret material
	SecretKeyPreviousPassphrase     = "previous-luks-passphrase"      //nolint:gosec // G101: map keys, not secret material
)

type EnsureDeviceOptions struct {
	FormatOptions
	OpenOptions
}

func (e *EnsureDeviceOptions) Validate() error {
	if e == nil {
		return fmt.Errorf("options must not be nil")
	}
	if e.FormatOptions == (FormatOptions{}) {
		e.FormatOptions = cryptsetup.DefaultFormatOptions()
	}
	if e.OpenOptions == (OpenOptions{}) {
		e.OpenOptions = cryptsetup.DefaultOpenOptions()
	}
	return nil
}

func DefaultEnsureDeviceOptions() *EnsureDeviceOptions {
	return &EnsureDeviceOptions{
		FormatOptions: cryptsetup.DefaultFormatOptions(),
		OpenOptions:   cryptsetup.DefaultOpenOptions(),
	}
}

// VolumeInfo is a data carrier that should not be persisted.
// It is used to pass volume information between the service and the caller.
type VolumeInfo struct {
	Name   string            // Name of the persistent volume; this is the user-facing name of the volume.
	UUID   string            // UUID of the persistent volume; this is the transparent identifier in storage.
	Access config.AccessMode // Access is how this volume is accessed in a cluster. ReadWriteMany (RWX) access modes with LUKS requires special locking.
}

// MakeVolumeInfo returns the LUKS service's view of a volume: its name keys the lock and passphrase records,
// and its internal ID names the mapper when no dm UUID is known.
func MakeVolumeInfo(volumeID, internalID string, access config.AccessMode) VolumeInfo {
	return VolumeInfo{Name: volumeID, UUID: internalID, Access: access}
}

func (v VolumeInfo) Validate() error {
	if v.Name == "" {
		return fmt.Errorf("volume name must not be empty")
	}
	if v.UUID == "" {
		return fmt.Errorf("volume uuid must not be empty")
	}
	return nil
}

// SecretInfo is a data carrier for LUKS passphrase info that should not be persisted or logged.
type SecretInfo struct {
	Current  Secret
	Previous Secret
}

func ExtractSecrets(secrets map[string]string) SecretInfo {
	if len(secrets) == 0 {
		return SecretInfo{}
	}
	return SecretInfo{
		Current: Secret{
			Name:       secrets[SecretKeyPassphraseName],
			Passphrase: secrets[SecretKeyPassphrase],
		},
		Previous: Secret{
			Name:       secrets[SecretKeyPreviousPassphraseName],
			Passphrase: secrets[SecretKeyPreviousPassphrase],
		},
	}
}

// Service defines the LUKS device lifecycle API.
//
// The service owns the full LUKS state machine (format → open → resolve)
// so that every protocol driver (iSCSI, NVMe, FCP) gets identical
// behavior from a single EnsureDevice call.
type Service interface {
	// PreChecks verifies that cryptsetup is installed and reachable.
	// This allows Trident to fail attachments before any attaching anything for the volume.
	//
	// Returns an error if cryptsetup is not installed or reachable.
	PreChecks(ctx context.Context) error

	// DeviceByUUID returns a view of a LUKS device.
	// The returned device is NOT a handle for LUKS operations on the host.
	DeviceByUUID(ctx context.Context, uuid string) (*Device, error)

	// DeviceByInternalID returns a view of the open LUKS device for a volume, found by the mapper name
	// derived from its internal volume ID. It returns a NotFoundError if no such mapper is open.
	// The returned device is NOT a handle for LUKS operations on the host.
	DeviceByInternalID(ctx context.Context, internalID string) (*Device, error)

	// EnsureDevice ensures a LUKS device is formatted, open, and
	// resolvable on the host.
	// It is an idempotent pipeline: format → open → resolve.
	// The internalID parameter should be an internal ID for the volume.
	//
	// The returned Device reports IsFreshFormat when this call ran luksFormat, so the caller
	// can skip probing the new mapper, whose contents are random, for a filesystem.
	//
	// Returns a *Device embedding the block.Device plus LUKS-specific metadata.
	//
	// Partial-format cleanup is handled internally; callers never see
	// PartialFormatError.
	EnsureDevice(ctx context.Context, rawPath string, volInfo VolumeInfo, secInfo SecretInfo, opts *EnsureDeviceOptions) (*Device, error)

	// EnsureClose ensures a LUKS device is closed on the host and this host holds no LUKS lock for the volume.
	// volInfo.Name is the CSI volume ID that the close is serialized against.
	// dmUUID identifies the mapper; if it is empty, the mapper named from volInfo.UUID is used. If no mapper
	// is found, only this host's lock for the volume is released.
	EnsureClose(ctx context.Context, volInfo VolumeInfo, dmUUID string) error

	// EnsureResize ensures the LUKS device is resized to the desired size.
	// volInfo.Name is the CSI volume ID that the resize is serialized against.
	// secInfo.Current is the passphrase used for cryptsetup resize.
	//
	// Returns an error if the LUKS device cannot be found, resized or the passphrase is invalid.
	EnsureResize(ctx context.Context, volInfo VolumeInfo, dmUUID string, secInfo SecretInfo) error

	EnsurePassphrase(ctx context.Context, rawPath string, volInfo VolumeInfo, secInfo SecretInfo) error
}

type service struct {
	crypt        cryptsetup.Adapter
	block        block.Adapter
	helper       Helper
	closeTimeout time.Duration
}

type Option func(*service)

func WithCloseTimeout(t time.Duration) Option { return func(s *service) { s.closeTimeout = t } }

// New requires all structural dependencies for the Service.
// If any required dependency is nil, the constructor panics.
func New(c cryptsetup.Adapter, b block.Adapter, h Helper, opts ...Option) Service {
	switch {
	case c == nil:
		panic(fmt.Sprintf("%s: nil cryptsetup adapter", msgFailedConstructor))
	case b == nil:
		panic(fmt.Sprintf("%s: nil block adapter", msgFailedConstructor))
	case h == nil:
		panic(fmt.Sprintf("%s: nil helper", msgFailedConstructor))
	}
	s := &service{
		crypt:        c,
		block:        b,
		helper:       h,
		closeTimeout: closeMapTimeout,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// PreChecks verifies that cryptsetup is installed and reachable.
func (s *service) PreChecks(ctx context.Context) error {
	Logc(ctx).Debug(">>>> luks.PreChecks")
	defer Logc(ctx).Debug("<<<< luks.PreChecks")

	if _, err := s.crypt.Version(ctx); err != nil {
		return fmt.Errorf("could not verify cryptsetup is available: %w", err)
	}
	return nil
}

func (s *service) DeviceByUUID(
	ctx context.Context, uuid string,
) (*Device, error) {
	fields := LogFields{"deviceUUID": uuid}
	Logc(ctx).WithFields(fields).Debug(">>>> luks.DeviceByUUID")
	defer Logc(ctx).WithFields(fields).Debug("<<<< luks.DeviceByUUID")

	if uuid == "" {
		return nil, fmt.Errorf("device uuid is empty")
	}
	blockDevice, err := s.block.DeviceByDMUUID(ctx, uuid)
	if err != nil {
		if block.IsDeviceNotFoundError(err) {
			Logc(ctx).WithFields(fields).Info("LUKS dm device not found.")
			return nil, errors.NotFoundError(err.Error())
		}
		return nil, err
	}
	dmInfo := blockDevice.DMInfo()
	if dmInfo == nil || !dmInfo.IsCrypt() {
		return nil, fmt.Errorf("device with dm UUID '%s' is not a crypt device", uuid)
	}
	return newDevice(blockDevice, dmInfo), nil
}

func (s *service) DeviceByInternalID(ctx context.Context, internalVolumeID string) (*Device, error) {
	mapperName := constructMapperName(internalVolumeID)
	fields := LogFields{"mapperName": mapperName, "internalVolumeID": internalVolumeID}
	Logc(ctx).WithFields(fields).Debug(">>>> luks.DeviceByInternalID")
	defer Logc(ctx).WithFields(fields).Debug("<<<< luks.DeviceByInternalID")

	if internalVolumeID == "" {
		return nil, fmt.Errorf("internal volume ID is empty")
	}
	blockDevice, err := s.block.DeviceByDMName(ctx, mapperName)
	if err != nil {
		if block.IsDeviceNotFoundError(err) {
			Logc(ctx).WithFields(fields).Info("LUKS mapper not found.")
			return nil, errors.NotFoundError(err.Error())
		}
		return nil, err
	}
	dmInfo := blockDevice.DMInfo()
	if dmInfo == nil || !dmInfo.IsCrypt() {
		return nil, fmt.Errorf("device with LUKS mapper name '%s' is not a crypt device", mapperName)
	}
	return newDevice(blockDevice, dmInfo), nil
}

// EnsureDevice ensures a LUKS device is formatted, open, and resolvable
// on the host.
//
// The method is a flat idempotent pipeline: format → open → resolve.
// Each step is individually idempotent, so the pipeline is safe to call
// at any point in the device lifecycle.
func (s *service) EnsureDevice(
	ctx context.Context, rawPath string, volInfo VolumeInfo, secInfo SecretInfo, opts *EnsureDeviceOptions,
) (*Device, error) {
	if rawPath == "" {
		return nil, fmt.Errorf("raw device path is empty")
	}
	if err := volInfo.Validate(); err != nil {
		return nil, fmt.Errorf("volume info is invalid: %w", err)
	}
	if opts == nil {
		opts = DefaultEnsureDeviceOptions()
	}
	if err := opts.Validate(); err != nil {
		return nil, fmt.Errorf("invalid options: %w", err)
	}

	volumeID, internalID := volInfo.Name, volInfo.UUID
	devicePath := block.DevicePath(rawPath)
	mapperName := constructMapperName(internalID) // Always supply the internal volume ID for the mapper name.
	current, previous := secInfo.Current, secInfo.Previous

	fields := LogFields{
		"volumeID":      volumeID,
		"internalID":    internalID,
		"mapperName":    mapperName,
		"rawDevicePath": devicePath,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> luks.EnsureDevice")
	defer Logc(ctx).WithFields(fields).Debug("<<<< luks.EnsureDevice")

	// Invalid input is rejected before the lock: a failure under it leaves a lease that blocks the other hosts.
	if err := current.Validate(); err != nil {
		return nil, err
	}

	// The LUKS check, the initial passphrase name record, the format, and the open run under one lock,
	// so a host sharing the device cannot format or open it between the check and the format.
	var isLUKS bool
	if err := s.withLock(ctx, volInfo, func(ctx context.Context) error {
		var err error
		if isLUKS, err = s.isDeviceLUKS(ctx, devicePath); err != nil {
			return fmt.Errorf("could not check if device %s is LUKS formatted: %w", devicePath, err)
		}
		if !isLUKS {
			Logc(ctx).WithFields(fields).Debug("Device is not LUKS formatted; formatting.")
			if err = s.ensureFormat(ctx, volumeID, devicePath, current, opts.FormatOptions); err != nil {
				return err
			}
		}
		return s.ensureOpen(ctx, devicePath, mapperName, opts.OpenOptions, current, previous)
	}); err != nil {
		return nil, err
	}

	device, err := s.waitForDevice(ctx, devicePath, mapperName)
	if err != nil {
		return nil, err
	}
	device.freshFormat = !isLUKS

	Logc(ctx).WithFields(fields).Info("LUKS device formatted and open.")
	return device, nil
}

// EnsureResize ensures the LUKS device is resized to reflect the available space
// on the underlying device (multipath or NVMe).
//
// Returns an error if any of the input is malformed or the resize fails.
func (s *service) EnsureResize(ctx context.Context, volInfo VolumeInfo, dmUUID string, secInfo SecretInfo) error {
	fields := LogFields{"volumeID": volInfo.Name, "dmUUID": dmUUID}
	Logc(ctx).WithFields(fields).Debug(">>>> luks.EnsureResize")
	defer Logc(ctx).WithFields(fields).Debug("<<<< luks.EnsureResize")

	if dmUUID == "" {
		return fmt.Errorf("no dm device uuid specified")
	}
	// Reject missing/empty passphrase before the lock (same postcondition the drivers used to enforce).
	passphrase := secInfo.Current.PassphraseValue()
	if passphrase == "" {
		return errors.InvalidInputError("cannot expand LUKS encrypted volume; no passphrase provided")
	}

	dmInfo, err := s.resolveMapper(ctx, volInfo, dmUUID)
	if err != nil {
		return err
	}
	mapperName := dmInfo.Name()
	return s.withLock(ctx, volInfo, func(ctx context.Context) error {
		return s.resizeDevice(ctx, mapperName, passphrase)
	})
}

// EnsureClose ensures that the given LUKS mapper is closed.
func (s *service) EnsureClose(ctx context.Context, volInfo VolumeInfo, dmUUID string) error {
	fields := LogFields{"volumeID": volInfo.Name, "dmUUID": dmUUID}
	Logc(ctx).WithFields(fields).Debug(">>>> luks.EnsureClose")
	defer Logc(ctx).WithFields(fields).Debug("<<<< luks.EnsureClose")

	// If the mapper device is already gone, there's no reason to continue.
	// This is helps us avoid taking a lock unnecessarily.
	dmInfo, err := s.resolveMapper(ctx, volInfo, dmUUID)
	if err != nil {
		if !errors.IsNotFoundError(err) {
			return err
		}
		Logc(ctx).WithFields(fields).Info("LUKS device not found.")
		return s.releaseLock(ctx, volInfo)
	}
	mapperName := dmInfo.Name()
	mapperUUID := dmInfo.UUID()

	return s.withLock(ctx, volInfo, func(ctx context.Context) error {
		return s.ensureClose(ctx, mapperName, mapperUUID)
	})
}

// EnsurePassphrase ensures the LUKS device accepts the 'current' passphrase.
// If it does not, it rotates from 'previous' to 'current'.
func (s *service) EnsurePassphrase(ctx context.Context, rawPath string, volInfo VolumeInfo, secInfo SecretInfo) error {
	if rawPath == "" {
		return fmt.Errorf("raw device path is empty")
	}
	if err := volInfo.Validate(); err != nil {
		return fmt.Errorf("volume info is invalid: %w", err)
	}
	devicePath := block.DevicePath(rawPath)
	volumeID, internalID := volInfo.Name, volInfo.UUID
	mapperName := constructMapperName(internalID)
	current, previous := secInfo.Current, secInfo.Previous

	fields := LogFields{
		"volumeID":      volumeID,
		"internalID":    internalID,
		"mapperName":    mapperName,
		"rawDevicePath": devicePath,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> luks.EnsurePassphrase")
	defer Logc(ctx).WithFields(fields).Debug("<<<< luks.EnsurePassphrase")

	// Invalid input is rejected before the lock: a failure under it leaves a lease that blocks the other hosts.
	if err := current.Validate(); err != nil {
		return err
	}

	// The checks, the name records, and the rotation run under one lock, so the recorded names always
	// include one that opens the device for every host sharing it.
	return s.withLock(ctx, volInfo, func(ctx context.Context) error {
		return s.ensurePassphrase(ctx, volumeID, devicePath, mapperName, current, previous)
	})
}

func (s *service) ensurePassphrase(
	ctx context.Context,
	volumeID, devicePath, mapperName string,
	current, previous Secret,
) error {
	currentName, currentValue := current.PassphraseName(), current.PassphraseValue()
	currentOK, err := s.testPassphrase(ctx, devicePath, mapperName, currentValue)
	if err != nil {
		return fmt.Errorf("could not verify passphrase %s on %s: %w", currentName, devicePath, err)
	}
	if currentOK {
		Logc(ctx).WithField("volume", volumeID).Debugf("Current LUKS passphrase name '%s'.", currentName)
		return nil
	}

	prevName, prevVal := previous.PassphraseName(), previous.PassphraseValue()
	var previousOK bool
	if prevVal != "" {
		if prevName == "" {
			return fmt.Errorf("previous LUKS passphrase name cannot be empty if previous LUKS passphrase is also specified")
		}
		if previousOK, err = s.testPassphrase(ctx, devicePath, mapperName, prevVal); err != nil {
			return fmt.Errorf("could not verify passphrase %s on %s: %w", prevName, devicePath, err)
		}
	}
	if !previousOK {
		return errors.AuthError("no working passphrase provided")
	}
	Logc(ctx).WithField("volume", volumeID).Debugf("Rotating from LUKS passphrase name '%s'.", prevName)

	// Save both passphrase names to the volume.
	// This ensures that the passphrase name is present if we error or restart after a rotation,
	// and before we update the volume with the new passphrase name.
	if err = s.helper.record(ctx, volumeID, []string{currentName, prevName}); err != nil {
		return fmt.Errorf("could not record LUKS passphrase names: %w", err)
	}

	rotateFields := LogFields{
		"volume":                       volumeID,
		"current-luks-passphrase-name": prevName,
		"new-luks-passphrase-name":     currentName,
	}
	Logc(ctx).WithFields(rotateFields).Info("Rotating LUKS passphrase.")
	if err := s.crypt.ChangeKey(ctx, devicePath, volumeID, prevVal, currentValue); err != nil {
		Logc(ctx).WithFields(rotateFields).WithError(err).Errorf("Failed to rotate LUKS passphrase.")
		return fmt.Errorf("could not rotate LUKS passphrase: %w", translateError(err))
	}
	Logc(ctx).WithFields(rotateFields).Info("Rotated LUKS passphrase.")

	if err = s.helper.record(ctx, volumeID, []string{currentName}); err != nil {
		Logc(ctx).WithFields(LogFields{
			"volume":               volumeID,
			"luks-passphrase-name": currentName,
		}).WithError(err).Warn("Could not record current LUKS passphrase name after rotation.")
	}
	return nil
}

func (s *service) withLock(ctx context.Context, volInfo VolumeInfo, fn func(ctx context.Context) error) error {
	if volInfo.Access != config.ReadWriteMany {
		return fn(ctx)
	}

	locker, err := s.helper.locker(ctx, volInfo.Name)
	if err != nil {
		return fmt.Errorf("could not get LUKS lock for volume %s: %w", volInfo.Name, err)
	}
	return locker.WithLock(ctx, fn)
}

func (s *service) releaseLock(ctx context.Context, volInfo VolumeInfo) error {
	if volInfo.Access != config.ReadWriteMany {
		return nil
	}

	locker, err := s.helper.locker(ctx, volInfo.Name)
	if err != nil {
		return fmt.Errorf("could not get LUKS lock for volume %s: %w", volInfo.Name, err)
	}
	return locker.Release(ctx)
}

// resolveMapper returns the dm info of the volume's open LUKS mapper. A non-empty dmUUID is the mapper's identity
// and is never substituted; only when it is empty is the mapper named from volInfo.UUID used. It returns a
// NotFoundError when no mapper is found or there is nothing to look it up by.
func (s *service) resolveMapper(ctx context.Context, volInfo VolumeInfo, dmUUID string) (*block.DMDevice, error) {
	var (
		dev *Device
		err error
	)
	switch {
	case dmUUID != "":
		dev, err = s.DeviceByUUID(ctx, dmUUID)
	case volInfo.UUID != "":
		dev, err = s.DeviceByInternalID(ctx, volInfo.UUID)
	default:
		return nil, errors.NotFoundError("no dm UUID or internal ID supplied to find the LUKS device for volume %s", volInfo.Name)
	}
	if err != nil {
		return nil, err
	}
	return dev.node, nil
}

// ensureFormat ensures the devicePath has a LUKS header.
// It assumes the caller has already checked if the devicePath is already LUKS formatted.
//
// If the leading bytes of devicePath are not all zeros, it returns an error and never modifies the device.
func (s *service) ensureFormat(
	ctx context.Context, volumeID, devicePath string, current Secret, opts FormatOptions,
) error {
	fields := LogFields{"devicePath": devicePath}
	Logc(ctx).WithFields(fields).Trace(">>>> luks.ensureFormat")
	defer Logc(ctx).WithFields(fields).Trace("<<<< luks.ensureFormat")

	// A new device is always formatted with the current passphrase.
	// The previous one is only ever used to open or rotate an existing device.
	// Validate cheap inputs before any device I/O; EnsureDevice also validates before the lock.
	if err := current.Validate(); err != nil {
		return err
	}
	if err := s.requireEmpty(ctx, devicePath); err != nil {
		if errors.Is(err, errDeviceNotEmpty) {
			return fmt.Errorf("could not LUKS format device %s: %w", devicePath, err)
		}
		return fmt.Errorf("could not verify device %s is empty: %w", devicePath, err)
	}
	passphrase, passphraseName := current.PassphraseValue(), current.PassphraseName()

	// Record the current passphrase name before formatting, so the recorded names include one that opens the device.
	if err := s.helper.record(ctx, volumeID, []string{passphraseName}); err != nil {
		return fmt.Errorf("could not record LUKS passphrase name before format: %w", err)
	}

	Logc(ctx).WithField("device", devicePath).Debug("Formatting LUKS device.")
	if _, err := s.formatDevice(ctx, devicePath, passphrase, opts); err != nil {
		Logc(ctx).WithError(err).Debug("Failed to format LUKS device. Clearing partial formatting.")

		// requireEmpty proved the device was empty, so wipe any partial header to keep the next attempt possible.
		// Use a context that survives the caller's deadline so the cleanup can still run.
		cleanupCtx := context.WithoutCancel(ctx)
		wipeFmtOpts := block.DataOptions{
			BlockSize:  block.ProbeBlockSize,
			BlockCount: block.EmptyCheckBlockCount,
			Force:      true,
		}
		if zeroErr := s.block.Zero(cleanupCtx, devicePath, wipeFmtOpts); zeroErr != nil {
			Logc(ctx).WithError(zeroErr).Error("Failed to clear LUKS format. Format retries may fail.")
		}
		return fmt.Errorf("could not LUKS format device %s: %w", devicePath, err)
	}

	Logc(ctx).WithField("device", devicePath).Debug("Device is LUKS formatted.")
	return nil
}

// requireEmpty returns nil if the leading 2 MiB of devicePath are all zeros.
// Any non-zero byte (a filesystem, stale data, a foreign header) is refused;
// the device is never wiped here.
func (s *service) requireEmpty(ctx context.Context, devicePath string) error {
	buf, err := s.block.Read(ctx, devicePath, block.DataOptions{
		BlockSize:  block.ProbeBlockSize,
		BlockCount: block.EmptyCheckBlockCount,
	})
	if err != nil {
		return err
	}
	if len(buf) != block.EmptyCheckSize {
		return fmt.Errorf("short read: got %d of %d bytes", len(buf), block.EmptyCheckSize)
	}
	for _, b := range buf {
		if b != 0 {
			Logc(ctx).WithField("device", devicePath).Error("device contains non-zero values")
			return errDeviceNotEmpty
		}
	}
	return nil
}

func (s *service) formatDevice(ctx context.Context, devicePath, passphrase string, opts cryptsetup.FormatOptions) (string, error) {
	Logc(ctx).WithField("rawDevicePath", devicePath).Trace(">>>> luks.formatDevice")
	defer Logc(ctx).WithField("rawDevicePath", devicePath).Trace("<<<< luks.formatDevice")

	out, err := s.crypt.Format(ctx, devicePath, passphrase, opts)
	if err != nil {
		return out, translateError(err)
	}
	if isLUKS, err := s.isDeviceLUKS(ctx, devicePath); err != nil {
		return out, fmt.Errorf("verify header: %w", err)
	} else if !isLUKS {
		return out, errors.New("no LUKS header after format")
	}
	return out, nil
}

func (s *service) isDeviceLUKS(ctx context.Context, devicePath string) (bool, error) {
	fields := LogFields{"device": devicePath}
	Logc(ctx).WithFields(fields).Debug("Checking if device is a LUKS device.")
	if err := s.crypt.IsLUKS(ctx, devicePath); err != nil {
		if cryptsetup.IsNotLUKSDeviceError(err) {
			Logc(ctx).WithFields(fields).WithError(err).Info("Device is not a LUKS device.")
			return false, nil
		}
		return false, translateError(err)
	}
	Logc(ctx).WithFields(fields).Debug("Device is a LUKS device.")
	return true, nil
}

// ensureOpen activates the LUKS mapper, trying each secret in order.
// Idempotent: no-ops if the mapper is already active.
// Non-auth errors abort immediately; auth errors advance to the next secret.
func (s *service) ensureOpen(
	ctx context.Context, devicePath, mapperName string, opts OpenOptions, secrets ...Secret,
) error {
	fields := LogFields{"devicePath": devicePath, "mapperName": mapperName}
	Logc(ctx).WithFields(fields).Trace(">>>> luks.ensureOpen")
	defer Logc(ctx).WithFields(fields).Trace("<<<< luks.ensureOpen")

	isOpen, err := s.isDeviceOpen(ctx, mapperName)
	if err != nil {
		return fmt.Errorf("could not check if LUKS mapper %s is open: %w", mapperName, err)
	}
	if isOpen {
		Logc(ctx).WithFields(fields).Debug("LUKS device is already open.")
		return nil
	}
	Logc(ctx).WithFields(fields).Debug("LUKS device is not open.")

	if len(secrets) == 0 {
		return fmt.Errorf("no secrets provided to open LUKS device")
	}

	// Deduplicate secrets by passphrase content so we don't retry the same value.
	type checkSum [32]byte
	seen := make(map[checkSum]struct{})
	for _, secret := range secrets {
		name := secret.PassphraseName()
		phrase := secret.PassphraseValue()
		if phrase == "" {
			continue
		}
		sum := sha256.Sum256([]byte(phrase))
		if _, ok := seen[sum]; ok {
			continue
		}
		seen[sum] = struct{}{}

		if err := s.openDevice(ctx, devicePath, mapperName, phrase, opts); err != nil {
			if !errors.IsAuthError(err) {
				return fmt.Errorf("could not open LUKS device %s: %w", mapperName, err)
			}

			Logc(ctx).WithFields(fields).WithField(
				"luks-passphrase-name", name,
			).WithError(err).Warn("Passphrase rejected; trying next.")
			continue
		}
		Logc(ctx).WithFields(fields).Info("Opened encrypted volume.")
		return nil
	}

	return errors.AuthError("could not open LUKS device; no valid passphrase for LUKS mapper '%s'", mapperName)
}

func (s *service) isDeviceOpen(ctx context.Context, mapperName string) (bool, error) {
	if _, err := s.crypt.Status(ctx, mapperName); err != nil {
		if cryptsetup.IsDeviceNotActiveError(err) {
			return false, nil
		}
		return false, translateError(err)
	}
	return true, nil
}

func (s *service) openDevice(ctx context.Context, devicePath, mapperName, passphrase string, opts cryptsetup.OpenOptions) error {
	Logc(ctx).WithFields(LogFields{"device": devicePath, "luksDeviceName": mapperName}).Debug("Opening LUKS device.")
	if err := s.crypt.Open(ctx, devicePath, mapperName, passphrase, opts); err != nil {
		if cryptsetup.IsIncorrectPassphraseError(err) {
			return errors.AuthError("LUKS passphrase rejected for %s", mapperName)
		}

		// Idempotent: ensureOpen pre-checks isDeviceOpen, but a concurrent
		// caller (or udev) can win the race and create the mapper between
		// the check and our open. A busy error is success only if the mapper is now open.
		if cryptsetup.IsBusyDeviceError(err) {
			if isOpen, statusErr := s.isDeviceOpen(ctx, mapperName); statusErr == nil && isOpen {
				Logc(ctx).WithField("mapperName", mapperName).Debug(
					"LUKS mapper appeared between status check and open; treating as already open.")
				return nil
			}
		}
		return translateError(err)
	}
	return nil
}

func (s *service) testPassphrase(ctx context.Context, devicePath, mapperName string, passphrase string) (bool, error) {
	if err := s.crypt.TestPassphrase(ctx, devicePath, mapperName, passphrase); err != nil {
		if cryptsetup.IsIncorrectPassphraseError(err) {
			return false, nil
		}
		return false, translateError(err)
	}
	return true, nil
}

// waitForDevice waits for the host to populate the LUKS Device.
// Transient errors due to async propagation on the host are logged, but not returned.
// If no Device is found within the context deadline, an error is returned.
func (s *service) waitForDevice(ctx context.Context, devicePath, mapperName string) (*Device, error) {
	fields := LogFields{"devicePath": devicePath, "mapperName": mapperName}
	Logc(ctx).WithFields(fields).Trace(">>>> luks.waitForDevice")
	defer Logc(ctx).WithFields(fields).Trace("<<<< luks.waitForDevice")

	// First check immediately for the device. If we can find it now, return early.
	var dev *Device
	if dev = s.resolveDevice(ctx, mapperName); dev != nil {
		return dev, nil
	}
	Logc(ctx).WithFields(fields).Debug("LUKS device not yet available; polling for the host to create it.")

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ensureMapTimeout)
		defer cancel()
	}
	ticker := time.NewTicker(ensureMapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("could not resolve LUKS device %s: %w", mapperName, ctx.Err())
		case <-ticker.C:
			if dev = s.resolveDevice(ctx, mapperName); dev != nil {
				Logc(ctx).WithField("device", dev.Name()).Debug("LUKS device appeared after polling.")
				return dev, nil
			}
		}
	}
}

// resolveDevice returns the *Device for the LUKS mapper named mapperName, or
// nil if no matching dm-* entry exists yet.
//
// We look the device up by mapper name (dm/name) rather than by walking the
// raw device's holders/ directory. udev populates holders/ lazily after
// cryptsetup open returns, so a holders walk can race the kernel and return
// an empty list for several seconds; dm/name is written atomically when the
// kernel creates the mapper, so this lookup is race-free.
//
// The returned device must be a CRYPT-LUKS2 dm device (defense in depth — we
// own the mapper namespace, so this should always be true when the lookup
// succeeds).
func (s *service) resolveDevice(ctx context.Context, mapperName string) *Device {
	fields := LogFields{"mapperName": mapperName}
	Logc(ctx).WithFields(fields).Trace(">>>> luks.resolveDevice")
	defer Logc(ctx).WithFields(fields).Trace("<<<< luks.resolveDevice")

	dev, err := s.block.DeviceByDMName(ctx, mapperName)
	if err != nil {
		if block.IsDeviceNotFoundError(err) {
			return nil
		}
		Logc(ctx).WithFields(fields).WithError(err).Warn("Failed to look up LUKS mapper.")
		return nil
	}

	dmInfo := dev.DMInfo()
	if dmInfo == nil || !dmInfo.IsCrypt() {
		Logc(ctx).WithFields(fields).Warn("Device with LUKS mapper name is not a crypt device.")
		return nil
	}

	Logc(ctx).WithFields(LogFields{
		"deviceName": dev.Name(),
		"devicePath": dev.Path(),
		"mapperName": dmInfo.Name(),
		"mapperPath": block.MapperPath(dmInfo.Name()),
	}).Info("Found LUKS device.")
	return newDevice(dev, dmInfo)
}

func (s *service) ensureClose(ctx context.Context, mapperName, mapperUUID string) error {
	fields := LogFields{"mapperName": mapperName, "dmUUID": mapperUUID}
	Logc(ctx).WithFields(fields).Trace(">>>> luks.ensureClose")
	defer Logc(ctx).WithFields(fields).Trace("<<<< luks.ensureClose")

	if err := s.waitForClose(ctx, mapperName, mapperUUID); err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Warn("Failed to close LUKS device.")
		return err
	}
	return nil
}

func (s *service) waitForClose(ctx context.Context, mapperName, mapperUUID string) error {
	fields := LogFields{"mapperName": mapperName, "dmUUID": mapperUUID}
	Logc(ctx).WithFields(fields).Trace(">>>> luks.waitForClose")
	defer Logc(ctx).WithFields(fields).Trace("<<<< luks.waitForClose")

	err := s.tryClose(ctx, mapperName, mapperUUID)
	if err == nil {
		return nil
	}
	if !errors.IsBusyDeviceError(err) {
		return err
	}
	Logc(ctx).WithFields(fields).Debug("LUKS device still busy; waiting for host to release it.")

	// Cryptsetup LUKS devices may hang on flush.
	// Always set a budget to avoid consuming the entire parent context budget.
	// A shorter parent deadline still wins via nested WithTimeout.
	ctx, cancel := context.WithTimeout(ctx, s.closeTimeout)
	defer cancel()
	ticker := time.NewTicker(closeMapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for close: %w", err)
		case <-ticker.C:
			err = s.tryClose(ctx, mapperName, mapperUUID)
			if err == nil {
				Logc(ctx).WithFields(fields).Debug("LUKS device closed after polling.")
				return nil
			}
			if !errors.IsBusyDeviceError(err) {
				return err
			}
		}
	}
}

func (s *service) tryClose(ctx context.Context, mapperName, mapperUUID string) error {
	fields := LogFields{"mapperName": mapperName, "dmUUID": mapperUUID}
	Logc(ctx).WithFields(fields).Trace(">>>> luks.tryClose")
	defer Logc(ctx).WithFields(fields).Trace("<<<< luks.tryClose")

	if _, err := s.block.DeviceByDMUUID(ctx, mapperUUID); err != nil {
		if block.IsDeviceNotFoundError(err) {
			Logc(ctx).WithFields(fields).Debug("LUKS device not found; skipping close.")
			return nil
		}
		return err
	}
	return s.closeDevice(ctx, mapperName)
}

func (s *service) closeDevice(ctx context.Context, mapperName string) error {
	if err := s.crypt.Close(ctx, mapperName); err != nil {
		// Idempotent: a device that's already gone is a successful close.
		if cryptsetup.IsDeviceNotActiveError(err) {
			return nil
		}
		return translateError(err)
	}
	return nil
}

func (s *service) resizeDevice(ctx context.Context, mapperName, passphrase string) error {
	if err := s.crypt.Resize(ctx, mapperName, passphrase); err != nil {
		if cryptsetup.IsIncorrectPassphraseError(err) {
			return errors.IncorrectLUKSPassphraseError("no key available with this passphrase; %v", err)
		}
		return fmt.Errorf("could not resize LUKS device %s: %w", mapperName, translateError(err))
	}
	return nil
}

// constructMapperName builds the LUKS mapper name from the supplied internal name and
// a constant luks device name prefix.
//
// The mapper name ALWAYS wants an internal UUID of the volume, NOT the name.
func constructMapperName(internalID string) string {
	return defaultMapperNamePrefix + internalID
}

// translateError translates cryptsetup adapter errors into Trident errors so
// upstream callers (drivers) can switch on stable Trident error types instead
// of cryptsetup adapter types.
func translateError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case cryptsetup.IsIncorrectPassphraseError(err):
		return errors.AuthError(err.Error())
	case cryptsetup.IsDeviceNotActiveError(err):
		return errors.NotFoundError(err.Error())
	case cryptsetup.IsBusyDeviceError(err):
		return errors.BusyDeviceError(err.Error())
	case cryptsetup.IsOOMError(err):
		return errors.ResourceExhaustedError(err)
	}
	return err
}
