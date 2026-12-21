// Copyright 2026 NetApp, Inc. All Rights Reserved.

package multipath

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/errors"
)

const (
	multipathCLI = "multipath"
	multipathDMN = "multipathd"
	dmsetupCLI   = "dmsetup"

	configTimeout       = 5 * time.Second
	flushTimeout        = 15 * time.Second
	checkTimeout        = 5 * time.Second
	resizeTimeout       = 10 * time.Second
	failTimeout         = 5 * time.Second
	removeDeviceTimeout = 10 * time.Second
)

func parseExecError(out []byte, err error) error {
	if len(out) > 0 {
		return classifyError(out, err)
	}
	return fmt.Errorf("multipath command failed: %w", err)
}

// validateKCommandName rejects empty names and names that are not a single token.
// Resize/FailPath interpolate the name into one multipathd -k argv entry
// ("-kresize map <name>" / "-kfail path <name>"); spaces or other separators
// would be parsed as extra multipathd command words.
func validateKCommandName(name string) error {
	if name == "" {
		return fmt.Errorf("empty multipathd -k name")
	}
	for _, r := range name {
		if unicode.IsSpace(r) || r == '"' || r == '\'' || r == '`' ||
			r == ';' || r == '&' || r == '|' || r == '<' || r == '>' || r == '\\' || r == '/' {
			return fmt.Errorf("invalid multipathd -k name %q: must be a single token", name)
		}
	}
	return nil
}

func (a *adapter) Config(ctx context.Context) (string, error) {
	Logc(ctx).Trace(">>>> multipath_linux.Config")
	defer Logc(ctx).Trace("<<<< multipath_linux.Config")

	out, err := a.cmd.ExecuteWithTimeout(ctx, multipathDMN, configTimeout, false, "show", "config")
	if err != nil {
		return "", parseExecError(out, err)
	}

	return string(out), nil
}

func (a *adapter) Flush(ctx context.Context, mapID string) (string, error) {
	Logc(ctx).WithField("mapID", mapID).Trace(">>>> multipath_linux.Flush")
	defer Logc(ctx).WithField("mapID", mapID).Trace("<<<< multipath_linux.Flush")

	if mapID == "" {
		return "", errors.New("empty multipath map id")
	}

	out, err := a.cmd.ExecuteWithTimeout(ctx, multipathCLI, flushTimeout, true, "-f", mapID)
	if err != nil {
		return "", parseExecError(out, err)
	}

	return string(out), nil
}

func (a *adapter) Check(ctx context.Context, devicePath string) error {
	Logc(ctx).WithField("devicePath", devicePath).Trace(">>>> multipath_linux.Check")
	defer Logc(ctx).WithField("devicePath", devicePath).Trace("<<<< multipath_linux.Check")

	if devicePath == "" {
		return errors.New("empty device path")
	}
	out, err := a.cmd.ExecuteWithTimeout(ctx, multipathCLI, checkTimeout, true, "-C", devicePath)
	if err != nil {
		return parseExecError(out, err)
	}
	return nil
}

func (a *adapter) Resize(ctx context.Context, mapperName string) error {
	Logc(ctx).WithField("mapperName", mapperName).Trace(">>>> multipathd_linux.Resize")
	defer Logc(ctx).WithField("mapperName", mapperName).Trace("<<<< multipathd_linux.Resize")

	if mapperName == "" {
		return errors.New("mapper device name is required")
	}
	if err := validateKCommandName(mapperName); err != nil {
		return err
	}

	// Use the single-command form of the multipathd CLI: -k<command>.
	// This must be a single argv entry so the shell doesn't split it into separate arguments.
	// "resize map <device>"
	cmd := "-kresize map %s"
	resizeMap := fmt.Sprintf(cmd, mapperName)
	out, err := a.cmd.ExecuteWithTimeout(ctx, multipathDMN, resizeTimeout, true, resizeMap)
	if err != nil {
		return parseExecError(out, err)
	}

	return nil
}

func (a *adapter) RemoveDevice(ctx context.Context, devicePath string) error {
	Logc(ctx).WithField("devicePath", devicePath).Trace(">>>> multipath_linux.RemoveDevice")
	defer Logc(ctx).WithField("devicePath", devicePath).Trace("<<<< multipath_linux.RemoveDevice")

	if devicePath == "" {
		return errors.New("empty device path")
	}

	out, err := a.cmd.ExecuteWithTimeout(ctx, dmsetupCLI, removeDeviceTimeout, true, "remove", devicePath)
	if err != nil {
		outStr := strings.ToLower(strings.TrimSpace(string(out)))
		if strings.Contains(outStr, "device does not exist") {
			Logc(ctx).WithField("devicePath", devicePath).Debug("Device already removed.")
			return nil
		}
		return fmt.Errorf("'dmsetup remove %s' failed: %v (output: %s)", devicePath, err, outStr)
	}

	return nil
}

func (a *adapter) FailPath(ctx context.Context, deviceName string) error {
	Logc(ctx).WithField("deviceName", deviceName).Trace(">>>> multipathd_linux.FailPath")
	defer Logc(ctx).WithField("deviceName", deviceName).Trace("<<<< multipathd_linux.FailPath")

	if deviceName == "" {
		return errors.New("block device name is required")
	}
	if err := validateKCommandName(deviceName); err != nil {
		return err
	}

	// Use the single-command form of the multipathd CLI: -k<command>.
	// This must be a single argv entry so the shell doesn't split it into separate arguments.
	// "fail path <device>"
	cmd := "-kfail path %s"
	failPath := fmt.Sprintf(cmd, deviceName)
	out, err := a.cmd.ExecuteWithTimeout(ctx, multipathDMN, failTimeout, true, failPath)
	if err != nil {
		return parseExecError(out, err)
	}

	return nil
}
