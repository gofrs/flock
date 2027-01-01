// Copyright 2015 Tim Heckman. All rights reserved.
// Copyright 2018-2026 The Gofrs. All rights reserved.
// Use of this source code is governed by the BSD 3-Clause
// license that can be found in the LICENSE file.

//go:build aix || (solaris && !illumos) || (linux && flock_fcntl)

package flock

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func openDevNull(t *testing.T, count int) []*os.File {
	t.Helper()

	files := make([]*os.File, 0, count)

	for range count {
		fh, err := os.Open(os.DevNull)
		require.NoError(t, err)

		files = append(files, fh)
	}

	return files
}

func closeFiles(files []*os.File) {
	for _, fh := range files {
		_ = fh.Close()
	}
}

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

func TestExclusiveCreatePreservesExistErrorAtInodeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(path)
	require.NoError(t, err)

	identity, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	fillers := openDevNull(t, maxDeferredClosesPerInode)

	mu.Lock()
	l := locks[identity]
	l.deferredClose = fillers
	locks[identity] = l
	mu.Unlock()

	defer func() {
		mu.Lock()
		l := locks[identity]
		l.deferredClose = nil
		locks[identity] = l
		mu.Unlock()

		closeFiles(fillers)
	}()

	probe := New(path, SetFlag(os.O_CREATE|os.O_EXCL|os.O_RDWR))

	locked, err := probe.TryLock()
	require.False(t, locked, "TryLock at inode limit")
	require.ErrorIs(t, err, fs.ErrExist, "TryLock at inode limit")

	err = probe.Lock()
	require.ErrorIs(t, err, fs.ErrExist, "Lock at inode limit")

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	locked, err = probe.TryLockContext(ctx, time.Millisecond)
	require.False(t, locked, "TryLockContext at inode limit")
	require.ErrorIs(t, err, fs.ErrExist, "TryLockContext at inode limit")
}

func TestFailedOwnerVerificationKeepsDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.RLock())

	defer func() { _ = owner.Unlock() }()

	mu.Lock()
	identity := inodes[owner]
	descriptor := owner.fh
	discardOrDeferFhLocked(owner, identity)
	l := locks[identity]
	kept := owner.fh == descriptor
	deferred := len(l.deferredClose)
	mu.Unlock()

	require.True(t, kept, "failed verification detached the owner's descriptor")
	require.Zero(t, deferred, "owner descriptor was deferred")

	require.NoError(t, owner.Unlock())

	_, err := descriptor.Stat()
	require.ErrorIs(t, err, os.ErrClosed, "owner descriptor after Unlock")
}

type fakeFileInfo struct{}

func (fakeFileInfo) Name() string       { return "" }
func (fakeFileInfo) Size() int64        { return 0 }
func (fakeFileInfo) Mode() fs.FileMode  { return 0 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }

func TestMismatchedDescriptorDoesNotCloseAnotherLocalOwnersLock(t *testing.T) {
	dir := t.TempDir()
	protectedPath := filepath.Join(dir, "protected")

	expectedPath := filepath.Join(dir, "expected")
	for _, path := range []string{protectedPath, expectedPath} {
		require.NoError(t, os.WriteFile(path, nil, 0o600))
	}

	owner := New(protectedPath, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	expectedInfo, err := os.Stat(expectedPath)
	require.NoError(t, err)

	expectedIdentity, err := inodeKeyFromFileInfo(expectedInfo)
	require.NoError(t, err)

	opened, err := os.OpenFile(protectedPath, os.O_RDWR, 0o600)
	require.NoError(t, err)

	probe := New(expectedPath, fileOpts()...)
	probe.fh = opened

	require.Error(t, probe.openAndVerify(expectedIdentity), "mismatched descriptor unexpectedly passed identity verification")
	require.Nil(t, probe.fh, "mismatched descriptor remained on the probing instance")

	protectedInfo, err := os.Stat(protectedPath)
	require.NoError(t, err)

	protectedIdentity, err := inodeKeyFromFileInfo(protectedInfo)
	require.NoError(t, err)

	mu.Lock()
	protectedOwner := locks[protectedIdentity].owner
	deferred := len(locks[protectedIdentity].deferredClose)
	mu.Unlock()

	require.Same(t, owner, protectedOwner, "mismatched descriptor cleanup owner")
	require.Equal(t, 1, deferred, "mismatched descriptor cleanup deferred")

	require.NoError(t, owner.Unlock())

	mu.Lock()
	_, remains := locks[protectedIdentity]
	mu.Unlock()

	require.False(t, remains, "owner unlock left its deferred descriptor state registered")
}

func TestFailedTryLockProbeKeepsLocalOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(path)
	require.NoError(t, err)

	identity, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	t.Run("without descriptor", func(t *testing.T) {
		probe := New(path, fileOpts()...)

		locked, err := probe.TryLock()
		require.NoError(t, err)
		require.False(t, locked, "probe")

		mu.Lock()
		_, registered := inodes[probe]
		actualOwner := locks[identity].owner
		mu.Unlock()

		require.False(t, registered, "failed probe registered")
		require.Same(t, owner, actualOwner, "failed probe owner")
		require.Nil(t, probe.fh, "failed probe descriptor")
	})

	t.Run("with open descriptor", func(t *testing.T) {
		probe := New(path, fileOpts()...)

		opened, err := os.OpenFile(path, os.O_RDWR, 0o600)
		require.NoError(t, err)

		probe.fh = opened

		locked, err := probe.TryLock()
		require.NoError(t, err)
		require.False(t, locked, "probe with an open descriptor")

		require.Nil(t, probe.fh, "failed probe kept its descriptor on the instance")

		mu.Lock()
		l := locks[identity]
		deferred := len(l.deferredClose)
		ownerUnchanged := l.owner == owner
		mu.Unlock()

		require.Equal(t, 1, deferred, "failed probe cleanup deferred")
		require.True(t, ownerUnchanged, "failed probe cleanup owner")

		require.NoError(t, owner.Unlock())

		_, err = opened.Stat()
		require.ErrorIs(t, err, os.ErrClosed, "deferred descriptor after owner unlock")
	})
}

func TestQueuedFcntlWaiterAcquiresAfterOldOwnerDescriptorCloses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	owner, waiter := New(path, fileOpts()...), New(path, fileOpts()...)
	require.NoError(t, owner.RLock())

	originalDescriptor := owner.fh
	queued := make(chan error, 1)
	ownerDescriptorClosedBeforeWaiter := make(chan bool, 1)
	original := fcntlSetLock

	var observed sync.Once

	fcntlSetLock = func(fd uintptr, cmd cmdType, lt lockType) error {
		if cmd == waitLock && lt == writeLock {
			observed.Do(func() {
				_, statErr := originalDescriptor.Stat()
				ownerDescriptorClosedBeforeWaiter <- errors.Is(statErr, os.ErrClosed)
			})
		}

		return original(fd, cmd, lt)
	}

	defer func() { fcntlSetLock = original }()

	go func() { queued <- waiter.Lock() }()

	workerJoined := false

	defer func() {
		if owner.Locked() || owner.RLocked() {
			_ = owner.Unlock()
		}

		if workerJoined && (waiter.Locked() || waiter.RLocked()) {
			_ = waiter.Unlock()
		}
	}()

	deadline := time.Now().Add(5 * time.Second)

	for {
		mu.Lock()
		identity := inodes[owner]
		isQueued := len(locks[identity].queue) == 1
		mu.Unlock()

		if isQueued {
			break
		}

		if time.Now().After(deadline) {
			_ = owner.Unlock()

			select {
			case err := <-queued:
				workerJoined = true

				require.FailNowf(t, "second lock request did not enter the local wait queue", "worker returned %v", err)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "second lock request did not enter the local wait queue")
			}
		}

		time.Sleep(time.Millisecond)
	}

	require.NoError(t, owner.Unlock())

	select {
	case err := <-queued:
		workerJoined = true

		require.NoError(t, err, "queued waiter")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "queued waiter did not acquire after owner unlock")
	}

	select {
	case closedFirst := <-ownerDescriptorClosedBeforeWaiter:
		require.True(t, closedFirst, "queued waiter attempted acquisition before old owner descriptor closed")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "waiter acquisition hook was not observed")
	}

	require.NoError(t, waiter.Unlock())
}

func TestFailedPendingLockClosesDeferredDescriptorsBeforeWake(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	info, err := os.Stat(path)
	require.NoError(t, err)

	identity, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	deferred, err := os.OpenFile(path, os.O_RDWR, 0o600)
	require.NoError(t, err)

	pending, next := New(path), New(path)
	ready := make(chan struct{})

	mu.Lock()
	locks[identity] = inodeLock{
		pending:       pending,
		queue:         []queuedLock{{owner: next, ready: ready}},
		deferredClose: []*os.File{deferred},
	}
	inodes[pending] = identity
	inodes[next] = identity

	mu.Unlock()
	defer func() {
		mu.Lock()
		delete(inodes, pending)
		delete(inodes, next)
		delete(locks, identity)
		releaseOpenDescriptorLocked(pending)
		releaseOpenDescriptorLocked(next)
		mu.Unlock()
	}()

	pending.finishPendingLock(identity, false)

	_, err = deferred.Stat()
	require.ErrorIs(t, err, os.ErrClosed, "deferred descriptor at waiter wake")

	select {
	case <-ready:
	default:
		require.FailNow(t, "next waiter was not woken")
	}

	mu.Lock()
	gotPending := locks[identity].pending
	mu.Unlock()

	require.Same(t, next, gotPending, "pending waiter")
}

func TestQueuedTruncatingLockDoesNotTouchReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() {
		if owner.Locked() || owner.RLocked() {
			_ = owner.Unlock()
		}
	}()

	waiter := New(path, SetFlag(os.O_CREATE|os.O_RDWR|os.O_TRUNC))

	done := make(chan error, 1)
	go func() { done <- waiter.Lock() }()

	deadline := time.Now().Add(5 * time.Second)

	for {
		mu.Lock()
		identity := inodes[owner]
		queued := len(locks[identity].queue) == 1
		retained := retainedDescriptorCountLocked(identity)
		mu.Unlock()

		if queued {
			require.NotZero(t, retained, "queued truncating descriptor was not charged to the retention limit")

			break
		}

		if time.Now().After(deadline) {
			_ = owner.Unlock()

			select {
			case err := <-done:
				_ = err
			case <-time.After(5 * time.Second):
			}

			require.FailNow(t, "truncating lock request did not enter the local wait queue")
		}

		time.Sleep(time.Millisecond)
	}

	require.NoError(t, os.Remove(path))

	const replacement = "replacement"
	require.NoError(t, os.WriteFile(path, []byte(replacement), 0o600))

	require.NoError(t, owner.Unlock())

	select {
	case err := <-done:
		if err == nil {
			require.NoError(t, waiter.Unlock())
		}
	case <-time.After(5 * time.Second):
		require.FailNow(t, "truncating lock request did not finish after owner unlock")
	}

	content, err := os.ReadFile(path)
	require.NoError(t, err)

	require.Equal(t, replacement, string(content), "replacement file content")
}

func TestDeferredCloseLimitStopsNewOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(path)
	require.NoError(t, err)

	identity, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	fillers := openDevNull(t, maxDeferredClosesPerInode)

	mu.Lock()
	l := locks[identity]
	l.deferredClose = fillers
	locks[identity] = l
	mu.Unlock()

	defer func() {
		mu.Lock()
		l := locks[identity]
		l.deferredClose = nil
		locks[identity] = l
		mu.Unlock()

		closeFiles(fillers)
	}()

	probe := New(path, fileOpts()...)

	err = probe.openAndVerify(identity)
	require.ErrorIs(t, err, errDeferredCloseLimit, "open at deferred-close limit")
	require.Nil(t, probe.fh, "open at deferred-close limit left a descriptor on the probe")
}

func TestDeferredCloseLimitReservesConcurrentOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(path)
	require.NoError(t, err)

	identity, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	fillers := openDevNull(t, maxDeferredClosesPerInode-1)

	mu.Lock()
	l := locks[identity]
	l.deferredClose = fillers
	locks[identity] = l
	mu.Unlock()

	defer func() {
		mu.Lock()
		l := locks[identity]
		l.deferredClose = nil
		locks[identity] = l
		mu.Unlock()

		closeFiles(fillers)
	}()

	first, second := New(path), New(path)

	require.NoError(t, reserveOpenDescriptor(first, identity, true), "first reservation")
	require.ErrorIs(t, reserveOpenDescriptor(second, identity, true), errDeferredCloseLimit, "second reservation")

	releaseOpenDescriptor(first)
}

func TestUnknownDescriptorIsDeferredUntilNoLocalLock(t *testing.T) {
	defer func() {
		mu.Lock()
		for _, fh := range unknownDeferred {
			_ = fh.Close()
		}

		unknownDeferred = nil
		mu.Unlock()
	}()

	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(path)
	require.NoError(t, err)

	identity, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	descriptor, err := os.OpenFile(path, os.O_RDWR, 0o600)
	require.NoError(t, err)

	probe := New(path, fileOpts()...)
	probe.fh = descriptor

	mu.Lock()
	deferUnknownFhLocked(probe)

	unknownCount := len(unknownDeferred)
	deferred := len(locks[identity].deferredClose)
	mu.Unlock()

	require.Nil(t, probe.fh, "unknown descriptor remained attached to the probing instance")
	require.Equal(t, 1, unknownCount, "unknown deferred descriptors")
	require.Zero(t, deferred, "unknown descriptor was attributed to the expected inode's deferred list")

	require.NoError(t, owner.Unlock())

	_, err = descriptor.Stat()
	require.ErrorIs(t, err, os.ErrClosed, "unknown descriptor after last local unlock")

	mu.Lock()
	remaining := len(unknownDeferred)
	mu.Unlock()

	require.Zero(t, remaining, "unknown deferred descriptors after last local unlock")
}

func TestExclusiveCreateRespectsDescriptorLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")

	fillers := make([]*Flock, 0, maxDeferredDescriptorsTotal)

	mu.Lock()
	for i := 0; i < maxDeferredDescriptorsTotal; i++ {
		f := &Flock{}
		openReservations[f] = inodeKey{device: 1, inode: uint64(i + 1)}
		fillers = append(fillers, f)
	}

	mu.Unlock()
	defer func() {
		mu.Lock()
		for _, f := range fillers {
			delete(openReservations, f)
		}
		mu.Unlock()
	}()

	probe := New(path, SetFlag(os.O_CREATE|os.O_EXCL|os.O_RDWR))

	locked, err := probe.TryLock()
	require.False(t, locked, "exclusive create at descriptor limit")
	require.ErrorIs(t, err, errDeferredCloseLimit, "exclusive create at descriptor limit")

	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "exclusive create at descriptor limit stat")
}

func TestNoFollowRetriesDoNotRetainDescriptors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(path)
	require.NoError(t, err)

	identity, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	probe := New(path, SetFlag(os.O_RDWR|unix.O_NOFOLLOW))

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	locked, err := probe.TryLockContext(ctx, time.Millisecond)
	require.False(t, locked, "no-follow TryLockContext")
	require.ErrorIs(t, err, context.DeadlineExceeded, "no-follow TryLockContext")

	mu.Lock()
	retained := retainedDescriptorCountLocked(identity)
	mu.Unlock()

	require.Zero(t, retained, "no-follow retries retained descriptors")
}

func TestNoFollowRejectsSymlinkAtDescriptorLimit(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")

	require.NoError(t, os.WriteFile(target, nil, 0o600))
	require.NoError(t, os.Symlink(target, link))

	owner := New(target, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	info, err := os.Stat(target)
	require.NoError(t, err)

	identity, err := inodeKeyFromFileInfo(info)
	require.NoError(t, err)

	fillers := openDevNull(t, maxDeferredClosesPerInode)

	mu.Lock()
	l := locks[identity]
	l.deferredClose = append(l.deferredClose, fillers...)
	locks[identity] = l
	mu.Unlock()

	defer func() {
		mu.Lock()
		l := locks[identity]
		l.deferredClose = nil
		locks[identity] = l
		mu.Unlock()

		closeFiles(fillers)
	}()

	probe := New(link, SetFlag(os.O_RDWR|unix.O_NOFOLLOW))

	locked, err := probe.TryLock()
	require.False(t, locked, "no-follow TryLock at descriptor limit")
	require.ErrorIs(t, err, unix.ELOOP, "no-follow TryLock at descriptor limit")
}

func TestQueuedFcntlWaitersDoNotBlockQueueHead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, []byte("content"), 0o600))

	owner := New(path, fileOpts()...)
	require.NoError(t, owner.Lock())

	head := New(path, fileOpts()...)
	headDone := make(chan error, 1)

	go func() {
		if err := head.Lock(); err != nil {
			headDone <- err
			return
		}
		headDone <- head.Unlock()
	}()

	deadline := time.Now().Add(5 * time.Second)

	for {
		mu.Lock()
		identity := inodes[owner]
		queued := len(locks[identity].queue) == 1
		mu.Unlock()

		if queued {
			break
		}

		if time.Now().After(deadline) {
			_ = owner.Unlock()

			require.FailNow(t, "head waiter did not enter the queue")
		}

		time.Sleep(time.Millisecond)
	}

	const laterWaiters = maxDeferredClosesPerInode

	laterErrs := make(chan error, laterWaiters)
	for i := 0; i < laterWaiters; i++ {
		waiter := New(path, SetFlag(os.O_CREATE|os.O_RDWR|os.O_TRUNC))
		go func() {
			if err := waiter.Lock(); err != nil {
				laterErrs <- err
				return
			}
			laterErrs <- waiter.Unlock()
		}()
	}

	deadline = time.Now().Add(5 * time.Second)

	for {
		mu.Lock()
		identity := inodes[owner]
		queued := len(locks[identity].queue)
		mu.Unlock()

		if queued >= 1+laterWaiters-1 {
			break
		}

		if time.Now().After(deadline) {
			_ = owner.Unlock()

			require.FailNowf(t, "later waiters did not enter the queue", "queued = %d; want %d", queued, laterWaiters)
		}

		time.Sleep(time.Millisecond)
	}

	require.NoError(t, owner.Unlock())

	select {
	case err := <-headDone:
		require.NoError(t, err, "head waiter")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "head waiter did not acquire the lock after the owner released it")
	}

	for i := 0; i < laterWaiters; i++ {
		select {
		case err := <-laterErrs:
			require.True(t, err == nil || errors.Is(err, errDeferredCloseLimit), "later waiter: %v", err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "later waiter did not complete")
		}
	}
}

func TestMismatchedDescriptorOverflowStaysWithActualInode(t *testing.T) {
	dir := t.TempDir()
	actualPath := filepath.Join(dir, "actual")

	expectedPath := filepath.Join(dir, "expected")
	for _, path := range []string{actualPath, expectedPath} {
		require.NoError(t, os.WriteFile(path, []byte("data"), 0o600))
	}

	owner := New(actualPath, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	actualInfo, err := os.Stat(actualPath)
	require.NoError(t, err)

	actualIdentity, err := inodeKeyFromFileInfo(actualInfo)
	require.NoError(t, err)

	expectedInfo, err := os.Stat(expectedPath)
	require.NoError(t, err)

	expectedIdentity, err := inodeKeyFromFileInfo(expectedInfo)
	require.NoError(t, err)

	fillers := openDevNull(t, maxDeferredClosesPerInode)

	mu.Lock()
	l := locks[actualIdentity]
	l.deferredClose = append(l.deferredClose, fillers...)
	locks[actualIdentity] = l
	mu.Unlock()

	defer func() {
		mu.Lock()
		delete(locks, actualIdentity)
		mu.Unlock()

		closeFiles(fillers)
	}()

	descriptor, err := os.OpenFile(actualPath, os.O_RDWR, 0o600)
	require.NoError(t, err)

	probe := New(expectedPath, fileOpts()...)

	probe.fh = descriptor
	require.Error(t, probe.openAndVerify(expectedIdentity), "mismatched descriptor unexpectedly passed identity verification")

	mu.Lock()
	overflow := len(locks[actualIdentity].overflowClose)
	unknown := len(unknownDeferred)
	mu.Unlock()

	require.Equal(t, 1, overflow, "overflow descriptors")
	require.Zero(t, unknown, "unknown deferred descriptors")

	require.NoError(t, owner.Unlock())

	_, err = descriptor.Stat()
	require.ErrorIs(t, err, os.ErrClosed, "overflow descriptor after inode unlock")
}

func TestPersistentFcntlEDEADLKIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	f := New(path, fileOpts()...)

	original := fcntlSetLock
	defer func() { fcntlSetLock = original }()

	calls := 0

	fcntlSetLock = func(uintptr, cmdType, lockType) error {
		calls++
		return unix.EDEADLK
	}

	require.ErrorIs(t, f.Lock(), unix.EDEADLK, "blocking lock error")
	assert.Equal(t, maxFcntlDeadlockRetries, calls, "EDEADLK attempts")
	assert.False(t, f.Locked() || f.RLocked(), "failed EDEADLK acquisition changed lock state")
	assert.Nil(t, f.fh, "failed EDEADLK acquisition left an open descriptor")

	fcntlSetLock = original

	require.NoError(t, f.Lock(), "lock after bounded EDEADLK retries")
	require.NoError(t, f.Unlock())
}

func TestBlockingOpenDoesNotBlockUnrelatedUnlock(t *testing.T) {
	dir := t.TempDir()

	regularPath := filepath.Join(dir, "regular")
	require.NoError(t, os.WriteFile(regularPath, nil, 0o600))

	owner := New(regularPath, fileOpts()...)
	require.NoError(t, owner.Lock())
	defer func() { _ = owner.Unlock() }()

	fifoPath := filepath.Join(dir, "fifo")
	require.NoError(t, unix.Mkfifo(fifoPath, 0o600))

	// A read-only open of a FIFO blocks until a writer appears. The backend
	// reserves a descriptor before open(2) and keeps the reservation while the
	// call is blocked.
	fifo := New(fifoPath, SetFlag(os.O_CREATE|os.O_RDONLY))

	fifoDone := make(chan error, 1)
	go func() { fifoDone <- fifo.RLock() }()

	deadline := time.Now().Add(5 * time.Second)

	for {
		mu.Lock()
		_, opening := openReservations[fifo]
		mu.Unlock()

		if opening {
			break
		}

		select {
		case err := <-fifoDone:
			require.FailNowf(t, "FIFO RLock returned before blocking", "error: %v", err)
		default:
		}

		if time.Now().After(deadline) {
			require.FailNow(t, "FIFO RLock did not reach the open boundary")
		}

		time.Sleep(time.Millisecond)
	}

	// Give the worker time to enter open(2); without a writer it cannot return.
	select {
	case err := <-fifoDone:
		require.FailNowf(t, "FIFO RLock completed without a writer", "error: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	unlocked := make(chan error, 1)
	go func() { unlocked <- owner.Unlock() }()

	select {
	case err := <-unlocked:
		require.NoError(t, err, "unrelated unlock")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "unrelated unlock blocked behind a named-FIFO open")
	}

	writer, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
	require.NoError(t, err, "open FIFO writer")

	defer func() { _ = writer.Close() }()

	select {
	case err := <-fifoDone:
		require.NoError(t, err, "FIFO RLock")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "FIFO RLock did not complete after a writer opened the FIFO")
	}

	require.NoError(t, fifo.Unlock())
}
