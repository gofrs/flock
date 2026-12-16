// Copyright 2015 Tim Heckman. All rights reserved.
// Copyright 2018-2026 The Gofrs. All rights reserved.
// Use of this source code is governed by the BSD 3-Clause
// license that can be found in the LICENSE file.

//go:build aix || (solaris && !illumos) || (linux && flock_fcntl)

package flock

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInodeKeyIncludesDevice(t *testing.T) {
	first := inodeKey{device: 1, inode: 42}
	second := inodeKey{device: 2, inode: 42}

	require.NotEqual(t, first, second, "equal inode values on different devices shared a lock identity")
	require.Equal(t, inodeKey{device: 1, inode: 42}, first, "identical device/inode pairs did not share a lock identity")
}

func TestInodeKeyFromFileInfoUsesDeviceAndInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	info, err := os.Stat(path)
	require.NoError(t, err)

	got, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	stat := info.Sys().(*syscall.Stat_t)

	want := inodeKey{device: stat.Dev, inode: stat.Ino}
	require.Equal(t, want, got, "inode key")
}

func TestInodeKeyStableForSameFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	firstInfo, err := os.Stat(path)
	require.NoError(t, err)

	secondInfo, err := os.Stat(path)
	require.NoError(t, err)

	first, err := inodeKeyFromFileInfo(firstInfo)
	require.NoError(t, err)

	second, err := inodeKeyFromFileInfo(secondInfo)
	require.NoError(t, err)

	require.Equal(t, first, second, "same file produced different identities")
}

func TestInodeKeyFromFileInfoRejectsMissingStat(t *testing.T) {
	_, err := inodeKeyFromFileInfo(nil)
	require.Error(t, err, "missing file info unexpectedly produced an identity")

	_, err = inodeKeyFromFileInfo(fakeFileInfo{})
	require.Error(t, err, "file info without syscall.Stat_t unexpectedly produced an identity")
}

type fakeFileInfo struct{}

func (fakeFileInfo) Name() string       { return "" }
func (fakeFileInfo) Size() int64        { return 0 }
func (fakeFileInfo) Mode() fs.FileMode  { return 0 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }
