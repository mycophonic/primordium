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

package cache_test

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/forkcloser/go-filesystem/flock"
	"github.com/forkcloser/go-xos"
	"gotest.tools/v3/assert"
	"gotest.tools/v3/assert/cmp"

	"github.com/mycophonic/primordium/bytesize"
	dgst "github.com/mycophonic/primordium/digest"
	"github.com/mycophonic/primordium/fault"
	"github.com/mycophonic/primordium/store/cache"
)

const (
	childEnv = "PRIMORDIUM_CACHE_CHILD"
	rootEnv  = "PRIMORDIUM_CACHE_ROOT"
)

func TestMain(m *testing.M) {
	switch os.Getenv(childEnv) {
	case "":
		m.Run()
	case "abandon":
		os.Exit(abandon())
	default:
		os.Exit(2)
	}
}

func computeDigest(content []byte) dgst.Digest {
	hash := sha256.Sum256(content)

	d, err := dgst.New(dgst.SHA256, hash[:])
	if err != nil {
		panic(err)
	}

	return d
}

func TestCache_WriteAndRead(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("test content for caching")
	digest := computeDigest(content)

	// First acquire - should get both reader and writer (cache miss)
	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("expected writer for new content")
	}

	if reader == nil {
		t.Fatal("expected reader for new content (connected to writer)")
	}

	// Write content and read simultaneously
	var wg sync.WaitGroup

	var readData []byte

	var readErr error

	wg.Go(func() {
		readData, readErr = io.ReadAll(reader)
		assert.Check(t, reader.Close())
	})

	// Write content
	n, err := writer.Write(content)
	if err != nil {
		t.Fatalf("writer.Write() error: %v", err)
	}

	if n != len(content) {
		t.Errorf("writer.Write() = %d, want %d", n, len(content))
	}

	if err = writer.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	wg.Wait()

	if readErr != nil {
		t.Fatalf("ReadAll() error: %v", readErr)
	}

	if !bytes.Equal(readData, content) {
		t.Errorf("Read content = %q, want %q", readData, content)
	}

	// Second acquire - should get reader only (cache hit)
	reader, writer, err = blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer != nil {
		t.Error("expected nil writer for existing content")
		assert.Check(t, writer.Close())
	}

	if reader == nil {
		t.Fatal("expected reader for existing content")
	}

	defer func() { assert.Check(t, reader.Close()) }()

	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll() error: %v", err)
	}

	if !bytes.Equal(data, content) {
		t.Errorf("Read content = %q, want %q", data, content)
	}
}

func TestCache_ReadNotExists(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	// Use a valid digest format for non-existent content
	nonexistentDigest := computeDigest([]byte("content that doesn't exist yet"))

	// Acquire non-existent content - should get both reader and writer
	reader, writer, err := blobCache.Acquire(nonexistentDigest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("expected writer for non-existent content")
	}

	if reader == nil {
		t.Fatal("expected reader for non-existent content (connected to writer)")
	}

	assert.Check(t, reader.Close())
	// Nothing was written: the commit refuses the empty content.
	assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrHashMismatch))
}

func TestCache_WriteDigestMismatch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("actual content")
	wrongDigest := computeDigest([]byte("different content"))

	reader, writer, err := blobCache.Acquire(wrongDigest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("expected writer")
	}

	// Read in background
	var wg sync.WaitGroup

	var readErr error

	wg.Go(func() {
		_, readErr = io.ReadAll(reader)
		assert.Check(t, reader.Close())
	})

	_, _ = writer.Write(content)

	err = writer.Close()
	if !errors.Is(err, fault.ErrHashMismatch) {
		t.Errorf("writer.Close() error = %v, want ErrHashMismatch", err)
	}

	wg.Wait()

	// Reader should get write failure error
	if !errors.Is(readErr, fault.ErrWriteFailure) {
		t.Errorf("ReadAll() error = %v, want ErrWriteFailure", readErr)
	}

	// Verify content is not readable - should get writer again
	reader, writer, err = blobCache.Acquire(wrongDigest)
	if err != nil {
		t.Fatalf("Acquire() after failed write error: %v", err)
	}

	if writer == nil {
		t.Error("expected writer after failed write")
	}

	if reader != nil {
		assert.Check(t, reader.Close())
	}

	if writer != nil {
		// Nothing was written: the commit refuses the empty content.
		assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrHashMismatch))
	}
}

func TestCache_WriteAlreadyExists(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("existing content")
	digest := computeDigest(content)

	// First acquire and write
	reader1, writer1, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer1 == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		if _, drainErr := io.ReadAll(reader1); drainErr != nil {
			t.Errorf("draining reader1: %v", drainErr)
		}

		assert.Check(t, reader1.Close())
	})

	_, _ = writer1.Write(content)
	_ = writer1.Close()

	wg.Wait()

	// Second acquire should return reader only
	reader2, writer2, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("second Acquire() error: %v", err)
	}

	if writer2 != nil {
		t.Error("expected nil writer for existing content")
		assert.Check(t, writer2.Close())
	}

	if reader2 == nil {
		t.Fatal("expected reader for existing content")
	}

	assert.Check(t, reader2.Close())
}

func TestCache_ConcurrentReadWhileWrite(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	// Large content to ensure write takes time
	content := make([]byte, bytesize.MiB)
	for i := range content {
		content[i] = byte(i % 256)
	}

	digest := computeDigest(content)

	var wg sync.WaitGroup

	writerStarted := make(chan struct{})

	// Writer goroutine
	wg.Go(func() {
		reader, writer, err := blobCache.Acquire(digest)
		if err != nil {
			t.Errorf("Acquire() error: %v", err)

			return
		}

		close(writerStarted)

		// Read from pipe in background
		wg.Go(func() {
			data, err := io.ReadAll(reader)
			if err != nil {
				t.Errorf("writer's reader ReadAll() error: %v", err)
			}

			if !bytes.Equal(data, content) {
				t.Errorf("writer's reader content length = %d, want %d", len(data), len(content))
			}

			assert.Check(t, reader.Close())
		})

		// Write in chunks to simulate slow transfer
		chunkSize := 64 * bytesize.KiB

		for i := 0; i < len(content); i += chunkSize {
			end := min(i+chunkSize, len(content))

			_, err := writer.Write(content[i:end])
			if err != nil {
				t.Errorf("writer.Write() error: %v", err)

				return
			}

			time.Sleep(10 * time.Millisecond) // Simulate network delay
		}

		if err := writer.Close(); err != nil {
			t.Errorf("writer.Close() error: %v", err)
		}
	})

	// Wait for writer to start
	<-writerStarted
	time.Sleep(50 * time.Millisecond) // Give writer time to create file

	// Reader goroutine - reads while write is in progress (from another process perspective)
	wg.Go(func() {
		reader, writer, err := blobCache.Acquire(digest)
		if err != nil {
			t.Errorf("Acquire() error: %v", err)

			return
		}

		// Should get reader for in-progress write, no writer
		if writer != nil {
			t.Error("expected nil writer for in-progress content")
			assert.Check(t, writer.Close())
		}

		if reader == nil {
			t.Error("expected reader for in-progress write")

			return
		}

		defer func() { assert.Check(t, reader.Close()) }()

		data, err := io.ReadAll(reader)
		if err != nil {
			t.Errorf("ReadAll() error: %v", err)

			return
		}

		if !bytes.Equal(data, content) {
			t.Errorf("Read content length = %d, want %d", len(data), len(content))
		}
	})

	wg.Wait()
}

func TestCache_ConcurrentReadWhileWriteFails(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("content that will have wrong digest")
	wrongDigest := computeDigest([]byte("different"))

	var wg sync.WaitGroup

	writerStarted := make(chan struct{})

	// Writer goroutine - will fail due to digest mismatch
	wg.Go(func() {
		reader, writer, err := blobCache.Acquire(wrongDigest)
		if err != nil {
			t.Errorf("Acquire() error: %v", err)

			return
		}

		close(writerStarted)

		// Read in background
		wg.Go(func() {
			_, _ = io.ReadAll(reader)
			assert.Check(t, reader.Close())
		})

		time.Sleep(50 * time.Millisecond) // Give reader time to start

		_, _ = writer.Write(content)

		err = writer.Close()
		if !errors.Is(err, fault.ErrHashMismatch) {
			t.Errorf("writer.Close() error = %v, want ErrHashMismatch", err)
		}
	})

	// Wait for writer to start
	<-writerStarted
	time.Sleep(20 * time.Millisecond)

	// Reader goroutine - should get error when write fails
	wg.Go(func() {
		reader, writer, err := blobCache.Acquire(wrongDigest)
		if err != nil {
			// Might not exist yet, that's ok
			return
		}

		if writer != nil {
			// Arrived after the failed write cleared the entry: this writer is
			// abandoned empty, and the commit refuses the empty content.
			assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrHashMismatch))
		}

		if reader == nil {
			return
		}

		defer func() { assert.Check(t, reader.Close()) }()

		_, err = io.ReadAll(reader)
		if err == nil {
			t.Error("ReadAll() should have failed due to write failure")
		} else if !errors.Is(err, fault.ErrWriteFailure) {
			t.Errorf("ReadAll() error = %v, want ErrWriteFailure", err)
		}
	})

	wg.Wait()
}

func TestCache_MultipleReadersComplete(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("content for multiple readers")
	digest := computeDigest(content)

	// Write content first
	reader1, writer1, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer1 == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var setupWg sync.WaitGroup

	setupWg.Go(func() {
		if _, drainErr := io.ReadAll(reader1); drainErr != nil {
			t.Errorf("draining reader1: %v", drainErr)
		}

		assert.Check(t, reader1.Close())
	})

	_, _ = writer1.Write(content)
	_ = writer1.Close()

	setupWg.Wait()

	// Multiple concurrent readers
	const numReaders = 10

	var wg sync.WaitGroup

	for i := range numReaders {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			r, w, err := blobCache.Acquire(digest)
			if err != nil {
				t.Errorf("reader %d: Acquire() error: %v", id, err)

				return
			}

			if w != nil {
				t.Errorf("reader %d: expected nil writer", id)
				assert.Check(t, w.Close())
			}

			if r == nil {
				t.Errorf("reader %d: expected reader", id)

				return
			}

			defer func() { assert.Check(t, r.Close()) }()

			data, err := io.ReadAll(r)
			if err != nil {
				t.Errorf("reader %d: ReadAll() error: %v", id, err)

				return
			}

			if !bytes.Equal(data, content) {
				t.Errorf("reader %d: content mismatch", id)
			}
		}(i)
	}

	wg.Wait()
}

func TestCache_LargeContent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := make([]byte, 10*bytesize.MiB)
	for i := range content {
		content[i] = byte(i % 256)
	}

	digest := computeDigest(content)

	// Write
	reader1, writer1, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer1 == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var writeData []byte

	var wg sync.WaitGroup

	wg.Go(func() {
		writeData, _ = io.ReadAll(reader1)
		assert.Check(t, reader1.Close())
	})

	_, err = writer1.Write(content)
	if err != nil {
		t.Fatalf("writer.Write() error: %v", err)
	}

	if err = writer1.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	wg.Wait()

	if !bytes.Equal(writeData, content) {
		t.Error("content mismatch during write")
	}

	// Read
	reader2, writer2, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer2 != nil {
		t.Error("expected nil writer for cached content")
		assert.Check(t, writer2.Close())
	}

	defer func() { assert.Check(t, reader2.Close()) }()

	data, err := io.ReadAll(reader2)
	if err != nil {
		t.Fatalf("ReadAll() error: %v", err)
	}

	if !bytes.Equal(data, content) {
		t.Error("content mismatch")
	}
}

func TestCache_EmptyContent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte{}
	digest := computeDigest(content)

	// Write
	reader1, writer1, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer1 == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		if _, drainErr := io.ReadAll(reader1); drainErr != nil {
			t.Errorf("draining reader1: %v", drainErr)
		}

		assert.Check(t, reader1.Close())
	})

	if err = writer1.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	wg.Wait()

	// Read
	reader2, writer2, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer2 != nil {
		t.Error("expected nil writer for cached content")
		assert.Check(t, writer2.Close())
	}

	defer func() { assert.Check(t, reader2.Close()) }()

	data, err := io.ReadAll(reader2)
	if err != nil {
		t.Fatalf("ReadAll() error: %v", err)
	}

	if len(data) != 0 {
		t.Errorf("expected empty content, got %d bytes", len(data))
	}
}

func TestCache_SequentialWriteThenRead(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("content for sequential write-then-read pattern")
	digest := computeDigest(content)

	// Acquire - get reader and writer
	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("expected writer for new content")
	}

	if reader == nil {
		t.Fatal("expected reader")
	}

	// Write ALL content first (no concurrent reader goroutine)
	n, err := writer.Write(content)
	if err != nil {
		t.Fatalf("writer.Write() error: %v", err)
	}

	if n != len(content) {
		t.Errorf("writer.Write() = %d, want %d", n, len(content))
	}

	// Close writer (finalizes cache entry)
	if err = writer.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	// NOW read - should work without blocking
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll() error: %v", err)
	}

	assert.Check(t, reader.Close())

	if !bytes.Equal(data, content) {
		t.Errorf("Read content = %q, want %q", data, content)
	}
}

func TestCache_SequentialWriteThenReadMismatch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("actual content")
	wrongDigest := computeDigest([]byte("different content"))

	// Acquire with wrong digest
	reader, writer, err := blobCache.Acquire(wrongDigest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("expected writer")
	}

	// Write content
	_, _ = writer.Write(content)

	// Close should fail with hash mismatch
	err = writer.Close()
	if !errors.Is(err, fault.ErrHashMismatch) {
		t.Errorf("writer.Close() error = %v, want ErrHashMismatch", err)
	}

	// Reader should get write failure error
	_, err = io.ReadAll(reader)
	if !errors.Is(err, fault.ErrWriteFailure) {
		t.Errorf("ReadAll() error = %v, want ErrWriteFailure", err)
	}

	assert.Check(t, reader.Close())
}

// TestCache_ConcurrentWritersRace tests multiple goroutines racing to write the same digest.
// Only ONE should get a writer, others should get reader-only (for in-progress or complete).
func TestCache_ConcurrentWritersRace(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("content for concurrent writer race")
	digest := computeDigest(content)

	const numGoroutines = 20

	var wg sync.WaitGroup

	writerCount := 0
	readerOnlyCount := 0

	var mu sync.Mutex

	results := make(chan struct {
		gotWriter bool
		readData  []byte
		err       error
	}, numGoroutines)

	// Launch all goroutines simultaneously
	start := make(chan struct{})

	for i := range numGoroutines {
		wg.Add(1)

		go func(_ int) {
			defer wg.Done()

			<-start // Wait for signal

			reader, writer, err := blobCache.Acquire(digest)
			if err != nil {
				results <- struct {
					gotWriter bool
					readData  []byte
					err       error
				}{false, nil, err}

				return
			}

			gotWriter := writer != nil

			if gotWriter {
				// I'm the writer - write content
				wg.Go(func() {
					// Read from my connected reader
					data, _ := io.ReadAll(reader)
					assert.Check(t, reader.Close())

					results <- struct {
						gotWriter bool
						readData  []byte
						err       error
					}{true, data, nil}
				})

				_, _ = writer.Write(content)
				_ = writer.Close()
			} else {
				// I'm a reader only
				data, err := io.ReadAll(reader)
				assert.Check(t, reader.Close())

				results <- struct {
					gotWriter bool
					readData  []byte
					err       error
				}{false, data, err}
			}
		}(i)
	}

	// Start all goroutines at once
	close(start)
	wg.Wait()
	close(results)

	// Analyze results
	for result := range results {
		mu.Lock()

		if result.gotWriter {
			writerCount++
		} else {
			readerOnlyCount++
		}

		mu.Unlock()

		if result.err != nil {
			t.Errorf("goroutine error: %v", result.err)

			continue
		}

		if !bytes.Equal(result.readData, content) {
			t.Errorf("data mismatch: got %d bytes, want %d", len(result.readData), len(content))
		}
	}

	// Exactly ONE goroutine should have gotten a writer
	if writerCount != 1 {
		t.Errorf("writer count = %d, want exactly 1", writerCount)
	}

	if readerOnlyCount != numGoroutines-1 {
		t.Errorf("reader-only count = %d, want %d", readerOnlyCount, numGoroutines-1)
	}
}

// TestCache_ReaderAttachesMidWrite tests a reader attaching at various points during a write.
func TestCache_ReaderAttachesMidWrite(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	// Use large content to ensure write takes time
	content := make([]byte, 512*bytesize.KiB)
	for i := range content {
		content[i] = byte(i % 256)
	}

	digest := computeDigest(content)

	var wg sync.WaitGroup

	writerStarted := make(chan struct{})
	writerDone := make(chan struct{})

	// Writer goroutine
	wg.Go(func() {
		defer close(writerDone)

		reader, writer, err := blobCache.Acquire(digest)
		if err != nil {
			t.Errorf("writer Acquire() error: %v", err)

			return
		}

		close(writerStarted)

		// Reader in background
		wg.Go(func() {
			if _, drainErr := io.ReadAll(reader); drainErr != nil {
				t.Errorf("draining reader: %v", drainErr)
			}

			assert.Check(t, reader.Close())
		})

		// Write in small chunks
		chunkSize := 4 * bytesize.KiB

		for i := 0; i < len(content); i += chunkSize {
			end := min(i+chunkSize, len(content))

			_, err := writer.Write(content[i:end])
			if err != nil {
				t.Errorf("writer.Write() error: %v", err)

				return
			}

			time.Sleep(1 * time.Millisecond) // Small delay between chunks
		}

		if err := writer.Close(); err != nil {
			t.Errorf("writer.Close() error: %v", err)
		}
	})

	// Wait for writer to start
	<-writerStarted

	// Launch readers at different times during the write
	delays := []time.Duration{
		0,                      // Immediately
		10 * time.Millisecond,  // Early
		50 * time.Millisecond,  // Mid
		100 * time.Millisecond, // Late
	}

	for _, delay := range delays {
		wg.Add(1)

		go func(d time.Duration) {
			defer wg.Done()

			time.Sleep(d)

			reader, writer, err := blobCache.Acquire(digest)
			if err != nil {
				t.Errorf("reader (delay=%v) Acquire() error: %v", d, err)

				return
			}

			if writer != nil {
				// Arrived before the writer: this one is abandoned empty, and the
				// commit refuses the empty content.
				assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrHashMismatch))
			}

			if reader == nil {
				t.Errorf("reader (delay=%v): expected reader", d)

				return
			}

			defer func() { assert.Check(t, reader.Close()) }()

			data, err := io.ReadAll(reader)
			if err != nil {
				t.Errorf("reader (delay=%v) ReadAll() error: %v", d, err)

				return
			}

			if !bytes.Equal(data, content) {
				t.Errorf("reader (delay=%v): data mismatch, got %d bytes, want %d", d, len(data), len(content))
			}
		}(delay)
	}

	wg.Wait()
}

// TestCache_RapidAcquireClose tests rapid acquire/close cycles don't corrupt state.
func TestCache_RapidAcquireClose(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("content for rapid cycles")
	digest := computeDigest(content)

	// First, write the content
	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("initial Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var wg sync.WaitGroup

	initReader := reader

	wg.Go(func() {
		if _, drainErr := io.ReadAll(initReader); drainErr != nil {
			t.Errorf("draining initReader: %v", drainErr)
		}

		assert.Check(t, initReader.Close())
	})

	_, _ = writer.Write(content)

	if err = writer.Close(); err != nil {
		t.Fatalf("initial writer.Close() error: %v", err)
	}

	// Now rapidly acquire and close
	const iterations = 100

	for i := range iterations {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			iterReader, iterWriter, iterErr := blobCache.Acquire(digest)
			if iterErr != nil {
				t.Errorf("iteration %d: Acquire() error: %v", id, iterErr)

				return
			}

			if iterWriter != nil {
				t.Errorf("iteration %d: unexpected writer for cached content", id)
				assert.Check(t, iterWriter.Close())
			}

			if iterReader == nil {
				t.Errorf("iteration %d: expected reader", id)

				return
			}

			// Read just a few bytes, then close
			buf := make([]byte, 5)

			_, iterErr = iterReader.Read(buf)
			if iterErr != nil && !errors.Is(iterErr, io.EOF) {
				t.Errorf("iteration %d: Read() error: %v", id, iterErr)
			}

			assert.Check(t, iterReader.Close())
		}(i)
	}

	wg.Wait()

	// Verify content is still intact
	reader, writer, err = blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("final Acquire() error: %v", err)
	}

	if writer != nil {
		t.Error("final: unexpected writer")
		assert.Check(t, writer.Close())
	}

	defer func() { assert.Check(t, reader.Close()) }()

	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("final ReadAll() error: %v", err)
	}

	if !bytes.Equal(data, content) {
		t.Error("final: content corrupted")
	}
}

// TestCache_WriterAbandonmentNoWrite tests closing writer without writing anything.
func TestCache_WriterAbandonmentNoWrite(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	// Empty content has a specific digest
	emptyDigest := computeDigest([]byte{})
	nonEmptyDigest := computeDigest([]byte("some content"))

	// Case 1: Acquire for empty content, close without writing
	reader, writer, err := blobCache.Acquire(emptyDigest)
	if err != nil {
		t.Fatalf("Acquire(empty) error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	// Close writer immediately (valid for empty content)
	if err = writer.Close(); err != nil {
		t.Errorf("writer.Close() for empty error: %v", err)
	}

	// Reader should get empty content
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Errorf("ReadAll() for empty error: %v", err)
	}

	if len(data) != 0 {
		t.Errorf("expected empty data, got %d bytes", len(data))
	}

	assert.Check(t, reader.Close())

	// Case 2: Acquire for non-empty content, close without writing (hash mismatch)
	reader, writer, err = blobCache.Acquire(nonEmptyDigest)
	if err != nil {
		t.Fatalf("Acquire(non-empty) error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	// Close without writing - should fail because hash won't match
	err = writer.Close()
	if !errors.Is(err, fault.ErrHashMismatch) {
		t.Errorf("writer.Close() without write: error = %v, want ErrHashMismatch", err)
	}

	// Reader should also fail
	_, err = io.ReadAll(reader)
	if !errors.Is(err, fault.ErrWriteFailure) {
		t.Errorf("ReadAll() without write: error = %v, want ErrWriteFailure", err)
	}

	assert.Check(t, reader.Close())

	// Verify cache is not corrupted - should get writer again
	reader, writer, err = blobCache.Acquire(nonEmptyDigest)
	if err != nil {
		t.Fatalf("re-Acquire() error: %v", err)
	}

	if writer == nil {
		t.Error("expected writer after failed write")
	}

	assert.Check(t, reader.Close())

	if writer != nil {
		// Nothing was written: the commit refuses the empty content.
		assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrHashMismatch))
	}
}

// TestCache_PartialWriteAbandon tests writer closing after partial write.
func TestCache_PartialWriteAbandon(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	fullContent := []byte("this is the full content that should be written")
	digest := computeDigest(fullContent)

	// Acquire
	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	// Write only half the content
	half := len(fullContent) / 2

	_, err = writer.Write(fullContent[:half])
	if err != nil {
		t.Fatalf("writer.Write() error: %v", err)
	}

	// Close without completing - hash won't match
	err = writer.Close()
	if !errors.Is(err, fault.ErrHashMismatch) {
		t.Errorf("writer.Close() partial: error = %v, want ErrHashMismatch", err)
	}

	// Reader should fail
	_, err = io.ReadAll(reader)
	if !errors.Is(err, fault.ErrWriteFailure) {
		t.Errorf("ReadAll() partial: error = %v, want ErrWriteFailure", err)
	}

	assert.Check(t, reader.Close())

	// Cache should allow retry
	reader, writer, err = blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("re-Acquire() error: %v", err)
	}

	if writer == nil {
		t.Error("expected writer after partial write failure")
	}

	assert.Check(t, reader.Close())

	if writer != nil {
		// Nothing was written: the commit refuses the empty content.
		assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrHashMismatch))
	}
}

// TestCache_MultipleConcurrentDigests tests concurrent operations on different digests.
func TestCache_MultipleConcurrentDigests(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	const numDigests = 10

	var wg sync.WaitGroup

	// Generate different content for each digest
	contents := make([][]byte, numDigests)
	digests := make([]dgst.Digest, numDigests)

	for i := range numDigests {
		contents[i] = []byte("content number " + string(rune('A'+i)) + " with some padding")
		digests[i] = computeDigest(contents[i])
	}

	// Write all digests concurrently
	for i := range numDigests {
		wg.Add(1)

		go func(idx int) {
			defer wg.Done()

			reader, writer, err := blobCache.Acquire(digests[idx])
			if err != nil {
				t.Errorf("digest %d: Acquire() error: %v", idx, err)

				return
			}

			if writer == nil {
				t.Errorf("digest %d: expected writer", idx)
				assert.Check(t, reader.Close())

				return
			}

			// Read in background
			var readData []byte

			var readErr error

			done := make(chan struct{})

			go func() {
				readData, readErr = io.ReadAll(reader)
				assert.Check(t, reader.Close())
				close(done)
			}()

			_, _ = writer.Write(contents[idx])

			if err := writer.Close(); err != nil {
				t.Errorf("digest %d: writer.Close() error: %v", idx, err)

				return
			}

			<-done

			if readErr != nil {
				t.Errorf("digest %d: ReadAll() error: %v", idx, readErr)

				return
			}

			if !bytes.Equal(readData, contents[idx]) {
				t.Errorf("digest %d: content mismatch", idx)
			}
		}(i)
	}

	wg.Wait()

	// Verify all cached correctly
	for i := range numDigests {
		reader, writer, err := blobCache.Acquire(digests[i])
		if err != nil {
			t.Errorf("verify digest %d: Acquire() error: %v", i, err)

			continue
		}

		if writer != nil {
			t.Errorf("verify digest %d: unexpected writer", i)
			assert.Check(t, writer.Close())
		}

		data, err := io.ReadAll(reader)
		assert.Check(t, reader.Close())

		if err != nil {
			t.Errorf("verify digest %d: ReadAll() error: %v", i, err)

			continue
		}

		if !bytes.Equal(data, contents[i]) {
			t.Errorf("verify digest %d: content mismatch", i)
		}
	}
}

// TestCache_StressReadersWhileWriting stress tests many readers attaching during write.
func TestCache_StressReadersWhileWriting(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	// Large content
	content := make([]byte, bytesize.MiB)
	for i := range content {
		content[i] = byte(i % 256)
	}

	digest := computeDigest(content)

	const numReaders = 50

	var wg sync.WaitGroup

	writerStarted := make(chan struct{})

	// Writer
	wg.Go(func() {
		reader, writer, err := blobCache.Acquire(digest)
		if err != nil {
			t.Errorf("writer Acquire() error: %v", err)

			return
		}

		close(writerStarted)

		// Drain reader
		wg.Go(func() {
			if _, drainErr := io.ReadAll(reader); drainErr != nil {
				t.Errorf("draining reader: %v", drainErr)
			}

			assert.Check(t, reader.Close())
		})

		// Write slowly
		chunkSize := 16 * bytesize.KiB

		for i := 0; i < len(content); i += chunkSize {
			end := min(i+chunkSize, len(content))

			_, err := writer.Write(content[i:end])
			if err != nil {
				t.Errorf("writer.Write() error: %v", err)

				return
			}

			time.Sleep(500 * time.Microsecond)
		}

		if err := writer.Close(); err != nil {
			t.Errorf("writer.Close() error: %v", err)
		}
	})

	<-writerStarted

	// Spawn many readers with random delays
	for i := range numReaders {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			// Random-ish delay
			time.Sleep(time.Duration(id%10) * time.Millisecond)

			reader, writer, err := blobCache.Acquire(digest)
			if err != nil {
				t.Errorf("reader %d: Acquire() error: %v", id, err)

				return
			}

			if writer != nil {
				// Arrived before the writer: this one is abandoned empty, and the
				// commit refuses the empty content.
				assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrHashMismatch))
			}

			if reader == nil {
				t.Errorf("reader %d: nil reader", id)

				return
			}

			data, err := io.ReadAll(reader)
			assert.Check(t, reader.Close())

			if err != nil {
				t.Errorf("reader %d: ReadAll() error: %v", id, err)

				return
			}

			if !bytes.Equal(data, content) {
				t.Errorf("reader %d: data mismatch, got %d bytes", id, len(data))
			}
		}(i)
	}

	wg.Wait()
}

// TestCache_GC_UnderQuota tests GC does nothing when under quota.
func TestCache_GC_UnderQuota(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, bytesize.MiB)

	// Write small content - well under quota
	content := []byte("small content")
	digest := computeDigest(content)

	reader1, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		if _, drainErr := io.ReadAll(reader1); drainErr != nil {
			t.Errorf("draining reader1: %v", drainErr)
		}

		assert.Check(t, reader1.Close())
	})

	_, _ = writer.Write(content)

	if err = writer.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	// Wait for reader goroutine to complete
	wg.Wait()

	// Run GC
	stats, err := blobCache.GarbageCollect()
	if err != nil {
		t.Fatalf("GarbageCollect() error: %v", err)
	}

	// Nothing should be freed - we're under quota
	if stats.EntriesFreed != 0 {
		t.Errorf("EntriesFreed = %d, want 0 (under quota)", stats.EntriesFreed)
	}

	if stats.BytesFreed != 0 {
		t.Errorf("BytesFreed = %d, want 0 (under quota)", stats.BytesFreed)
	}

	// Content should still be accessible
	reader2, _, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() after GC error: %v", err)
	}

	defer func() { assert.Check(t, reader2.Close()) }()

	data, err := io.ReadAll(reader2)
	if err != nil {
		t.Fatalf("ReadAll() after GC error: %v", err)
	}

	if !bytes.Equal(data, content) {
		t.Error("content corrupted after GC")
	}
}

// TestCache_GC_OverQuota tests GC removes entries when over quota.
func TestCache_GC_OverQuota(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// Tiny quota - 100 bytes
	blobCache := cache.New(root, 100)

	// Write content that exceeds quota
	content1 := make([]byte, 200)
	for i := range content1 {
		content1[i] = 'a'
	}

	digest1 := computeDigest(content1)

	reader1, writer1, err := blobCache.Acquire(digest1)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer1 == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		if _, drainErr := io.ReadAll(reader1); drainErr != nil {
			t.Errorf("draining reader1: %v", drainErr)
		}

		assert.Check(t, reader1.Close())
	})

	_, _ = writer1.Write(content1)

	if err = writer1.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	// Wait for reader to release lock
	wg.Wait()

	// Run GC - should free the entry since it exceeds quota
	stats, err := blobCache.GarbageCollect()
	if err != nil {
		t.Fatalf("GarbageCollect() error: %v", err)
	}

	// Entry should have been freed
	if stats.EntriesFreed == 0 {
		t.Error("EntriesFreed = 0, expected entry to be removed (over quota)")
	}

	if stats.BytesFreed == 0 {
		t.Error("BytesFreed = 0, expected entry to be removed (over quota)")
	}
}

// TestCache_GC_PreservesInUseEntries tests GC doesn't remove entries with active readers.
func TestCache_GC_PreservesInUseEntries(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// Tiny quota to force GC to want to clean
	blobCache := cache.New(root, 10)

	// Write content
	content := make([]byte, 500)
	for i := range content {
		content[i] = 'x'
	}

	digest := computeDigest(content)

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	// Read in background but DON'T close the reader yet
	var readData []byte

	var readWg sync.WaitGroup

	readWg.Go(func() {
		readData, _ = io.ReadAll(reader)
		// Don't close reader - keep it open
	})

	_, _ = writer.Write(content)

	if err = writer.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	readWg.Wait()

	// Reader is still open (holding lock)
	// GC should NOT be able to remove this entry

	stats, err := blobCache.GarbageCollect()
	if err != nil {
		t.Fatalf("GarbageCollect() error: %v", err)
	}

	// Entry should NOT be freed - it's in use
	if stats.EntriesFreed != 0 {
		t.Errorf("EntriesFreed = %d, want 0 (entry in use)", stats.EntriesFreed)
	}

	if stats.BytesFreed != 0 {
		t.Errorf("BytesFreed = %d, want 0 (entry in use)", stats.BytesFreed)
	}

	// Now close the reader
	assert.Check(t, reader.Close())

	// Verify data was correct
	if !bytes.Equal(readData, content) {
		t.Error("data mismatch")
	}
}

// TestCache_GC_StatsAccuracy tests GC stats are accurate.
func TestCache_GC_StatsAccuracy(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// 50 byte quota
	blobCache := cache.New(root, 50)

	var wg sync.WaitGroup

	// Write two entries, each 100 bytes
	for i := range 2 {
		content := make([]byte, 100)
		for j := range content {
			content[j] = byte('a' + i)
		}

		digest := computeDigest(content)

		reader, writer, err := blobCache.Acquire(digest)
		if err != nil {
			t.Fatalf("Acquire() error: %v", err)
		}

		if writer == nil {
			t.Fatal("expected writer for new content")
		}

		wg.Go(func() {
			if _, drainErr := io.ReadAll(reader); drainErr != nil {
				t.Errorf("draining reader: %v", drainErr)
			}

			assert.Check(t, reader.Close())
		})

		_, _ = writer.Write(content)

		if err := writer.Close(); err != nil {
			t.Fatalf("writer.Close() error: %v", err)
		}
	}

	// Wait for all readers to complete and release locks
	wg.Wait()

	// Run GC - should free entries to get under 50 byte quota
	stats, err := blobCache.GarbageCollect()
	if err != nil {
		t.Fatalf("GarbageCollect() error: %v", err)
	}

	if stats.Quota != 50 {
		t.Errorf("Quota = %d, want 50", stats.Quota)
	}

	// Should have freed at least 150 bytes (200 total - 50 quota)
	// to get to 50 or under
	if stats.EntriesFreed == 0 {
		t.Error("EntriesFreed = 0, expected at least one entry freed")
	}

	if stats.BytesFreed < 150 {
		t.Errorf("BytesFreed = %d, expected >= 150", stats.BytesFreed)
	}

	if stats.Remaining > 50 {
		t.Errorf("Remaining = %d, should be <= quota (50)", stats.Remaining)
	}
}

// TestCache_GC_ConcurrentWithAcquire tests GC doesn't interfere with concurrent Acquire.
func TestCache_GC_ConcurrentWithAcquire(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, bytesize.MiB)

	var wg sync.WaitGroup

	// Run multiple acquire/release cycles concurrently with GC
	for i := range 10 {
		wg.Add(1)

		go func(idx int) {
			defer wg.Done()

			content := make([]byte, 1000+idx*100)
			for j := range content {
				content[j] = byte(idx)
			}

			digest := computeDigest(content)

			reader, writer, err := blobCache.Acquire(digest)
			if err != nil {
				t.Errorf("Acquire(%d) error: %v", idx, err)

				return
			}

			wg.Go(func() {
				if _, drainErr := io.ReadAll(reader); drainErr != nil {
					t.Errorf("draining reader: %v", drainErr)
				}

				assert.Check(t, reader.Close())
			})

			if writer != nil {
				_, _ = writer.Write(content)
				assert.Check(t, writer.Close())
			}
		}(i)
	}

	// Run GC concurrently
	for range 3 {
		wg.Go(func() {
			_, err := blobCache.GarbageCollect()
			if err != nil {
				t.Errorf("GarbageCollect() error: %v", err)
			}
		})
	}

	wg.Wait()
}

func TestCache_Exists(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)
	content := []byte("exists test content")
	digest := computeDigest(content)

	// Before writing — should not exist
	if blobCache.Exists(digest) {
		t.Error("Exists() = true before content written")
	}

	// Write content
	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		if _, drainErr := io.ReadAll(reader); drainErr != nil {
			t.Errorf("draining reader: %v", drainErr)
		}

		assert.Check(t, reader.Close())
	})

	_, _ = writer.Write(content)

	if err := writer.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	wg.Wait()

	// After writing — should exist
	if !blobCache.Exists(digest) {
		t.Error("Exists() = false after content written")
	}

	// Different digest — should not exist
	otherDigest := computeDigest([]byte("other content"))
	if blobCache.Exists(otherDigest) {
		t.Error("Exists() = true for unwritten digest")
	}
}

func TestCache_AcquireFileMissing(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	_, err := blobCache.AcquireFile(computeDigest([]byte("never written")))
	if !errors.Is(err, fault.ErrNotFound) {
		t.Fatalf("AcquireFile() on absent content: err = %v, want fault.ErrNotFound", err)
	}

	// A miss creates nothing: no shard, and no lock file.
	if left := filesUnder(t, root); len(left) != 0 {
		t.Fatalf("a miss left %d files under the root, want none", len(left))
	}
}

func TestCache_AcquireFilePinsCommittedContent(t *testing.T) {
	t.Parallel()

	blobCache := cache.New(t.TempDir(), 0)
	content := []byte("committed file content")
	digest := computeDigest(content)

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("expected writer for new content")
	}

	if _, err = writer.Write(content); err != nil {
		t.Fatalf("Write() error: %v", err)
	}

	if err = writer.Close(); err != nil {
		t.Fatalf("writer Close() error: %v", err)
	}

	_ = reader.Close()

	pin, err := blobCache.AcquireFile(digest)
	if err != nil {
		t.Fatalf("AcquireFile() error: %v", err)
	}

	if pin.Size != int64(len(content)) {
		t.Errorf("size = %d, want %d", pin.Size, len(content))
	}

	got, err := xos.ReadFile(pin.Path)
	if err != nil || !bytes.Equal(got, content) {
		t.Errorf("file at path = %q (%v), want %q", got, err, content)
	}

	if err := pin.Release(); err != nil {
		t.Errorf("Release() error: %v", err)
	}
}

func TestCache_AcquireFileRefusesActiveWriter(t *testing.T) {
	t.Parallel()

	blobCache := cache.New(t.TempDir(), 0)
	content := []byte("still streaming")
	digest := computeDigest(content)

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	// Writer still open: the data is in flight and must not be exposed.
	if _, err := blobCache.AcquireFile(digest); !errors.Is(err, fault.ErrNotFound) {
		t.Fatalf("AcquireFile() with active writer: err = %v, want fault.ErrNotFound", err)
	}

	_, _ = writer.Write(content)
	_ = writer.Close()
	_ = reader.Close()
}

func TestCache_AcquireFilePinSurvivesGC(t *testing.T) {
	t.Parallel()

	// Quota of one byte: any committed blob is immediately over quota.
	blobCache := cache.New(t.TempDir(), 1)
	content := []byte("pinned against garbage collection")
	digest := computeDigest(content)

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	_, _ = writer.Write(content)
	_ = writer.Close()
	_ = reader.Close()

	pin, err := blobCache.AcquireFile(digest)
	if err != nil {
		t.Fatalf("AcquireFile() error: %v", err)
	}

	if _, err := blobCache.GarbageCollect(); err != nil {
		t.Fatalf("GarbageCollect() error: %v", err)
	}

	if _, err := xos.Stat(pin.Path); err != nil {
		t.Fatalf("pinned blob was reclaimed by GC: %v", err)
	}

	if err := pin.Release(); err != nil {
		t.Fatalf("Release() error: %v", err)
	}

	if _, err := blobCache.GarbageCollect(); err != nil {
		t.Fatalf("GarbageCollect() after release error: %v", err)
	}

	if _, err := xos.Stat(pin.Path); err == nil {
		t.Fatal("released blob survived GC despite being over quota")
	}
}

// commit writes content into the cache and drains its reader, so the entry
// is committed and unheld.
func commit(t *testing.T, blobCache *cache.Cache, content []byte) {
	t.Helper()

	reader, writer, err := blobCache.Acquire(computeDigest(content))
	if err != nil {
		t.Fatalf("Acquire() error: %v", err)
	}

	if writer == nil {
		t.Fatal("Acquire(): no writer for new content")
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		_, _ = io.ReadAll(reader)
		_ = reader.Close()
	})

	_, _ = writer.Write(content)

	if err = writer.Close(); err != nil {
		t.Fatalf("writer.Close() error: %v", err)
	}

	wg.Wait()
}

// ageDataFile sets the modification time of the data file holding content
// to when, found by its bytes so the test needs no layout.
func ageDataFile(t *testing.T, root string, content []byte, when time.Time) {
	t.Helper()

	aged := false

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != "data" {
			return err
		}

		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}

		if bytes.Equal(data, content) {
			aged = true

			return os.Chtimes(path, when, when)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if !aged {
		t.Fatal("the content's data file was not found")
	}
}

// TestCache_GC_EvictsOldestFirst: over quota by one entry, the oldest
// committed entry goes and the newer one stays, whatever their names order.
func TestCache_GC_EvictsOldestFirst(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 150)

	older := bytes.Repeat([]byte{'o'}, 100)
	newer := bytes.Repeat([]byte{'n'}, 100)

	commit(t, blobCache, older)
	commit(t, blobCache, newer)
	ageDataFile(t, root, older, time.Now().Add(-2*time.Hour))
	ageDataFile(t, root, newer, time.Now().Add(-time.Hour))

	stats, err := blobCache.GarbageCollect()
	if err != nil {
		t.Fatalf("GarbageCollect() error: %v", err)
	}

	if stats.EntriesFreed != 1 || stats.BytesFreed != 100 || stats.Remaining != 100 {
		t.Fatalf("stats %+v, want one entry of 100 bytes freed, 100 remaining", stats)
	}

	if blobCache.Exists(computeDigest(older)) {
		t.Error("the older entry survived")
	}

	if !blobCache.Exists(computeDigest(newer)) {
		t.Error("the newer entry was evicted")
	}

	// The same two the other way round: age, not name, decides.
	root = t.TempDir()
	blobCache = cache.New(root, 150)

	commit(t, blobCache, older)
	commit(t, blobCache, newer)
	ageDataFile(t, root, newer, time.Now().Add(-2*time.Hour))
	ageDataFile(t, root, older, time.Now().Add(-time.Hour))

	if _, err = blobCache.GarbageCollect(); err != nil {
		t.Fatalf("GarbageCollect() error: %v", err)
	}

	if !blobCache.Exists(computeDigest(older)) || blobCache.Exists(computeDigest(newer)) {
		t.Error("the entry aged older did not go first")
	}
}

// TestCache_ZeroDigestIsRefused: the zero digest names no content; Acquire
// and AcquireFile refuse it as ErrInvalidArgument instead of failing on the
// path they would build from it, and Exists has nothing under it.
func TestCache_ZeroDigestIsRefused(t *testing.T) {
	t.Parallel()

	blobCache := cache.New(t.TempDir(), 0)

	var none dgst.Digest

	_, _, err := blobCache.Acquire(none)
	assert.Assert(t, errors.Is(err, fault.ErrInvalidArgument), "Acquire: %v", err)

	_, err = blobCache.AcquireFile(none)
	assert.Assert(t, errors.Is(err, fault.ErrInvalidArgument), "AcquireFile: %v", err)

	assert.Assert(t, !blobCache.Exists(none))
}

// filesUnder lists the files under root, by path relative to it.
func filesUnder(t *testing.T, root string) []string {
	t.Helper()

	var files []string

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		relative, relErr := filepath.Rel(root, path)
		files = append(files, relative)

		return relErr
	})
	if err != nil {
		t.Fatal(err)
	}

	return files
}

// TestCache_GC_EvictionLeavesTheShardLockAlone: an evicted entry goes whole,
// its own lock file with it. What stays under the root is its shard's lock
// file, which is there for the next entry of the shard.
func TestCache_GC_EvictionLeavesTheShardLockAlone(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 1)

	content := []byte("over a quota of one byte")
	commit(t, blobCache, content)

	stats, err := blobCache.GarbageCollect()
	if err != nil {
		t.Fatal(err)
	}

	if stats.EntriesFreed != 1 {
		t.Fatalf("EntriesFreed = %d, want the one entry", stats.EntriesFreed)
	}

	shard := computeDigest(content).Encoded()[:2]
	want := filepath.Join(shard, ".lock")

	if left := filesUnder(t, root); len(left) != 1 || left[0] != want {
		t.Fatalf("after the eviction the root holds %d files, want the shard's lock file alone", len(left))
	}
}

// TestCache_ReadOnlyTreeServesAHit: a cache the user may read and not write,
// one mounted read-only or filled by another user, still serves what it
// holds, to a reader and to a pin. Windows keeps no such mode on a
// directory, and root writes anywhere.
func TestCache_ReadOnlyTreeServesAHit(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a tree its owner may not write")
	}

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("held by a cache nobody may write")
	commit(t, blobCache, content)

	modes := map[string]fs.FileMode{}

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		modes[path] = info.Mode().Perm()

		return os.Chmod(path, info.Mode().Perm()&^0o222)
	})
	if err != nil {
		t.Fatal(err)
	}

	// TempDir's removal writes the directories.
	t.Cleanup(func() {
		for path, mode := range modes {
			_ = os.Chmod(path, mode)
		}
	})

	reader, writer, err := blobCache.Acquire(computeDigest(content))
	if err != nil || writer != nil {
		t.Fatalf("Acquire on a read-only cache = writer %v, %v; want a reader alone", writer != nil, err)
	}

	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("the reader gave %q, %v; want the content", got, err)
	}

	assert.Check(t, reader.Close())

	pin, err := blobCache.AcquireFile(computeDigest(content))
	if err != nil {
		t.Fatalf("AcquireFile on a read-only cache: %v", err)
	}

	assert.Check(t, pin.Release())
}

// TestCache_AcquireFileOnAMissingLockFile: a pin asked of an entry whose lock
// file is gone, as an eviction that won the race leaves it, is a miss and
// makes nothing; an Acquire makes the lock file again, and the pin is then
// given.
func TestCache_AcquireFileOnAMissingLockFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("an entry that loses its lock file")
	commit(t, blobCache, content)

	digest := computeDigest(content)
	shard := filepath.Join(root, digest.Encoded()[:2])

	entries, err := os.ReadDir(shard)
	if err != nil {
		t.Fatal(err)
	}

	var lockFile string

	for _, entry := range entries {
		if !entry.IsDir() && entry.Name() != ".lock" {
			lockFile = filepath.Join(shard, entry.Name())
		}
	}

	if lockFile == "" {
		t.Fatal("the entry has no lock file beside it")
	}

	if err = os.Remove(lockFile); err != nil {
		t.Fatal(err)
	}

	before := filesUnder(t, root)

	if _, err = blobCache.AcquireFile(digest); !errors.Is(err, fault.ErrNotFound) {
		t.Fatalf("AcquireFile with the entry's lock file gone = %v, want fault.ErrNotFound", err)
	}

	if after := filesUnder(t, root); len(after) != len(before) {
		t.Fatalf("the miss changed the files under the root from %d to %d", len(before), len(after))
	}

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil || writer != nil {
		t.Fatalf("Acquire = writer %v, %v; want a reader alone", writer != nil, err)
	}

	assert.Check(t, reader.Close())

	pin, err := blobCache.AcquireFile(digest)
	if err != nil {
		t.Fatalf("AcquireFile after an Acquire: %v", err)
	}

	assert.Check(t, pin.Release())
}

// TestCache_GC_CollectsACacheWithoutLockFiles: a cache laid out with no lock
// file in its shards and none beside its entries, each entry holding its
// data and its two inner lock files, is collected like any other.
func TestCache_GC_CollectsACacheWithoutLockFiles(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 1)

	content := []byte("written under a layout with no lock files")
	commit(t, blobCache, content)

	shard := filepath.Join(root, computeDigest(content).Encoded()[:2])

	entries, err := os.ReadDir(shard)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			if err = os.Remove(filepath.Join(shard, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}

	stats, err := blobCache.GarbageCollect()
	if err != nil {
		t.Fatal(err)
	}

	if stats.EntriesFreed != 1 || stats.Remaining != 0 {
		t.Fatalf("freed %d entries, %d bytes remain; want the one entry freed", stats.EntriesFreed, stats.Remaining)
	}

	if left := filesUnder(t, root); len(left) != 1 || filepath.Base(left[0]) != ".lock" {
		t.Fatalf("after the collection the root holds %d files, want the shard's lock file alone", len(left))
	}
}

// TestCache_DataThatCannotBeOpenedIsNotWrittenAgain: only content that is not
// there is a miss. A data file that is there and cannot be opened fails the
// Acquire, which holds no lock afterwards, and is the same file afterwards.
// So it is with the write lock held, as a reader that looks holds it.
func TestCache_DataThatCannotBeOpenedIsNotWrittenAgain(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file its owner may not read")
	}

	for name, held := range map[string]bool{"write lock free": false, "write lock held": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			blobCache := cache.New(root, 0)

			content := []byte("committed, then closed to its owner")
			digest := computeDigest(content)
			commit(t, blobCache, content)

			dir := entryDir(t, root, digest)
			data := writtenFile(t, dir)

			before, err := os.Stat(data)
			if err != nil {
				t.Fatal(err)
			}

			if err = os.Chmod(data, 0); err != nil {
				t.Fatal(err)
			}

			var writeLock *flock.Lock

			if held {
				if writeLock, err = flock.TryExclusive(filepath.Join(dir, "lock.write")); err != nil {
					t.Fatal(err)
				}
			}

			reader, writer, err := blobCache.Acquire(digest)
			assert.Check(t, cmp.ErrorIs(err, fault.ErrFilesystemFailure))

			if reader != nil || writer != nil {
				t.Fatalf("Acquire = reader %v, writer %v; want neither", reader != nil, writer != nil)
			}

			if held {
				assert.Check(t, writeLock.Unlock())
			}

			assert.Check(t, cmp.Len(heldLocks(t, root), 0), "the refusal left a lock held")

			if err = os.Chmod(data, 0o600); err != nil {
				t.Fatal(err)
			}

			after, err := os.Stat(data)
			if err != nil {
				t.Fatal(err)
			}

			assert.Check(t, os.SameFile(before, after), "the data file was replaced")

			reader, writer, err = blobCache.Acquire(digest)
			if err != nil || writer != nil {
				t.Fatalf("Acquire once readable = writer %v, %v; want a reader alone", writer != nil, err)
			}

			got, err := io.ReadAll(reader)
			assert.Check(t, err)
			assert.Check(t, bytes.Equal(got, content))
			assert.Check(t, reader.Close())
		})
	}
}

// TestCache_WriteWhoseFileCannotBeOpenedIsNotJoined: a write whose file is
// there and cannot be opened fails the Acquire that would follow it. The
// Acquire holds no lock afterwards, and the write, which goes on, commits.
func TestCache_WriteWhoseFileCannotBeOpenedIsNotJoined(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file its owner may not read")
	}

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("a write whose file is closed to its owner")
	digest := computeDigest(content)

	own, writer, err := blobCache.Acquire(digest)
	if err != nil || writer == nil {
		t.Fatalf("Acquire = writer %v, %v; want a writer", writer != nil, err)
	}

	half := len(content) / 2

	if _, err = writer.Write(content[:half]); err != nil {
		t.Fatal(err)
	}

	dir := entryDir(t, root, digest)
	written := writtenFile(t, dir)

	if err = os.Chmod(written, 0); err != nil {
		t.Fatal(err)
	}

	reader, second, err := blobCache.Acquire(digest)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrFilesystemFailure))

	if reader != nil || second != nil {
		t.Fatalf("Acquire = reader %v, writer %v; want neither", reader != nil, second != nil)
	}

	// The write and its reader hold theirs; the refusal, none.
	entry, err := filepath.Rel(root, dir)
	if err != nil {
		t.Fatal(err)
	}

	assert.Check(t, cmp.DeepEqual(
		heldLocks(t, root),
		[]string{filepath.Join(entry, "lock.read"), filepath.Join(entry, "lock.write")},
	))

	if err = os.Chmod(written, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err = writer.Write(content[half:]); err != nil {
		t.Fatal(err)
	}

	assert.Check(t, writer.Close())

	got, err := io.ReadAll(own)
	assert.Check(t, err)
	assert.Check(t, bytes.Equal(got, content))
	assert.Check(t, own.Close())

	assert.Check(t, cmp.Len(heldLocks(t, root), 0), "the refusal left a lock held")
}

// writtenFile is the one file of the entry at dir that holds bytes: its data
// file, or the file of a write that is going.
func writtenFile(t *testing.T, dir string) string {
	t.Helper()

	for _, name := range entryFiles(t, dir) {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.Size() != 0 {
			return filepath.Join(dir, name)
		}
	}

	t.Fatal("the entry holds no written file")

	return ""
}

// heldLocks is the lock files under root that somebody holds, by path
// relative to it: the empty files there that cannot be locked.
func heldLocks(t *testing.T, root string) []string {
	t.Helper()

	var held []string

	for _, name := range filesUnder(t, root) {
		path := filepath.Join(root, name)

		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		if info.Size() != 0 {
			continue
		}

		lock, err := flock.TryExclusive(path)
		if err != nil {
			held = append(held, name)

			continue
		}

		_ = lock.Unlock()
	}

	return held
}

// entryDir is the directory of the one entry in digest's shard.
func entryDir(t *testing.T, root string, digest dgst.Digest) string {
	t.Helper()

	shard := filepath.Join(root, digest.Encoded()[:2])

	entries, err := os.ReadDir(shard)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(shard, entry.Name())
		}
	}

	t.Fatalf("no entry under %s", shard)

	return ""
}

// entryFiles is the names of the files in the entry at dir.
func entryFiles(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

// TestCache_ReaderOfAFailedWriteWhenAnotherCommits: a reader follows the
// write it was made on. When that write fails and another commits the same
// digest, the reader ends with ErrWriteFailure, never with the part it read
// as the whole.
func TestCache_ReaderOfAFailedWriteWhenAnotherCommits(t *testing.T) {
	t.Parallel()

	blobCache := cache.New(t.TempDir(), 0)

	content := bytes.Repeat([]byte("0123456789"), 60)
	digest := computeDigest(content)
	part := content[:len(content)/2]

	own, failing, err := blobCache.Acquire(digest)
	if err != nil || failing == nil {
		t.Fatalf("Acquire = writer %v, %v; want a writer", failing != nil, err)
	}

	if _, err = failing.Write(part); err != nil {
		t.Fatal(err)
	}

	attached, none, err := blobCache.Acquire(digest)
	if err != nil || none != nil {
		t.Fatalf("Acquire during the write = writer %v, %v; want a reader alone", none != nil, err)
	}

	// The attached reader is at the end of the part before the write fails.
	if _, err = io.ReadFull(attached, make([]byte, len(part))); err != nil {
		t.Fatal(err)
	}

	assert.Check(t, cmp.ErrorIs(failing.Close(), fault.ErrHashMismatch))

	committed, writer, err := blobCache.Acquire(digest)
	if err != nil || writer == nil {
		t.Fatalf("Acquire after the failed write = writer %v, %v; want a writer", writer != nil, err)
	}

	if _, err = writer.Write(content); err != nil {
		t.Fatal(err)
	}

	assert.NilError(t, writer.Close())

	rest, err := io.ReadAll(attached)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrWriteFailure), "the reader attached to the failed write")
	assert.Check(t, cmp.Len(rest, 0))

	got, err := io.ReadAll(own)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrWriteFailure), "the failed write's own reader, %d bytes read", len(got))

	got, err = io.ReadAll(committed)
	assert.Check(t, err)
	assert.Check(t, bytes.Equal(got, content), "the committed write's reader")

	assert.Check(t, attached.Close())
	assert.Check(t, own.Close())
	assert.Check(t, committed.Close())
}

// TestCache_ReaderOfAWriteWhoseEntryIsRemoved: the reader of a write whose
// entry is removed from outside returns ErrWriteFailure, and returns.
func TestCache_ReaderOfAWriteWhoseEntryIsRemoved(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("an entry removed under its writer")
	digest := computeDigest(content)

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil || writer == nil {
		t.Fatalf("Acquire = writer %v, %v; want a writer", writer != nil, err)
	}

	if _, err = writer.Write(content); err != nil {
		t.Fatal(err)
	}

	if err = os.RemoveAll(entryDir(t, root, digest)); err != nil {
		t.Fatal(err)
	}

	_, err = readAllInTime(t, reader)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrWriteFailure))

	assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrFilesystemFailure))
	assert.Check(t, reader.Close())
}

// TestCache_ReaderOfAWriteWithoutItsLockFiles: only a write lock that is held
// is a writer at work. One that cannot be opened ends the read with
// ErrFilesystemFailure; it is not waited on.
func TestCache_ReaderOfAWriteWithoutItsLockFiles(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("a write whose lock files are removed")
	digest := computeDigest(content)

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil || writer == nil {
		t.Fatalf("Acquire = writer %v, %v; want a writer", writer != nil, err)
	}

	if _, err = writer.Write(content); err != nil {
		t.Fatal(err)
	}

	// By name, not by size: on Windows a directory lists the file being
	// written as empty too.
	dir := entryDir(t, root, digest)

	for _, name := range []string{"lock.read", "lock.write"} {
		if err = os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	got, err := readAllInTime(t, reader)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrFilesystemFailure))
	assert.Check(t, bytes.Equal(got, content), "what was written before the fault is read")

	assert.Check(t, writer.Close())
	assert.Check(t, reader.Close())
}

// readAllInTime is io.ReadAll, failing the test when the read has not
// returned within five seconds.
func readAllInTime(t *testing.T, reader io.Reader) ([]byte, error) {
	t.Helper()

	const limit = 5 * time.Second

	type result struct {
		data []byte
		err  error
	}

	done := make(chan result, 1)

	go func() {
		data, err := io.ReadAll(reader)
		done <- result{data: data, err: err}
	}()

	select {
	case got := <-done:
		return got.data, got.err
	case <-time.After(limit):
		t.Fatalf("the read had not returned after %s", limit)

		return nil, nil
	}
}

// TestCache_ReaderThatCannotLookIsNotToldTheWriteFailed: a reader that cannot
// look at the entry's names has not learned how the write ended. It says
// ErrFilesystemFailure, and the write, which goes on, commits.
func TestCache_ReaderThatCannotLookIsNotToldTheWriteFailed(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory its owner may not search")
	}

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("a write whose entry cannot be looked at")
	digest := computeDigest(content)

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil || writer == nil {
		t.Fatalf("Acquire = writer %v, %v; want a writer", writer != nil, err)
	}

	if _, err = writer.Write(content); err != nil {
		t.Fatal(err)
	}

	dir := entryDir(t, root, digest)

	if err = os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	_, err = readAllInTime(t, reader)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrFilesystemFailure))
	assert.Check(t, !errors.Is(err, fault.ErrWriteFailure), "the write has not failed: %v", err)

	if err = os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	assert.Check(t, writer.Close())
	assert.Check(t, reader.Close())

	committed, none, err := blobCache.Acquire(digest)
	if err != nil || none != nil {
		t.Fatalf("Acquire after the commit = writer %v, %v; want a reader alone", none != nil, err)
	}

	got, err := io.ReadAll(committed)
	assert.Check(t, err)
	assert.Check(t, bytes.Equal(got, content))
	assert.Check(t, committed.Close())
}

// TestCache_ReaderSettlesTheEndUnderTheEntryLock: a reader that sees its write
// ended looks again under the entry's lock, where a writer changes the names.
// Here the test changes them under that lock: the file leaves its temporary
// name, which alone reads as a failed write, and has the data name before the
// lock is let go. The reader waits for the lock, and ends with the content.
func TestCache_ReaderSettlesTheEndUnderTheEntryLock(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := bytes.Repeat([]byte("0123456789"), 60)
	digest := computeDigest(content)

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil || writer == nil {
		t.Fatalf("Acquire = writer %v, %v; want a writer", writer != nil, err)
	}

	if _, err = writer.Write(content); err != nil {
		t.Fatal(err)
	}

	dir := entryDir(t, root, digest)

	entryLock, err := flock.Exclusive(dir + ".lock")
	if err != nil {
		t.Fatal(err)
	}

	aside := filepath.Join(dir, "aside")
	if err = os.Rename(filepath.Join(dir, "_data"), aside); err != nil {
		t.Fatal(err)
	}

	type result struct {
		data []byte
		err  error
	}

	done := make(chan result, 1)

	go func() {
		data, readErr := io.ReadAll(reader)
		done <- result{data: data, err: readErr}
	}()

	select {
	case got := <-done:
		t.Fatalf("the read ended with the entry's lock held: %d bytes, %v", len(got.data), got.err)
	case <-time.After(300 * time.Millisecond):
	}

	if err = os.Rename(aside, filepath.Join(dir, "data")); err != nil {
		t.Fatal(err)
	}

	assert.Check(t, entryLock.Unlock())

	select {
	case got := <-done:
		assert.Check(t, got.err)
		assert.Check(t, bytes.Equal(got.data, content))
	case <-time.After(5 * time.Second):
		t.Fatal("the read had not returned 5 s after the entry's lock was let go")
	}

	// The writer's file is no longer at the name it renames.
	assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrFilesystemFailure))
	assert.Check(t, reader.Close())
}

// abandoned is what the child of TestCache_ReaderOfAWriterThatDied writes the
// first half of.
func abandoned() []byte {
	return bytes.Repeat([]byte("abandoned "), 60)
}

// abandon is the child: it takes the write of abandoned, writes its first
// half, says "written", and waits to be killed with the write open.
func abandon() int {
	content := abandoned()

	_, writer, err := cache.New(os.Getenv(rootEnv), 0).Acquire(computeDigest(content))
	if err != nil || writer == nil {
		return 1
	}

	if _, err = writer.Write(content[:len(content)/2]); err != nil {
		return 1
	}

	_, _ = os.Stdout.WriteString("written\n")
	_, _ = io.Copy(io.Discard, os.Stdin)

	return 0
}

// abandoning starts the child that abandons a write under root, and returns
// once the child has written the first half of abandoned and holds the write.
func abandoning(t *testing.T, root string) *exec.Cmd {
	t.Helper()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), exe)
	cmd.Stderr = os.Stderr

	cmd.Env = append(os.Environ(), childEnv+"=abandon", rootEnv+"="+root)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	if line, saidErr := bufio.NewReader(stdout).ReadString('\n'); saidErr != nil || line != "written\n" {
		t.Fatalf("the child said %q, %v; want \"written\"", line, saidErr)
	}

	return cmd
}

// TestCache_ReaderOfAWriterThatDied: a writer that dies leaves its temporary
// file and frees its lock. The reader attached to it ends with
// ErrWriteFailure, and does not wait for a commit that will not come.
func TestCache_ReaderOfAWriterThatDied(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cmd := abandoning(t, root)
	content := abandoned()

	reader, none, err := cache.New(root, 0).Acquire(computeDigest(content))
	if err != nil || none != nil {
		t.Fatalf("Acquire during the child's write = writer %v, %v; want a reader alone", none != nil, err)
	}

	if _, err = io.ReadFull(reader, make([]byte, len(content)/2)); err != nil {
		t.Fatal(err)
	}

	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	_ = cmd.Wait()

	rest, err := readAllInTime(t, reader)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrWriteFailure))
	assert.Check(t, cmp.Len(rest, 0))
	assert.Check(t, reader.Close())
}

// TestCache_WriteWhoseFileIsGoneIsJoinedAsAFailedWrite: a write lock that is
// held with no file left, here by a writer whose file was removed under it,
// is a write that failed. Acquire returns a reader alone, which says so and
// holds no lock; once the lock is free, the next Acquire writes.
func TestCache_WriteWhoseFileIsGoneIsJoinedAsAFailedWrite(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("a write whose file is removed under it")
	digest := computeDigest(content)

	own, writer, err := blobCache.Acquire(digest)
	if err != nil || writer == nil {
		t.Fatalf("Acquire = writer %v, %v; want a writer", writer != nil, err)
	}

	if _, err = writer.Write(content); err != nil {
		t.Fatal(err)
	}

	dir := entryDir(t, root, digest)

	if err = os.Remove(writtenFile(t, dir)); err != nil {
		t.Fatal(err)
	}

	joined, second, err := blobCache.Acquire(digest)
	if err != nil || joined == nil || second != nil {
		t.Fatalf("Acquire = reader %v, writer %v, %v; want a reader alone", joined != nil, second != nil, err)
	}

	_, err = readAllInTime(t, joined)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrWriteFailure))
	assert.Check(t, joined.Close())

	// The write and its own reader hold theirs; the one that joined, none.
	entry, err := filepath.Rel(root, dir)
	if err != nil {
		t.Fatal(err)
	}

	assert.Check(t, cmp.DeepEqual(
		heldLocks(t, root),
		[]string{filepath.Join(entry, "lock.read"), filepath.Join(entry, "lock.write")},
	))

	assert.Check(t, cmp.ErrorIs(writer.Close(), fault.ErrFilesystemFailure))

	_, err = readAllInTime(t, own)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrWriteFailure))
	assert.Check(t, own.Close())
	assert.Check(t, cmp.Len(heldLocks(t, root), 0), "a lock is still held")

	reader, writer, err := blobCache.Acquire(digest)
	if err != nil || writer == nil {
		t.Fatalf("Acquire after the failed write = writer %v, %v; want a writer", writer != nil, err)
	}

	if _, err = writer.Write(content); err != nil {
		t.Fatal(err)
	}

	assert.Check(t, writer.Close())

	got, err := readAllInTime(t, reader)
	assert.Check(t, err)
	assert.Check(t, bytes.Equal(got, content))
	assert.Check(t, reader.Close())
}

// lookAt holds the write lock of the entry at dir as a reader that looks how
// its write ended holds it, shared, until the test lets it go or ends.
func lookAt(t *testing.T, dir string) *flock.Lock {
	t.Helper()

	look, err := flock.TryShared(filepath.Join(dir, "lock.write"))
	if err != nil {
		t.Fatalf("the write lock, shared: %v", err)
	}

	t.Cleanup(func() { _ = look.Unlock() })

	return look
}

// acquired is what an Acquire returned.
type acquired struct {
	reader io.ReadCloser
	writer io.WriteCloser
	err    error
}

// acquireDuring calls Acquire with look held, lets look go once the call has
// had the time to meet it, and returns what the call returned.
func acquireDuring(t *testing.T, blobCache *cache.Cache, digest dgst.Digest, look *flock.Lock) acquired {
	t.Helper()

	const (
		met   = 100 * time.Millisecond
		limit = 5 * time.Second
	)

	done := make(chan acquired, 1)

	go func() {
		reader, writer, err := blobCache.Acquire(digest)
		done <- acquired{reader: reader, writer: writer, err: err}
	}()

	time.Sleep(met)

	assert.Check(t, look.Unlock())

	select {
	case got := <-done:
		return got
	case <-time.After(limit):
		t.Fatalf("Acquire had not returned %s after the look ended", limit)

		return acquired{}
	}
}

// TestCache_AcquireDuringAReadersLook: a reader that looks how its write ended
// holds the write lock for an instant when no writer has it. An Acquire that
// arrives then is not told a writer is at work: nobody is writing, and it
// writes.
func TestCache_AcquireDuringAReadersLook(t *testing.T) {
	t.Parallel()

	t.Run("at a dead writer's file", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		cmd := abandoning(t, root)
		content := abandoned()
		digest := computeDigest(content)
		blobCache := cache.New(root, 0)

		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}

		_ = cmd.Wait()

		dir := entryDir(t, root, digest)
		writeLock := filepath.Join(dir, "lock.write")

		// The dead writer's lock is free once the system has let it go.
		for start := time.Now(); ; time.Sleep(time.Millisecond) {
			lock, err := flock.TryExclusive(writeLock)
			if err == nil {
				_ = lock.Unlock()

				break
			}

			if time.Since(start) > 5*time.Second {
				t.Fatalf("the dead writer's lock was not free after 5 s: %v", err)
			}
		}

		if _, err := os.Stat(filepath.Join(dir, "_data")); err != nil {
			t.Fatalf("the dead writer's file: %v", err)
		}

		got := acquireDuring(t, blobCache, digest, lookAt(t, dir))
		if got.err != nil || got.writer == nil {
			t.Fatalf("Acquire during the look = writer %v, %v; want a writer", got.writer != nil, got.err)
		}

		if _, err := got.writer.Write(content); err != nil {
			t.Fatal(err)
		}

		assert.Check(t, got.writer.Close())

		read, err := readAllInTime(t, got.reader)
		assert.Check(t, err)
		assert.Check(t, bytes.Equal(read, content))
		assert.Check(t, got.reader.Close())
	})

	t.Run("with no file left", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		blobCache := cache.New(root, 0)

		content := []byte("a write that failed and left no file")
		digest := computeDigest(content)

		own, failing, err := blobCache.Acquire(digest)
		if err != nil || failing == nil {
			t.Fatalf("Acquire = writer %v, %v; want a writer", failing != nil, err)
		}

		if _, err = failing.Write(content[:4]); err != nil {
			t.Fatal(err)
		}

		assert.Check(t, cmp.ErrorIs(failing.Close(), fault.ErrHashMismatch))
		assert.Check(t, own.Close())

		got := acquireDuring(t, blobCache, digest, lookAt(t, entryDir(t, root, digest)))
		if got.err != nil || got.writer == nil {
			t.Fatalf("Acquire during the look = writer %v, %v; want a writer", got.writer != nil, got.err)
		}

		if _, err = got.writer.Write(content); err != nil {
			t.Fatal(err)
		}

		assert.Check(t, got.writer.Close())

		read, err := readAllInTime(t, got.reader)
		assert.Check(t, err)
		assert.Check(t, bytes.Equal(read, content))
		assert.Check(t, got.reader.Close())
	})
}

// TestCache_AcquireFileDuringAReadersLook: a reader's look at the write lock
// of content that is committed is no writer, and the content is pinned.
func TestCache_AcquireFileDuringAReadersLook(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	blobCache := cache.New(root, 0)

	content := []byte("committed, and looked at")
	digest := computeDigest(content)

	commit(t, blobCache, content)

	look := lookAt(t, entryDir(t, root, digest))

	type pinned struct {
		pin *cache.PinnedFile
		err error
	}

	done := make(chan pinned, 1)

	go func() {
		pin, err := blobCache.AcquireFile(digest)
		done <- pinned{pin: pin, err: err}
	}()

	time.Sleep(100 * time.Millisecond)

	assert.Check(t, look.Unlock())

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("AcquireFile during the look: %v", got.err)
		}

		assert.Check(t, cmp.Equal(got.pin.Size, int64(len(content))))
		assert.Check(t, got.pin.Release())
	case <-time.After(5 * time.Second):
		t.Fatal("AcquireFile had not returned 5 s after the look ended")
	}
}

// TestCache_ReadersLookTogether: a reader's look at the write lock is shared.
// One reader's does not keep another from learning that its writer died: here
// the test holds the lock as a reader that looks does, for the whole read.
func TestCache_ReadersLookTogether(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cmd := abandoning(t, root)
	content := abandoned()
	digest := computeDigest(content)

	reader, none, err := cache.New(root, 0).Acquire(digest)
	if err != nil || none != nil {
		t.Fatalf("Acquire during the child's write = writer %v, %v; want a reader alone", none != nil, err)
	}

	if _, err = io.ReadFull(reader, make([]byte, len(content)/2)); err != nil {
		t.Fatal(err)
	}

	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	_ = cmd.Wait()

	dir := entryDir(t, root, digest)

	// The dead writer's lock is shared once the system has let it go.
	var look *flock.Lock

	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		if look, err = flock.TryShared(filepath.Join(dir, "lock.write")); err == nil {
			break
		}

		if time.Since(start) > 5*time.Second {
			t.Fatalf("the dead writer's lock was not free after 5 s: %v", err)
		}
	}

	rest, err := readAllInTime(t, reader)
	assert.Check(t, cmp.ErrorIs(err, fault.ErrWriteFailure))
	assert.Check(t, cmp.Len(rest, 0))
	assert.Check(t, reader.Close())
	assert.Check(t, look.Unlock())
}
