// Copyright 2026 NetApp, Inc. All Rights Reserved.

package multipath

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockexec "github.com/netapp/trident/mocks/mock_utils/mock_exec"
	tridentexec "github.com/netapp/trident/utils/exec"
)

type fakeExitError struct {
	code int
	msg  string
}

func (e *fakeExitError) Error() string { return e.msg }
func (e *fakeExitError) ExitCode() int { return e.code }

func newTestAdapter(cmd *mockexec.MockCommand) Adapter {
	return New(cmd)
}

func TestConfig_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	configOutput := "defaults {\n\tfind_multipaths no\n}\n"
	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipathd", configTimeout, false, "show", "config",
	).Return([]byte(configOutput), nil)

	a := newTestAdapter(cmd)
	out, err := a.Config(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, configOutput, out)
}

func TestConfig_ExitError(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipathd", configTimeout, false, "show", "config",
	).Return([]byte("daemon not running"), &fakeExitError{code: 1, msg: "exit status 1"})

	a := newTestAdapter(cmd)
	_, err := a.Config(context.Background())

	var exitErr tridentexec.ExitError
	assert.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 1, exitErr.ExitCode())
}

func TestConfig_NonExitError(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipathd", configTimeout, false, "show", "config",
	).Return(nil, fmt.Errorf("multipathd not running"))

	a := newTestAdapter(cmd)
	_, err := a.Config(context.Background())
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "multipath command failed:")
}

func TestFlush_EmptyDevicePath(t *testing.T) {
	ctrl := gomock.NewController(t)
	a := newTestAdapter(mockexec.NewMockCommand(ctrl))

	_, err := a.Flush(context.Background(), "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "empty multipath map id")
}

func TestCheck_EmptyDevicePath(t *testing.T) {
	ctrl := gomock.NewController(t)
	a := newTestAdapter(mockexec.NewMockCommand(ctrl))

	err := a.Check(context.Background(), "")
	assert.Error(t, err)
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name         string
		out          string
		err          error
		wantErr      bool
		wantNoUsable bool
	}{
		{"usable", "", nil, false, false},
		{"no usable paths", "/dev/dm-0: no usable paths found", &fakeExitError{code: 1, msg: "exit status 1"}, true, true},
		{"no usable paths mixed case", "No Usable Paths Found", &fakeExitError{code: 1, msg: "exit status 1"}, true, true},
		{"other failure", "dm device not found", &fakeExitError{code: 1, msg: "exit status 1"}, true, false},
		{"failure without output", "", &fakeExitError{code: 1, msg: "exit status 1"}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cmd := mockexec.NewMockCommand(ctrl)
			cmd.EXPECT().ExecuteWithTimeout(
				gomock.Any(), "multipath", checkTimeout, true, "-C", "/dev/dm-0",
			).Return([]byte(tt.out), tt.err)

			err := newTestAdapter(cmd).Check(context.Background(), "/dev/dm-0")
			assert.Equal(t, tt.wantErr, err != nil)
			assert.Equal(t, tt.wantNoUsable, IsNoUsablePathsError(err))
		})
	}
}

func TestFlush_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipath", flushTimeout, true, "-f", "/dev/dm-0",
	).Return([]byte(""), nil)

	a := newTestAdapter(cmd)
	out, err := a.Flush(context.Background(), "/dev/dm-0")
	assert.NoError(t, err)
	assert.Equal(t, "", out)
}

func TestFlush_DeviceAlreadyGone(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	output := "'/dev/dm-0' is not a valid argument"
	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipath", flushTimeout, true, "-f", "/dev/dm-0",
	).Return([]byte(output), &fakeExitError{code: 1, msg: "exit status 1"})

	a := newTestAdapter(cmd)
	_, err := a.Flush(context.Background(), "/dev/dm-0")
	assert.True(t, IsFlushDeviceAlreadyGoneError(err))
}

func TestFlush_DeviceInUse(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	output := "map in use"
	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipath", flushTimeout, true, "-f", "/dev/dm-0",
	).Return([]byte(output), &fakeExitError{code: 5, msg: "exit status 5"})

	a := newTestAdapter(cmd)
	_, err := a.Flush(context.Background(), "/dev/dm-0")
	assert.True(t, IsFlushDeviceInUseError(err))
	assert.False(t, IsFlushDeviceAlreadyGoneError(err))
}

func TestFlush_GenericExitError(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipath", flushTimeout, true, "-f", "/dev/dm-0",
	).Return([]byte("something unexpected"), &fakeExitError{code: 5, msg: "exit status 5"})

	a := newTestAdapter(cmd)
	_, err := a.Flush(context.Background(), "/dev/dm-0")

	var exitErr tridentexec.ExitError
	assert.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 5, exitErr.ExitCode())
	assert.False(t, IsFlushDeviceInUseError(err))
	assert.False(t, IsFlushDeviceAlreadyGoneError(err))
}

func TestFlush_NonExitError(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipath", flushTimeout, true, "-f", "/dev/dm-0",
	).Return(nil, fmt.Errorf("context deadline exceeded"))

	a := newTestAdapter(cmd)
	_, err := a.Flush(context.Background(), "/dev/dm-0")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "multipath command failed:")
}

func TestValidateKCommandName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"ok alias", "mpathA", false},
		{"ok path", "sdb", false},
		{"ok wwid", "3600a098038314c352f584a4669592d30", false},
		{"ok hyphen underscore", "mpath_a-1", false},
		{"empty", "", true},
		{"space", "mpath A", true},
		{"leading space", " mpathA", true},
		{"tab", "mpathA\tB", true},
		{"newline", "mpathA\n", true},
		{"semicolon", "mpathA;show", true},
		{"pipe", "mpathA|x", true},
		{"quote", `mpathA"x`, true},
		{"slash", "mpathA/x", true},
		{"dev path", "/dev/sda", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateKCommandName(tt.input)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestResize_EmptyMapperName(t *testing.T) {
	ctrl := gomock.NewController(t)
	a := newTestAdapter(mockexec.NewMockCommand(ctrl))

	err := a.Resize(context.Background(), "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "mapper device name is required")
}

func TestResize_RejectsInvalidMapperName(t *testing.T) {
	ctrl := gomock.NewController(t)
	// No ExecuteWithTimeout expectation: invalid names must not reach multipathd.
	a := newTestAdapter(mockexec.NewMockCommand(ctrl))

	err := a.Resize(context.Background(), "mpath A")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a single token")
}

func TestResize_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipathd", resizeTimeout, true, "-kresize map mpathA",
	).Return([]byte("ok"), nil)

	a := newTestAdapter(cmd)
	err := a.Resize(context.Background(), "mpathA")
	assert.NoError(t, err)
}

func TestResize_ExitError(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipathd", resizeTimeout, true, "-kresize map mpathA",
	).Return([]byte("resize failed"), &fakeExitError{code: 1, msg: "exit status 1"})

	a := newTestAdapter(cmd)
	err := a.Resize(context.Background(), "mpathA")

	var exitErr tridentexec.ExitError
	assert.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 1, exitErr.ExitCode())
}

func TestResize_NonExitError(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipathd", resizeTimeout, true, "-kresize map mpathA",
	).Return(nil, fmt.Errorf("timed out"))

	a := newTestAdapter(cmd)
	err := a.Resize(context.Background(), "mpathA")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "multipath command failed:")
}

func TestFailPath_EmptyBlockDevice(t *testing.T) {
	ctrl := gomock.NewController(t)
	a := newTestAdapter(mockexec.NewMockCommand(ctrl))

	err := a.FailPath(context.Background(), "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "block device name is required")
}

func TestFailPath_RejectsInvalidDeviceName(t *testing.T) {
	ctrl := gomock.NewController(t)
	a := newTestAdapter(mockexec.NewMockCommand(ctrl))

	err := a.FailPath(context.Background(), "sd b;show")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a single token")
}

func TestFailPath_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipathd", failTimeout, true, "-kfail path sdb",
	).Return([]byte("ok"), nil)

	a := newTestAdapter(cmd)
	assert.NoError(t, a.FailPath(context.Background(), "sdb"))
}

func TestFailPath_NonExitError(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	cmd.EXPECT().ExecuteWithTimeout(
		gomock.Any(), "multipathd", failTimeout, true, "-kfail path sdb",
	).Return(nil, fmt.Errorf("timed out"))

	a := newTestAdapter(cmd)
	err := a.FailPath(context.Background(), "sdb")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "multipath command failed:")
}

func TestTimeoutConstants(t *testing.T) {
	assert.Equal(t, 5*time.Second, configTimeout)
	assert.Equal(t, 15*time.Second, flushTimeout)
	assert.Equal(t, 10*time.Second, resizeTimeout)
	assert.Equal(t, 5*time.Second, failTimeout)
}

func TestRemoveDevice_EmptyDevicePath(t *testing.T) {
	ctrl := gomock.NewController(t)
	a := newTestAdapter(mockexec.NewMockCommand(ctrl))

	err := a.RemoveDevice(context.Background(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty device path")
}

func TestRemoveDevice(t *testing.T) {
	execErr := &fakeExitError{code: 1, msg: "exit status 1"}
	tests := []struct {
		name    string
		out     []byte
		err     error
		wantErr bool
		wantMsg []string
	}{
		{"success", nil, nil, false, nil},
		{"success with output", []byte("ok"), nil, false, nil},
		{"device does not exist", []byte("device does not exist"), execErr, false, nil},
		{"device does not exist mixed case", []byte("  Device Does Not Exist\n"), execErr, false, nil},
		{
			"other failure with output", []byte("  Device Busy\n"), execErr, true,
			[]string{"'dmsetup remove mpatha' failed", "exit status 1", "(output: device busy)"},
		},
		{
			"failure without output", nil, errors.New("timed out"), true,
			[]string{"'dmsetup remove mpatha' failed", "timed out", "(output: )"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cmd := mockexec.NewMockCommand(ctrl)
			cmd.EXPECT().ExecuteWithTimeout(
				gomock.Any(), "dmsetup", removeDeviceTimeout, true, "remove", "mpatha",
			).Return(tt.out, tt.err)

			err := newTestAdapter(cmd).RemoveDevice(context.Background(), "mpatha")
			if !tt.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, m := range tt.wantMsg {
				assert.Contains(t, err.Error(), m)
			}
		})
	}
}

func TestParseExecError(t *testing.T) {
	base := &fakeExitError{code: 1, msg: "exit status 1"}
	tests := []struct {
		name       string
		out        []byte
		wantClass  func(error) bool
		wantPrefix string
		wantIs     bool
	}{
		{"output classified no usable paths", []byte("no usable paths found"), IsNoUsablePathsError, "", true},
		{"output classified in use", []byte("in use"), IsFlushDeviceInUseError, "", true},
		{"output classified gone", []byte("is not a valid argument"), IsFlushDeviceAlreadyGoneError, "", true},
		{"output unclassified returns raw error", []byte("other"), nil, "exit status 1", true},
		{"no output wraps error", nil, nil, "multipath command failed: exit status 1", true},
		{"empty output wraps error", []byte{}, nil, "multipath command failed: exit status 1", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := parseExecError(tt.out, base)
			require.Error(t, err)
			assert.Equal(t, tt.wantIs, errors.Is(err, base))
			if tt.wantClass != nil {
				assert.True(t, tt.wantClass(err))
			}
			if tt.wantPrefix != "" {
				assert.Equal(t, tt.wantPrefix, err.Error())
			}
		})
	}
}

func TestRemoveDeviceTimeoutConstant(t *testing.T) {
	assert.Equal(t, 10, int(removeDeviceTimeout.Seconds()))
}
