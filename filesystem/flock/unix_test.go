//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd

/*
   Copyright Mycophonic.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package flock_test

// What only Unix makes without a privilege: a FIFO, and a symlink.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mycophonic/primordium/filesystem/flock"
)

// everyCall is each call that takes a lock on path, by name, as its error:
// nil for a lock placed and released, or a scoped function run.
func everyCall(path string) map[string]func() error {
	calls := map[string]func() error{}

	for name, take := range everyLock() {
		calls[name] = func() error {
			lock, err := take(path)
			if err == nil {
				return lock.Unlock()
			}

			return err
		}
	}

	for name, with := range map[string]func(string, func() error) error{
		"WithExclusive": flock.WithExclusive, "WithShared": flock.WithShared,
	} {
		calls[name] = func() error {
			return with(path, func() error { return nil })
		}
	}

	return calls
}

// refusedAtOnce runs every call on path, each of which must come back as
// ErrLockFail: one that has not within grantLimit never will.
func refusedAtOnce(t *testing.T, what, path string) {
	t.Helper()

	for name, call := range everyCall(path) {
		done := make(chan error, 1)

		go func() { done <- call() }()

		select {
		case err := <-done:
			if !errors.Is(err, flock.ErrLockFail) {
				t.Fatalf("%s on %s = %v, want ErrLockFail", name, what, err)
			}
		case <-time.After(grantLimit):
			t.Fatalf("%s on %s never returned", name, what)
		}
	}
}

// TestFIFOIsNoLockFile: a FIFO is refused by every call, which opening it to
// read would leave waiting for a writer; and it is refused unopened: a writer
// waiting on it for a reader is still waiting after every call.
func TestFIFOIsNoLockFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "fifo")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}

	refusedAtOnce(t, "a FIFO nobody writes to", path)

	started := make(chan struct{})
	writer := make(chan error, 1)

	go func() {
		close(started)

		file, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err == nil {
			err = file.Close()
		}

		writer <- err
	}()

	// The time for the writer to be inside its open: one not there yet would
	// let a call that opens the FIFO go unseen, never fail one that does not.
	<-started
	time.Sleep(earlyGrantWindow)

	refusedAtOnce(t, "a FIFO a writer waits on", path)

	select {
	case err := <-writer:
		t.Fatalf("a call opened the FIFO: the writer waiting on it was let in (%v)", err)
	case <-time.After(earlyGrantWindow):
	}

	// The reader the writer waits for: O_NONBLOCK, since it must not wait in
	// its turn for a writer that is not inside its open yet.
	reader, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = reader.Close() }()

	select {
	case err = <-writer:
		if err != nil {
			t.Fatalf("the writer, once a reader was there: %v", err)
		}
	case <-time.After(grantLimit):
		t.Fatal("the writer never returned, with a reader there")
	}
}

// TestThroughASymlink: a symlink to a lock file names that lock file. Every
// call takes it, and a lock through the link excludes one on the file.
func TestThroughASymlink(t *testing.T) {
	t.Parallel()

	path := newLockFile(t)

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}

	for name, call := range everyCall(link) {
		if err := call(); err != nil {
			t.Fatalf("%s through a symlink: %v", name, err)
		}
	}

	held, err := flock.Exclusive(link)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = flock.TryShared(path); !errors.Is(err, flock.ErrLockWouldBlock) {
		t.Fatalf("TryShared on a file locked through a symlink = %v, want ErrLockWouldBlock", err)
	}

	if err = held.Unlock(); err != nil {
		t.Fatal(err)
	}
}
