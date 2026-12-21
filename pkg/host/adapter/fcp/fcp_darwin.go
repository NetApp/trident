// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/errors"
)

func (a *adapter) RemotePorts(ctx context.Context) ([]*RemotePort, error) {
	Logc(ctx).Trace(">>>> fcp_darwin.RemotePorts")
	defer Logc(ctx).Trace("<<<< fcp_darwin.RemotePorts")
	return nil, errors.UnsupportedError("fcp is not supported on darwin")
}

func (a *adapter) RemotePortsByWWNN(ctx context.Context, _ string) ([]*RemotePort, error) {
	Logc(ctx).Trace(">>>> fcp_darwin.RemotePortsByWWNN")
	defer Logc(ctx).Trace("<<<< fcp_darwin.RemotePortsByWWNN")
	return nil, errors.UnsupportedError("fcp is not supported on darwin")
}

func (a *adapter) InitiatorPortNames(ctx context.Context) (map[string]string, error) {
	Logc(ctx).Trace(">>>> fcp_darwin.InitiatorPortNames")
	defer Logc(ctx).Trace("<<<< fcp_darwin.InitiatorPortNames")
	return nil, errors.UnsupportedError("fcp is not supported on darwin")
}
