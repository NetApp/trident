// Copyright 2026 NetApp, Inc. All Rights Reserved.

package rhel

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/internal/nodeprep/systemmanager/systemctl"
	"github.com/netapp/trident/mocks/mock_utils/mock_exec"
)

func TestRHEL_EnableIscsiServices_UsesDefaultCommandTimeout(t *testing.T) {
	const timeout = 60 * time.Second
	const activeStateActive = "ActiveState=active\n"

	ctrl := gomock.NewController(t)
	command := mock_exec.NewMockCommand(ctrl)
	gomock.InOrder(
		command.EXPECT().ExecuteWithTimeout(gomock.Any(), "systemctl", timeout, systemctl.DefaultLogCommandOutput,
			"enable", "--now", ServiceIscsid).Return(nil, nil),
		command.EXPECT().ExecuteWithTimeout(gomock.Any(), "systemctl", timeout, systemctl.DefaultLogCommandOutput,
			"show", ServiceIscsid, "--property=ActiveState").Return([]byte(activeStateActive), nil),
		command.EXPECT().ExecuteWithTimeout(gomock.Any(), "systemctl", timeout, systemctl.DefaultLogCommandOutput,
			"enable", "--now", ServiceMultipathd).Return(nil, nil),
		command.EXPECT().ExecuteWithTimeout(gomock.Any(), "systemctl", timeout, systemctl.DefaultLogCommandOutput,
			"show", ServiceMultipathd, "--property=ActiveState").Return([]byte(activeStateActive), nil),
	)

	client := NewDetailed(systemctl.NewSystemctlDetailed(command, systemctl.DefaultCommandTimeout, systemctl.DefaultLogCommandOutput))
	assert.NoError(t, client.EnableIscsiServices(context.Background()))
}
