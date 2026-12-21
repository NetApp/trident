// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddressAccessors(t *testing.T) {
	a := NewAddressForTest(1, 2, 3, 4)
	assert.Equal(t, 1, a.Host())
	assert.Equal(t, 2, a.Channel())
	assert.Equal(t, 3, a.Target())
	assert.Equal(t, 4, a.LUN())
	assert.Equal(t, "1:2:3:4", a.String())
}

func TestAddressIsValid(t *testing.T) {
	tests := []struct {
		name string
		addr Address
		want bool
	}{
		{"all zero", Address{}, true},
		{"positive", Address{host: 1, channel: 2, target: 3, lun: 4}, true},
		{"negative host", Address{host: -1}, false},
		{"negative channel", Address{channel: -1}, false},
		{"negative target", Address{target: -1}, false},
		{"negative lun", Address{lun: -1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.addr.IsValid())
		})
	}
}

func TestParseAddress(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    Address
		wantErr bool
	}{
		{"valid", "6:0:1:2", Address{host: 6, channel: 0, target: 1, lun: 2}, false},
		{"multi digit", "11:2:33:444", Address{host: 11, channel: 2, target: 33, lun: 444}, false},
		{"too few parts", "1:2:3", Address{}, true},
		{"too many parts", "1:2:3:4:5", Address{}, true},
		{"empty", "", Address{}, true},
		{"non numeric host", "x:0:0:0", Address{}, true},
		{"non numeric channel", "0:x:0:0", Address{}, true},
		{"non numeric target", "0:0:x:0", Address{}, true},
		{"non numeric lun", "0:0:0:x", Address{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseAddress(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "invalid SCSI address")
				assert.Equal(t, Address{}, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
