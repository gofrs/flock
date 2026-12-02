// Copyright 2015 Tim Heckman. All rights reserved.
// Copyright 2018-2026 The Gofrs. All rights reserved.
// Use of this source code is governed by the BSD 3-Clause
// license that can be found in the LICENSE file.

//go:build !js && !plan9 && !wasip1

package flock

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlock_fh_onError(t *testing.T) {
	tmpFile, err := os.CreateTemp(t.TempDir(), "go-flock-")
	require.NoError(t, err)

	err = tmpFile.Close()
	require.NoError(t, err)

	err = os.Remove(tmpFile.Name())
	require.NoError(t, err)

	lock := New(tmpFile.Name())

	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)

	newLock := New(tmpFile.Name())

	locked, err = newLock.TryLock()
	require.NoError(t, err)
	require.False(t, locked)

	assert.Nil(t, newLock.fh, "file handle should have been released and be nil")

	err = lock.Unlock()
	require.NoError(t, err)
}

func TestFlock_fh_onError_dir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("not supported on Windows")
	}

	tmpDir := t.TempDir()

	lock := New(tmpDir, SetFlag(os.O_RDONLY))

	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)

	newLock := New(tmpDir, SetFlag(os.O_RDONLY))

	locked, err = newLock.TryLock()
	require.NoError(t, err)
	require.False(t, locked)

	assert.Nil(t, newLock.fh, "file handle should have been released and be nil")

	err = lock.Unlock()
	require.NoError(t, err)
}

func Test_tryCtx_contextCancellation(t *testing.T) {
	for range 3 {
		ctx, cancel := context.WithCancel(context.Background())

		var attempts int

		locked, err := tryCtx(ctx, func() (bool, error) {
			cancel()

			attempts++

			return attempts > 1, nil
		}, 0)

		cancel()

		assert.Equal(t, 1, attempts)
		assert.False(t, locked)
		require.ErrorIs(t, err, context.Canceled)
	}
}

func TestTryLockContextCancelsWhileInstanceIsBusy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tryLock func(*Flock, context.Context, time.Duration) (bool, error)
	}{
		{name: "exclusive", tryLock: (*Flock).TryLockContext},
		{name: "shared", tryLock: (*Flock).TryRLockContext},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lock := New(filepath.Join(t.TempDir(), "sample.lock"))
			lock.m.Lock()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			checked := make(chan struct{}, 1)
			done := make(chan struct{})

			var (
				acquired bool
				err      error
			)

			go func() {
				defer close(done)

				acquired, err = tc.tryLock(lock, observedContext{Context: ctx, checked: checked}, time.Millisecond)
			}()

			defer func() {
				lock.m.Unlock()
				<-done

				_ = lock.Close()
			}()

			select {
			case <-checked:
				cancel()
			case <-time.After(time.Second):
				t.Fatal("lock attempt did not check its context")
			}

			select {
			case <-done:
				assert.False(t, acquired)
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("lock attempt waited for the instance mutex after cancellation")
			}
		})
	}
}

type observedContext struct {
	context.Context
	checked chan struct{}
}

func (c observedContext) Err() error {
	err := c.Context.Err()
	select {
	case c.checked <- struct{}{}:
	default:
	}

	return err
}
