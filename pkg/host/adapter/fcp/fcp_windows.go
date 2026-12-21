// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/errors"
)

func (a *adapter) RemotePorts(ctx context.Context) ([]*RemotePort, error) {
	Logc(ctx).Trace(">>>> fcp_windows.RemotePorts")
	defer Logc(ctx).Trace("<<<< fcp_windows.RemotePorts")
	return nil, errors.UnsupportedError("fcp is not supported on windows")
}

func (a *adapter) RemotePortsByWWNN(ctx context.Context, _ string) ([]*RemotePort, error) {
	Logc(ctx).Trace(">>>> fcp_windows.RemotePortsByWWNN")
	defer Logc(ctx).Trace("<<<< fcp_windows.RemotePortsByWWNN")
	return nil, errors.UnsupportedError("fcp is not supported on windows")
}

func (a *adapter) InitiatorPortNames(ctx context.Context) (map[string]string, error) {
	Logc(ctx).Trace(">>>> fcp_windows.InitiatorPortNames")
	defer Logc(ctx).Trace("<<<< fcp_windows.InitiatorPortNames")
	return nil, errors.UnsupportedError("fcp is not supported on windows")
}
