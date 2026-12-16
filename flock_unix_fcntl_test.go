// Copyright 2015 Tim Heckman. All rights reserved.
// Copyright 2018-2026 The Gofrs. All rights reserved.
// Use of this source code is governed by the BSD 3-Clause
// license that can be found in the LICENSE file.

//go:build aix || (solaris && !illumos) || (linux && flock_fcntl)

package flock_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestExclusiveCreatePreservesExistError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	probe := flock.New(path, flock.SetFlag(os.O_CREATE|os.O_EXCL|os.O_RDWR))

	locked, err := probe.TryLock()
	require.False(t, locked)
	require.ErrorIs(t, err, fs.ErrExist)

	err = probe.Lock()
	require.ErrorIs(t, err, fs.ErrExist)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	locked, err = probe.TryLockContext(ctx, time.Millisecond)
	require.False(t, locked)
	require.ErrorIs(t, err, fs.ErrExist)
}

func TestNoFollowRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")

	require.NoError(t, os.WriteFile(target, nil, 0o600))
	require.NoError(t, os.Symlink(target, link))

	owner := flock.New(target, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	probe := flock.New(link, flock.SetFlag(os.O_RDWR|unix.O_NOFOLLOW))

	locked, err := probe.TryLock()
	require.False(t, locked)
	require.ErrorIs(t, err, unix.ELOOP)

	err = probe.Lock()
	require.ErrorIs(t, err, unix.ELOOP)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	locked, err = probe.TryLockContext(ctx, time.Millisecond)
	require.False(t, locked)
	require.ErrorIs(t, err, unix.ELOOP)
}

func TestTruncatingLockTruncates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, []byte("content"), 0o600))

	lock := flock.New(path, flock.SetFlag(os.O_CREATE|os.O_RDWR|os.O_TRUNC))
	require.NoError(t, lock.RLock(), "truncating read lock")

	defer func() { _ = lock.Unlock() }()

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Zero(t, info.Size(), "lock file size after truncating open")
}

func TestTruncatingReadOnlyLockTruncates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, []byte("content"), 0o600))

	lock := flock.New(path, flock.SetFlag(os.O_RDONLY|os.O_TRUNC))
	require.NoError(t, lock.RLock(), "read-only truncating read lock")

	defer func() { _ = lock.Unlock() }()

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Zero(t, info.Size(), "lock file size after read-only truncating open")
	require.True(t, lock.RLocked(), "read-only truncating lock did not report RLocked")
}

func TestTruncatingNonRegularFile(t *testing.T) {
	if _, err := os.Stat(os.DevNull); err != nil {
		t.Skipf("%s unavailable: %v", os.DevNull, err)
	}

	lock := flock.New(os.DevNull, flock.SetFlag(os.O_RDWR|os.O_TRUNC))
	require.NoError(t, lock.RLock(), "truncating read lock on %s", os.DevNull)
	require.NoError(t, lock.Unlock())
}
