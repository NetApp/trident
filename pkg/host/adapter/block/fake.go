// Copyright 2026 NetApp, Inc. All Rights Reserved.

//go:build linux

// NOTE on the build tag: this fake reuses the real adapter's sysfs path
// constructors (constructBlockPath, constructDeviceDMUUIDPath, ...) and its
// read parser (device(), slaves(), holders()), both of which live in
// block_linux.go today. That is why the fake — and any service test that
// embeds it for reads — is linux-only for now. Lifting this tag is exactly the
// design-doc §7 extraction: move the pure path constructors and afero→struct
// parsers into platform-neutral files, leaving only the live-/sys gate in
// block_linux.go. The exec handlers and Stage* helpers below are already
// platform-neutral; only the reuse of linux-only symbols pins the tag.

package block

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/afero"

	"github.com/netapp/trident/pkg/host/test"
)

// FakeAdapter is an in-memory block.Adapter for service- and driver-level
// tests. It embeds the REAL adapter wired to a shared *test.FakeHost:
//
//   - Reads run the production sysfs parser (device/slaves/holders) over the
//     host's afero substrate — we test the real parser, not a reimplementation.
//   - Command-backed methods (RemoveByDMUUID, Flush, Type/Format/Wipe, dd I/O)
//     route through the host's exec router into the fake handlers registered
//     below, which mutate that same substrate.
//
// Its Stage* methods seed the shared substrate so every other adapter built
// over the same FakeHost observes one coherent /sys/block tree, /dev byte
// store, and filesystem signature set. There is only one copy of the state —
// the FakeHost's fs — which is what makes it shared.
var _ Adapter = (*FakeAdapter)(nil)

type FakeAdapter struct {
	Adapter
	fh *test.FakeHost
}

// NewFake builds a block FakeAdapter over the shared host and registers the
// fake exec handlers for block's binaries (dmsetup, blockdev, dd, blkid,
// mkfs.*, wipefs).
func NewFake(fh *test.FakeHost) *FakeAdapter {
	// Pass fh itself (it embeds afero.Fs) rather than the inner fs: FakeHost
	// stays the single seam adapters read and write through, so write-hooks or
	// locking can be added later without rewiring every adapter.
	fa := &FakeAdapter{
		Adapter: New(fh, fh),
		fh:      fh,
	}
	fa.registerHandlers()
	return fa
}

// FakeHost exposes the shared host so callers can compose multiple adapters
// over one substrate.
func (fa *FakeAdapter) FakeHost() *test.FakeHost { return fa.fh }

func (fa *FakeAdapter) registerHandlers() {
	fa.fh.OnExec("dmsetup", test.DMSetupRemoveHandler)
	fa.fh.OnExec("blockdev", handleBlockdev)
	fa.fh.OnExec("dd", handleDD)
	fa.fh.OnExec("blkid", handleBlkid)
	fa.fh.OnExec("wipefs", handleWipefs)
	for _, fsType := range []string{Xfs, Ext3, Ext4} {
		fa.fh.OnExec("mkfs."+fsType, mkfsHandler(fsType))
	}
}

// fakeLayout reuses the real adapter's path constructors (chroot = "") so the
// fake writer and the real parser share one definition of the sysfs layout —
// they physically cannot disagree about where a file goes.
var fakeLayout = &adapter{}

// fakeFSHeader is the sentinel the fake mkfs writes into a device's /dev byte
// node and the fake blkid reads back. Keeping the signature and the byte
// content in ONE store (the /dev file) makes empty-checks and Type() mutually
// consistent: mkfs makes the device both non-empty and typed; wipefs/Zero clear
// both at once.
const fakeFSHeader = "TRIDENT_FAKE_FS:"

const devZero = "/dev/zero"

// ---- Stage* seeders (write the shared substrate) -------------------------

// StageDisk seeds a leaf block device (e.g. "sda"): its /sys/block entry (dev,
// size, empty slaves/ and holders/) and a zeroed /dev byte node.
func (fa *FakeAdapter) StageDisk(name string, sizeBytes uint64) {
	fa.fh.Stage(func(fs afero.Fs) {
		writeDisk(fs, name, sizeBytes)
	})
}

// StageMultipathMap seeds a device-mapper multipath node over the named slaves.
// The dm tree is cross-cutting substrate (block parses it; multipath/cryptsetup
// mutate it), so the write primitive lives on the shared host in the test
// package (test.WriteDMNode) rather than in any one adapter — that is what lets
// the multipath and cryptsetup fakes tear the same node down without importing
// block. Returns the dm metadata (mapper name + uuid).
func (fa *FakeAdapter) StageMultipathMap(mapperName, uuid string, slaves ...string) *DMDevice {
	fa.fh.Stage(func(fs afero.Fs) {
		test.WriteDMNode(fs, mapperName, uuid, slaves...)
	})
	return &DMDevice{uuid: uuid, name: mapperName}
}

// StageMapHolder records that holderName is stacked on top of an existing dm map
// (an open consumer such as a dm-crypt layer, a mount, or an open fd), marking it
// "in use" so `multipath -f` cannot flush it. ref is the map's dm UUID, mapper
// name, or kernel/dev path. The holder edge lives in the shared dm tree, so it is
// seeded through the test-package primitive rather than any sibling adapter.
func (fa *FakeAdapter) StageMapHolder(ref, holderName string) {
	fa.fh.Stage(func(fs afero.Fs) {
		test.AddDMHolder(fs, ref, holderName)
	})
}

// SetFilesystem pre-seeds a filesystem signature on a /dev byte node without
// running mkfs, for "device already has fstype X" scenarios (e.g. empty-fstype
// import). devicePath is a /dev path.
func (fa *FakeAdapter) SetFilesystem(devicePath, fsType string) {
	fa.fh.Stage(func(fs afero.Fs) {
		_ = fakeWriteFile(fs, devicePath, []byte(fakeFSHeader+fsType+"\n"))
	})
}

// SetContent writes raw bytes to a /dev byte node (the dd byte store).
func (fa *FakeAdapter) SetContent(devicePath string, data []byte) {
	fa.fh.Stage(func(fs afero.Fs) {
		_ = fakeWriteFile(fs, devicePath, data)
	})
}

// ---- fake exec handlers (mutate the shared substrate) --------------------

// handleBlockdev models `blockdev --flushbufs <dev>`: a no-op against an
// in-memory substrate.
func handleBlockdev(_ context.Context, _ afero.Fs, _ string, _ []string) ([]byte, error) {
	return nil, nil
}

// mkfsHandler models `mkfs.<type> [opts] (-f|-F) <dev>`: it writes a filesystem
// signature into the device's /dev byte node.
func mkfsHandler(fsType string) test.ExecHandler {
	return func(_ context.Context, fs afero.Fs, _ string, args []string) ([]byte, error) {
		dev := lastArg(args)
		if dev == "" {
			return nil, &test.ExitError{Code: 1, Msg: "mkfs: no device specified"}
		}
		return nil, fakeWriteFile(fs, dev, []byte(fakeFSHeader+fsType+"\n"))
	}
}

// handleBlkid models `blkid -c /dev/null -o value -s TYPE <dev>`: it reads the
// signature from the device's byte node and emits one value line per requested
// -s tag. No signature => exit 2 (ExitBlkidNoMatch), which the real Type()
// turns into a NoFilesystemSignatureError.
func handleBlkid(_ context.Context, fs afero.Fs, _ string, args []string) ([]byte, error) {
	dev := lastArg(args)
	fsType, ok := readFakeFSType(fs, dev)
	if !ok {
		return nil, &test.ExitError{Code: ExitBlkidNoMatch, Msg: "blkid: no recognizable signature"}
	}

	var tags []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-s" {
			tags = append(tags, args[i+1])
		}
	}
	if len(tags) == 0 {
		return []byte(fsType + "\n"), nil
	}

	lines := make([]string, 0, len(tags))
	for _, t := range tags {
		if Tag(t) == TagType {
			lines = append(lines, fsType)
		} else {
			lines = append(lines, "") // unmodeled tag (UUID, LABEL, ...)
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

// handleWipefs models `wipefs -a [--no-act] <dev>`: it clears the device's
// signature/content. --no-act is a dry run.
func handleWipefs(_ context.Context, fs afero.Fs, _ string, args []string) ([]byte, error) {
	for _, a := range args {
		if a == "--no-act" {
			return nil, nil
		}
	}
	dev := lastArg(args)
	if dev == "" {
		return nil, &test.ExitError{Code: 1, Msg: "wipefs: no device specified"}
	}
	return nil, fakeWriteFile(fs, dev, nil)
}

// handleDD models `dd if=<in> [of=<out>] bs=<n> count=<n> [skip=<n>]` over the
// /dev byte store. Read mode (no of=) returns bs*count bytes, reading from the
// device and zero-filling unwritten regions (a real block device is a fixed
// size of zeros where nothing was written); a missing device errors. Write/zero
// mode overlays the source at output offset 0 — matching real dd, where skip
// applies to the INPUT, so a zero always lands at offset 0.
func handleDD(_ context.Context, fs afero.Fs, _ string, args []string) ([]byte, error) {
	in := kvArg(args, "if=")
	out := kvArg(args, "of=")
	n := atoi(kvArg(args, "bs=")) * atoi(kvArg(args, "count="))
	off := atoi(kvArg(args, "skip=")) * atoi(kvArg(args, "bs="))

	if out == "" {
		return ddRead(fs, in, off, n)
	}
	return nil, ddWrite(fs, in, out, off, n)
}

func ddRead(fs afero.Fs, in string, off, n int) ([]byte, error) {
	buf := make([]byte, n)
	if in == devZero {
		return buf, nil
	}
	data, err := afero.ReadFile(fs, in)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &test.ExitError{
				Code: 1,
				Msg:  fmt.Sprintf("dd: failed to open '%s': No such file or directory", in),
			}
		}
		return nil, err
	}
	if off < len(data) {
		copy(buf, data[off:])
	}
	return buf, nil
}

func ddWrite(fs afero.Fs, in, out string, off, n int) error {
	src := make([]byte, n)
	if in != devZero {
		data, err := afero.ReadFile(fs, in)
		if err != nil {
			if os.IsNotExist(err) {
				return &test.ExitError{
					Code: 1,
					Msg:  fmt.Sprintf("dd: failed to open '%s': No such file or directory", in),
				}
			}
			return err
		}
		if off < len(data) {
			copy(src, data[off:])
		}
	}

	dst, err := afero.ReadFile(fs, out)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(dst) < n {
		grown := make([]byte, n)
		copy(grown, dst)
		dst = grown
	}
	copy(dst[:n], src) // real dd writes at output offset 0 (no seek=)
	return fakeWriteFile(fs, out, dst)
}

// ---- substrate helpers ---------------------------------------------------

func writeDisk(fs afero.Fs, name string, sizeBytes uint64) {
	_ = fakeWriteFile(fs, fakeLayout.constructDeviceMajorMinorPath(name), []byte("8:0\n"))
	_ = fakeWriteFile(fs, fakeLayout.constructDeviceSizePath(name), []byte(fmt.Sprintf("%d\n", sizeBytes/512)))
	_ = fs.MkdirAll(fakeLayout.constructDeviceSlavesPath(name), 0o755)
	_ = fs.MkdirAll(fakeLayout.constructDeviceHoldersPath(name), 0o755)
	_ = fakeWriteFile(fs, DevicePath(name), nil)
}

func readFakeFSType(fs afero.Fs, devicePath string) (string, bool) {
	data, err := afero.ReadFile(fs, devicePath)
	if err != nil {
		return "", false
	}
	s := string(data)
	if !strings.HasPrefix(s, fakeFSHeader) {
		return "", false
	}
	rest := strings.TrimPrefix(s, fakeFSHeader)
	if i := strings.IndexByte(rest, '\n'); i >= 0 {
		rest = rest[:i]
	}
	rest = strings.TrimSpace(rest)
	return rest, rest != ""
}

func fakeWriteFile(fs afero.Fs, path string, content []byte) error {
	if err := fs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return afero.WriteFile(fs, path, content, 0o644)
}

// ---- argv helpers --------------------------------------------------------

func lastArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[len(args)-1]
}

func kvArg(args []string, prefix string) string {
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return strings.TrimPrefix(a, prefix)
		}
	}
	return ""
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
