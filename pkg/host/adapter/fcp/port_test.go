// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
)

func TestParseRemotePortHost(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		host   int
		wantOK bool
	}{
		{"single digit host", "rport-3:0-1", 3, true},
		{"multi digit host", "rport-11:0-25", 11, true},
		{"nonzero channel", "rport-4:2-0", 4, true},
		{"not a remote port", "host11", 0, false},
		{"missing number", "rport-11:0", 0, false},
		{"non numeric host", "rport-x:0-1", 0, false},
		{"trailing text", "rport-11:0-1-extra", 0, false},
		{"empty", "", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, ok := parseRemotePortHost(tt.input)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.host, host)
		})
	}
}

func TestNormalizeWWN(t *testing.T) {
	const canonical = "500a09800000abcd"
	for _, in := range []string{
		"0x500a09800000abcd",
		"0x500a09800000abcd\n",
		"500a09800000abcd",
		"500A09800000ABCD",
		"50:0a:09:80:00:00:ab:cd",
		"  0x500A09800000ABCD  ",
	} {
		assert.Equal(t, canonical, normalizeWWN(in), in)
	}
}

func TestNormalizeWWN_LeadingZeros(t *testing.T) {
	// The kernel prints "0x%llx", which drops leading zeros.
	assert.Equal(t, normalizeWWN("0x0123456789abcdef"), normalizeWWN("0x123456789abcdef"))
	assert.Equal(t, normalizeWWN("01:23:45:67:89:ab:cd:ef"), normalizeWWN("0x123456789abcdef"))
}

func TestNormalizeWWN_Distinct(t *testing.T) {
	assert.NotEqual(t, normalizeWWN("0x500a09800000abcd"), normalizeWWN("0x500a09800000abce"))
}

func TestPortState_IsOnline(t *testing.T) {
	assert.True(t, PortState("Online").IsOnline())
	for _, s := range []PortState{"", "Offline", "Blocked", "Linkdown", "Marginal", "Not Present", "online"} {
		assert.False(t, s.IsOnline(), string(s))
	}
}

func TestNormalizeWWN_ZeroAndEmpty(t *testing.T) {
	// An all-zero name is a real value (the kernel prints 0x0 when a port's name is unknown)
	// and must stay distinct from "no name".
	assert.Equal(t, "0", normalizeWWN("0x0"))
	assert.Equal(t, "0", normalizeWWN("00:00:00:00:00:00:00:00"))
	assert.Equal(t, "", normalizeWWN(""))
	assert.Equal(t, "", normalizeWWN("0x"))
	assert.Equal(t, "", normalizeWWN("  "))
}

func TestNewRemotePort(t *testing.T) {
	tests := []struct {
		name   string
		port   string
		host   int
		target int
		wwnn   string
		state  PortState
	}{
		{"online", "rport-11:0-1", 11, 2, "0x500a09800000abcd", "Online"},
		{"unassigned target", "rport-3:0-0", 3, -1, "0x0", "Offline"},
		{"empty state", "rport-4:1-7", 4, 0, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewRemotePort(tt.port, tt.host, tt.target, tt.wwnn, tt.state)
			assert.Equal(t, tt.port, p.Name())
			assert.Equal(t, tt.host, p.Host())
			assert.Equal(t, tt.target, p.Target())
			assert.Equal(t, tt.wwnn, p.WWNN())
			assert.Equal(t, tt.state, p.State())
		})
	}
}

func TestWithChrootPrefixAndFilesystemOptions(t *testing.T) {
	a := &adapter{}
	WithChrootPrefix("/host")(a)
	assert.Equal(t, "/host", a.chrt)

	built := New(afero.NewMemMapFs(), WithChrootPrefix("/x")).(*adapter)
	assert.Equal(t, "/x", built.chrt)
	assert.NotNil(t, built.fs)
}
