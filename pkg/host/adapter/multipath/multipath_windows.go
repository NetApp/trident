// Copyright 2026 NetApp, Inc. All Rights Reserved.

package multipath

import (
	"context"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/errors"
)

func (a *adapter) Config(ctx context.Context) (string, error) {
	Logc(ctx).Trace(">>>> multipath_windows.Config")
	defer Logc(ctx).Trace("<<<< multipath_windows.Config")
	return "", errors.UnsupportedError("multipath is not supported on windows")
}

func (a *adapter) Flush(ctx context.Context, _ string) (string, error) {
	Logc(ctx).Trace(">>>> multipath_windows.Flush")
	defer Logc(ctx).Trace("<<<< multipath_windows.Flush")
	return "", errors.UnsupportedError("multipath is not supported on windows")
}

func (a *adapter) Check(ctx context.Context, _ string) error {
	Logc(ctx).Trace(">>>> multipath_windows.Check")
	defer Logc(ctx).Trace("<<<< multipath_windows.Check")
	return errors.UnsupportedError("multipath is not supported on windows")
}

func (a *adapter) Resize(ctx context.Context, _ string) error {
	Logc(ctx).Trace(">>>> multipath_windows.Resize")
	defer Logc(ctx).Trace("<<<< multipath_windows.Resize")
	return errors.UnsupportedError("multipath is not supported on windows")
}

func (a *adapter) FailPath(ctx context.Context, _ string) error {
	Logc(ctx).Trace(">>>> multipath_windows.FailPath")
	defer Logc(ctx).Trace("<<<< multipath_windows.FailPath")
	return errors.UnsupportedError("multipath is not supported on windows")
}

func (a *adapter) RemoveDevice(ctx context.Context, _ string) error {
	Logc(ctx).Trace(">>>> multipath_windows.RemoveDevice")
	defer Logc(ctx).Trace("<<<< multipath_windows.RemoveDevice")
	return errors.UnsupportedError("multipath is not supported on windows")
}
