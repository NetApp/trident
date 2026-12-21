// Copyright 2026 NetApp, Inc. All Rights Reserved.

package multipath

import (
	"context"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/errors"
)

func (a *adapter) Config(ctx context.Context) (string, error) {
	Logc(ctx).Trace(">>>> multipath_darwin.Config")
	defer Logc(ctx).Trace("<<<< multipath_darwin.Config")
	return "", errors.UnsupportedError("multipath is not supported on darwin")
}

func (a *adapter) Flush(ctx context.Context, _ string) (string, error) {
	Logc(ctx).Trace(">>>> multipath_darwin.Flush")
	defer Logc(ctx).Trace("<<<< multipath_darwin.Flush")
	return "", errors.UnsupportedError("multipath is not supported on darwin")
}

func (a *adapter) Check(ctx context.Context, devicePath string) error {
	Logc(ctx).Trace(">>>> multipath_darwin.Check")
	defer Logc(ctx).Trace("<<<< multipath_darwin.Check")
	return errors.UnsupportedError("multipath is not supported on darwin")
}

func (a *adapter) Resize(ctx context.Context, _ string) error {
	Logc(ctx).Trace(">>>> multipath_darwin.Resize")
	defer Logc(ctx).Trace("<<<< multipath_darwin.Resize")
	return errors.UnsupportedError("multipath is not supported on darwin")
}

func (a *adapter) FailPath(ctx context.Context, _ string) error {
	Logc(ctx).Trace(">>>> multipath_darwin.FailPath")
	defer Logc(ctx).Trace("<<<< multipath_darwin.FailPath")
	return errors.UnsupportedError("multipath is not supported on darwin")
}

func (a *adapter) RemoveDevice(ctx context.Context, _ string) error {
	Logc(ctx).Trace(">>>> multipath_darwin.RemoveDevice")
	defer Logc(ctx).Trace("<<<< multipath_darwin.RemoveDevice")
	return errors.UnsupportedError("multipath is not supported on darwin")
}
