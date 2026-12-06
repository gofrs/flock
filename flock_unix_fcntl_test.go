// Copyright 2015 Tim Heckman. All rights reserved.
// Copyright 2018-2026 The Gofrs. All rights reserved.
// Use of this source code is governed by the BSD 3-Clause
// license that can be found in the LICENSE file.

//go:build aix || (solaris && !illumos)

package flock

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestInodeKeyIncludesDevice(t *testing.T) {
	first := inodeKey{device: 1, inode: 42}
	second := inodeKey{device: 2, inode: 42}

	if first == second {
		t.Fatal("equal inode values on different devices shared a lock identity")
	}
	if first != (inodeKey{device: 1, inode: 42}) {
		t.Fatal("identical device/inode pairs did not share a lock identity")
	}
}

func TestInodeKeyFromFileInfoUsesDeviceAndInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	got, err := inodeKeyFromFileInfo(info)
	if err != nil {
		t.Fatal(err)
	}

	stat := info.Sys().(*syscall.Stat_t)
	want := inodeKey{device: uint64(stat.Dev), inode: uint64(stat.Ino)}
	if got != want {
		t.Fatalf("inode key = %+v, want device+inode %+v", got, want)
	}
}

func TestInodeKeyStableForSameFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	firstInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	secondInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	first, err := inodeKeyFromFileInfo(firstInfo)
	if err != nil {
		t.Fatal(err)
	}
	second, err := inodeKeyFromFileInfo(secondInfo)
	if err != nil {
		t.Fatal(err)
	}

	if first != second {
		t.Fatalf("same file produced different identities: %+v != %+v", first, second)
	}
}

func TestInodeKeyFromFileInfoRejectsMissingStat(t *testing.T) {
	if _, err := inodeKeyFromFileInfo(fakeFileInfo{}); err == nil {
		t.Fatal("file info without syscall.Stat_t unexpectedly produced an identity")
	}
}

type fakeFileInfo struct{}

func (fakeFileInfo) Name() string       { return "" }
func (fakeFileInfo) Size() int64        { return 0 }
func (fakeFileInfo) Mode() fs.FileMode  { return 0 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }
