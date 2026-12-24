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

package content

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.farcloser.world/integrity/digest"
	"go.farcloser.world/xos"

	"github.com/mycophonic/primordium/bytesize"
	"github.com/mycophonic/primordium/fault"
	"github.com/mycophonic/primordium/filesystem"
	"github.com/mycophonic/primordium/store/cache"
	"github.com/mycophonic/primordium/store/index"
)

// stagingDir holds in-flight digest-less fetches. It sits beside the cache
// rather than inside it: the GC walks the cache root treating every child as a
// shard bucket, and a staging directory there would be walked as one.
const (
	stagingDir = "staging"
	// confirmSize is the width of the confirmation that opens each index value.
	confirmSize = 8
	// digestSize is the room an index value keeps for a digest: the size of
	// the widest algorithm in algorithmToID. It is part of the index's
	// format: under another, every index written before is discarded.
	digestSize = 64
)

// errFmtFetch wraps a failed FetchFunc invocation.
const errFmtFetch = "%w: fetch: %w"

// stageBufferSize is the copy buffer of a stage, which every concurrent
// stage holds: measured on a 64 MiB blob, 1 MiB hashes as fast as any size
// below it and twice as fast as 16 MiB, which no longer fits the caches.
const stageBufferSize = bytesize.MiB

// algorithmToID maps digest algorithms to stable numeric identifiers for
// on-disk index records. These IDs are a persistence contract owned by this
// package — existing values must never be changed or reassigned.
//
//nolint:gochecknoglobals // Package-level persistence registry.
var algorithmToID = map[digest.Algorithm]uint8{
	digest.SHA1:       1,
	digest.SHA256:     2,
	digest.SHA384:     3,
	digest.SHA512:     4,
	digest.BLAKE2b256: 5,
	digest.BLAKE2b512: 6,
	digest.BLAKE3256:  7,
}

// algorithmFromID is the reverse of algorithmToID.
//
//nolint:gochecknoglobals // Package-level persistence registry.
var algorithmFromID = map[uint8]digest.Algorithm{
	1: digest.SHA1,
	2: digest.SHA256,
	3: digest.SHA384,
	4: digest.SHA512,
	5: digest.BLAKE2b256,
	6: digest.BLAKE2b512,
	7: digest.BLAKE3256,
}

// indexable refuses a caller's digest under an algorithm the index has no
// identifier for. The zero digest is none, and passes.
func indexable(dgst digest.Digest) error {
	if dgst.IsZero() {
		return nil
	}

	if _, ok := algorithmToID[dgst.Algorithm()]; !ok {
		return fmt.Errorf("%w: digest algorithm %s", fault.ErrInvalidArgument, dgst.Algorithm())
	}

	return nil
}

// FetchFunc retrieves content from an external source.
// Called only on cache miss.
type FetchFunc func() (io.ReadCloser, error)

// Options configures a content store.
type Options struct {
	// InitialCap is the initial bucket count for the index.
	// Zero means default (1024).
	InitialCap uint64
	// MaxCap is the maximum bucket count the index may grow to.
	// Zero means unlimited.
	MaxCap uint64
	// Quota is the disk space quota for the cache in bytes.
	// Zero means default (50GB).
	Quota int64
}

// Store provides identifier-based lookup over a content-addressed Cache.
// It maps arbitrary identifiers (URLs, keys) to cached content via an
// mmap'd flat-file index.
type Store struct {
	cache *cache.Cache
	idx   *index.Index
	// root is the store directory, used to stage digest-less fetches on the
	// same filesystem as the cache they are about to be written into.
	root string
	wg   sync.WaitGroup
}

// New creates a content store under root, using root/cache for the
// content-addressed blob cache and root/index.dat for the flat-file index.
// An index of another format, or a corrupt one, is discarded: the blobs stay,
// and each identifier is fetched again once. Close must be called when the
// store is no longer needed.
func New(root string, opts *Options) (*Store, error) {
	idxOpts := &index.Options{
		ValSize: confirmSize + 1 + digestSize,
	}

	var quota int64

	if opts != nil {
		idxOpts.InitialCap = opts.InitialCap
		idxOpts.MaxCap = opts.MaxCap
		quota = opts.Quota
	}

	path := filepath.Join(root, "index.dat")

	idx, err := index.New(path, idxOpts)
	if errors.Is(err, fault.ErrInvalidArgument) {
		// The index only maps identifiers to blobs the cache holds by digest:
		// one of another format, or corrupt, costs a fetch per identifier to
		// rebuild, where a refusal would cost the consumer its cache directory.
		slog.Warn("content index discarded, identifiers will be fetched again", "path", path, "error", err)

		for _, stale := range []string{path, path + ".journal"} {
			_ = os.Remove(stale)
		}

		idx, err = index.New(path, idxOpts)
	}

	if err != nil {
		return nil, fmt.Errorf("index: %w", err)
	}

	return &Store{
		cache: cache.New(filepath.Join(root, "cache"), quota),
		idx:   idx,
		root:  root,
	}, nil
}

// Close waits for in-flight background writes to complete, then releases
// resources held by the store.
func (s *Store) Close() error {
	s.wg.Wait()

	//nolint:wrapcheck // this module's errors are classified at their source
	return s.idx.Close()
}

// GarbageCollect reclaims disk space from the cache by removing blobs
// that exceed the quota.
func (s *Store) GarbageCollect() (cache.GCStats, error) {
	//nolint:wrapcheck // this module's errors are classified at their source
	return s.cache.GarbageCollect()
}

// Acquire returns cached content for the given identifier, or fetches it on cache miss.
//
// With a digest, content streams directly into cache and the reader is returned
// immediately — the caller can read while the fetch is still in progress.
// Without one, the index is consulted for a previously stored digest. If neither
// is available, content is buffered to compute the digest before caching.
//
// A digest is taken under SHA-1, SHA-256, SHA-384, SHA-512, BLAKE2b-256,
// BLAKE2b-512 or BLAKE3-256; one under another algorithm is
// ErrInvalidArgument, and nothing is fetched.
//
// The returned reader must be closed by the caller.
func (s *Store) Acquire(identifier string, dgst digest.Digest, fetch FetchFunc) (io.ReadCloser, time.Time, error) {
	if err := indexable(dgst); err != nil {
		return nil, time.Time{}, err
	}

	place := slotOf(identifier)

	// One lookup: its timestamp is kept on a hit, and a matching entry is not
	// written again.
	rec, indexedDgst, err := s.lookup(place)
	if err != nil {
		return nil, time.Time{}, err
	}

	if !indexedDgst.IsZero() {
		slog.Debug("index hit", "identifier", identifier, "digest", indexedDgst.String())
	} else {
		slog.Debug("index miss", "identifier", identifier)
	}

	// (a) Caller provided a digest — go straight to cache.
	if !dgst.IsZero() {
		slog.Debug("using caller digest", "identifier", identifier, "digest", dgst.String())

		return s.fetchWithDigest(place, dgst, indexedDgst, rec.Timestamp, fetch)
	}

	// (b) No caller digest — use the indexed one if available.
	if !indexedDgst.IsZero() {
		slog.Debug("using indexed digest", "identifier", identifier, "digest", indexedDgst.String())

		return s.fetchWithDigest(place, indexedDgst, indexedDgst, rec.Timestamp, fetch)
	}

	// (c) No digest, no index entry — fetch, hash, cache.
	slog.Debug("no digest available, will fetch and hash", "identifier", identifier)

	return s.fetchAndHash(place, fetch)
}

// AcquireFile is Acquire for consumers that need the blob as a complete,
// immutable, GC-pinned file on disk rather than a stream — attaching a
// cached blob to a virtual machine as a read-only block device is the
// motivating case. The returned pin must be held (and then Released) for as
// long as the file is in use.
//
// On a hit this costs an index lookup and a lock acquisition; no content is
// read. On a miss it drives fetch to COMPLETION first — a file consumer
// cannot tail an in-flight fetch, so the digest-less path stages, hashes and
// commits synchronously — and then pins the committed blob.
//
// A digest is taken, and refused, as Acquire does.
func (s *Store) AcquireFile(
	identifier string, dgst digest.Digest, fetch FetchFunc,
) (*cache.PinnedFile, error) {
	place := slotOf(identifier)

	resolved := dgst
	if resolved.IsZero() {
		var err error

		_, resolved, err = s.lookup(place)
		if err != nil {
			return nil, err
		}
	}

	// Warm path: the blob is committed and merely needs pinning.
	if !resolved.IsZero() {
		pin, err := s.cache.AcquireFile(resolved)
		if err == nil {
			return pin, nil
		}

		if !errors.Is(err, fault.ErrNotFound) {
			//nolint:wrapcheck // cache errors already carry fault sentinels
			return nil, err
		}
	}

	// Miss. With a digest in hand (caller-provided, or indexed but its blob
	// reclaimed), the regular Acquire fetches and verifies through the cache
	// pipe; draining the reader waits for the rename-commit.
	if !resolved.IsZero() {
		reader, _, err := s.Acquire(identifier, dgst, fetch)
		if err != nil {
			return nil, err
		}

		_, copyErr := io.Copy(io.Discard, reader)
		if copyErr != nil {
			_ = reader.Close()

			return nil, fmt.Errorf("%w: completing fetch: %w", fault.ErrWriteFailure, copyErr)
		}

		// Pin while the reader's shared read lock is still held: releasing
		// it first would open a window for GC to reclaim the freshly
		// committed blob before the pin lands.
		pin, pinErr := s.cache.AcquireFile(resolved)
		_ = reader.Close()

		//nolint:wrapcheck // cache errors already carry fault sentinels
		return pin, pinErr
	}

	// Digest-less miss: stage/hash/commit/pin synchronously. Acquire's own
	// digest-less path commits in a background goroutine after its reader
	// drains, which would leave this function racing the index write.
	return s.commitDigestless(place, fetch)
}

// Invalidate removes the index entry for the given identifier.
// The next Acquire for this identifier will be a cache miss, triggering a fresh fetch.
// Cached content blobs are not removed — they may be shared by other identifiers
// and will be cleaned up by Cache garbage collection.
func (s *Store) Invalidate(identifier string) error {
	place := slotOf(identifier)

	// Another identifier's entry under the same key is not ours to remove.
	if _, dgst, err := s.lookup(place); err != nil || dgst.IsZero() {
		return err
	}

	if _, err := s.idx.Delete(place.key); err != nil {
		return fmt.Errorf("%w: invalidate: %w", fault.ErrFilesystemFailure, err)
	}

	return nil
}

// commitDigestless fetches, stages, hashes, commits, and pins a digest-less
// blob. It is fetchAndHash minus the streaming reader: everything happens
// synchronously, and the blob is pinned before the fetch's read lock is
// released so GC cannot reclaim it in between. The index write is
// best-effort: the pin is valid without it, and a missed entry only costs a
// refetch on some later call.
func (s *Store) commitDigestless(place slot, fetch FetchFunc) (*cache.PinnedFile, error) {
	source, err := fetch()
	if err != nil {
		return nil, fmt.Errorf(errFmtFetch, fault.ErrReadFailure, err)
	}

	staged, dgst, err := s.stage(source)
	_ = source.Close()

	if err != nil {
		return nil, err
	}

	defer func() { _ = staged.Close() }()

	reader, writer, err := s.cache.Acquire(dgst)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", fault.ErrFilesystemFailure, err)
	}

	if writer != nil {
		_, writeErr := io.Copy(writer, staged)
		closeErr := writer.Close()

		if writeErr != nil || closeErr != nil {
			_ = reader.Close()

			return nil, fmt.Errorf("%w: committing staged blob: %w", fault.ErrWriteFailure,
				errors.Join(writeErr, closeErr))
		}
	} else {
		// Another writer got there first (concurrent fetch of identical
		// content): draining the reader waits for its commit.
		_, copyErr := io.Copy(io.Discard, reader)
		if copyErr != nil {
			_ = reader.Close()

			return nil, fmt.Errorf("%w: waiting for concurrent commit: %w", fault.ErrWriteFailure, copyErr)
		}
	}

	// Pin while the reader's shared read lock still protects the entry from
	// GC; only then let the reader go.
	pin, pinErr := s.cache.AcquireFile(dgst)
	_ = reader.Close()

	if pinErr != nil {
		//nolint:wrapcheck // cache errors already carry fault sentinels
		return nil, pinErr
	}

	if err := s.idx.Put(place.key, encodeValue(place, dgst), time.Now().UnixNano()); err != nil {
		slog.Warn("index write failed after commit", "digest", dgst.String(), "err", err)
	}

	return pin, nil
}

// fetchWithDigest acquires content from cache by digest.
// On cache hit (writer == nil), returns the reader immediately.
// On cache miss (writer != nil), starts a background fetch that streams
// through the cache pipe — the reader is returned immediately and receives
// data as the fetch progresses.
// The index is only written when the entry is missing or maps to a different digest.
// indexedDgst/indexedTS are the previously stored digest and timestamp (indexedDgst may be zero).
func (s *Store) fetchWithDigest(
	place slot,
	dgst digest.Digest,
	indexedDgst digest.Digest,
	indexedTS int64,
	fetch FetchFunc,
) (io.ReadCloser, time.Time, error) {
	reader, writer, err := s.cache.Acquire(dgst)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: %w", fault.ErrFilesystemFailure, err)
	}

	encodedDgst := encodeValue(place, dgst)

	if writer != nil {
		slog.Debug("cache miss, fetching", "digest", dgst.String())

		now := time.Now()

		source, fetchErr := fetch()
		if fetchErr != nil {
			_ = reader.Close()
			_ = writer.Close()

			return nil, time.Time{}, fmt.Errorf("%w: fetch: %w", fault.ErrReadFailure, fetchErr)
		}

		s.wg.Go(func() {
			_, copyErr := io.Copy(writer, source)
			_ = source.Close()

			// Index BEFORE the writer's commit-and-unlock: readers only see
			// EOF once Close releases the write lock, so a drained reader is
			// guaranteed to observe the index entry. The mapping stays valid
			// even if Close then fails — an entry pointing at an absent blob
			// is the same recoverable state a GC-reclaimed blob leaves.
			if copyErr == nil {
				_ = s.idx.Put(place.key, encodedDgst, now.UnixNano())
			}

			closeErr := writer.Close()

			if copyErr == nil && closeErr == nil {
				slog.Debug("background write complete", "digest", dgst.String())
			} else {
				slog.Warn("background write failed", "digest", dgst.String(),
					"copy_err", copyErr, "close_err", closeErr)
			}
		})

		return reader, now, nil
	}

	slog.Debug("cache hit", "digest", dgst.String())

	// Cache hit — preserve existing timestamp if the index already matches.
	if dgst == indexedDgst {
		return reader, time.Unix(0, indexedTS), nil
	}

	// Index missing or maps to a different digest — update it.
	now := time.Now()
	_ = s.idx.Put(place.key, encodedDgst, now.UnixNano())

	return reader, now, nil
}

// fetchAndHash handles the miss path when the digest is unknown.
// Content is buffered to compute the digest, then written to cache.
func (s *Store) fetchAndHash(
	place slot,
	fetch FetchFunc,
) (io.ReadCloser, time.Time, error) {
	slog.Debug("fetching without digest (will stage and hash)")

	source, err := fetch()
	if err != nil {
		return nil, time.Time{}, fmt.Errorf(errFmtFetch, fault.ErrReadFailure, err)
	}

	staged, dgst, err := s.stage(source)
	_ = source.Close()

	if err != nil {
		return nil, time.Time{}, err
	}

	slog.Debug("computed digest", "digest", dgst.String())

	reader, writer, err := s.cache.Acquire(dgst)
	if err != nil {
		_ = staged.Close()

		return nil, time.Time{}, fmt.Errorf("%w: %w", fault.ErrFilesystemFailure, err)
	}

	now := time.Now()
	encodedDgst := encodeValue(place, dgst)

	if writer != nil {
		s.wg.Go(func() {
			// Closing the staged file drops the last reference to an
			// already-unlinked inode, so the space is returned here.
			defer func() { _ = staged.Close() }()

			_, writeErr := io.Copy(writer, staged)

			// Index before Close — see fetchWithDigest: drained readers must
			// be guaranteed to observe the entry.
			if writeErr == nil {
				_ = s.idx.Put(place.key, encodedDgst, now.UnixNano())
			}

			closeErr := writer.Close()

			if writeErr == nil && closeErr == nil {
				slog.Debug("staged write complete", "digest", dgst.String())
			} else {
				slog.Warn("staged write failed", "digest", dgst.String(),
					"write_err", writeErr, "close_err", closeErr)
			}
		})

		return reader, now, nil
	}

	_ = staged.Close()

	slog.Debug("blob already cached", "digest", dgst.String())

	// Blob exists but index is missing (e.g. prior incomplete run).
	_ = s.idx.Put(place.key, encodedDgst, now.UnixNano())

	return reader, now, nil
}

// stage writes source to a scratch file while hashing it, and returns that file
// rewound to the start together with the content digest.
//
// A digest-less fetch cannot be addressed until it has been read to the end, so
// the bytes have to live somewhere in the meantime. On disk rather than in
// memory: callers hand this path arbitrarily large blobs (a flattened container
// rootfs, for instance), and buffering those in RAM makes peak memory track
// content size — several times the blob once the growing []byte is counted.
// Staging keeps it flat regardless of size.
//
// The scratch file is unlinked immediately after creation and used only through
// the open descriptor. Nothing has to clean it up: the kernel frees the space
// when the descriptor closes, including when the process is killed mid-fetch,
// so there is no stale-file sweep and no interference between concurrent
// callers. It lives under the store root so it lands on the same filesystem as
// the cache — the space it needs is space the cache was about to need anyway.
func (s *Store) stage(source io.Reader) (*os.File, digest.Digest, error) {
	dir := filepath.Join(s.root, stagingDir)
	if err := os.MkdirAll(dir, filesystem.DirPermissionsPrivate); err != nil {
		return nil, digest.Digest{}, fmt.Errorf("%w: staging dir: %w", fault.ErrFilesystemFailure, err)
	}

	file, err := xos.CreateTemp(dir, "blob-*")
	if err != nil {
		return nil, digest.Digest{}, fmt.Errorf("%w: staging file: %w", fault.ErrFilesystemFailure, err)
	}

	if err = os.Remove(file.Name()); err != nil {
		// The unlink-on-create contract above no longer holds for this file:
		// nothing else will ever remove it, so at least leave a trace.
		slog.Warn("failed to unlink staging file, it will persist after close",
			"path", file.Name(), "err", err)
	}

	hasher := digest.BLAKE3256.NewHash()

	written, err := io.CopyBuffer(io.MultiWriter(file, hasher), source, make([]byte, stageBufferSize))
	if err != nil {
		_ = file.Close()

		return nil, digest.Digest{}, fmt.Errorf("%w: read: %w", fault.ErrReadFailure, err)
	}

	slog.Debug("content staged, computing digest", "size", written)

	if _, err = file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()

		return nil, digest.Digest{}, fmt.Errorf("%w: rewind staging file: %w", fault.ErrFilesystemFailure, err)
	}

	return file, hasher.Digest(), nil
}

// encodeValue is the index value for a digest under place:
// [confirm:8][algID:1][rawDigest:N].
func encodeValue(place slot, dgst digest.Digest) []byte {
	algID, ok := algorithmToID[dgst.Algorithm()]
	if !ok {
		panic(fmt.Sprintf("unknown algorithm: %s", dgst.Algorithm()))
	}

	raw := dgst.Bytes()

	val := make([]byte, confirmSize+1+len(raw))
	binary.BigEndian.PutUint64(val, place.confirm)
	val[confirmSize] = algID
	copy(val[confirmSize+1:], raw)

	return val
}

// decodeValue is the confirmation and the digest an index value encodes.
func decodeValue(value []byte) (uint64, digest.Digest, error) {
	if len(value) < confirmSize+1 {
		return 0, digest.Digest{}, fmt.Errorf("%w: index value of %d bytes", fault.ErrInvalidArgument, len(value))
	}

	confirm := binary.BigEndian.Uint64(value)
	value = value[confirmSize:]

	algID := value[0]
	if algID == 0 {
		return 0, digest.Digest{}, fmt.Errorf("%w: zero algorithm ID", fault.ErrInvalidArgument)
	}

	alg, ok := algorithmFromID[algID]
	if !ok {
		return 0, digest.Digest{}, fmt.Errorf("%w: unknown algorithm ID %d", fault.ErrInvalidArgument, algID)
	}

	size := alg.Size()
	if len(value) < 1+size {
		return 0, digest.Digest{}, fmt.Errorf("%w: value too short for %s: need %d, have %d",
			fault.ErrInvalidArgument, alg, 1+size, len(value))
	}

	dgst, err := digest.New(alg, value[1:1+size])
	if err != nil {
		return 0, digest.Digest{}, fmt.Errorf("%w: %w", fault.ErrInvalidArgument, err)
	}

	return confirm, dgst, nil
}

// slot is where an identifier lives in the index. key, the first 64 bits of
// the identifier's BLAKE2b-256, picks the record; confirm, the next 64, says
// whose record it is, since two identifiers can share a key.
type slot struct {
	key     uint64
	confirm uint64
}

func slotOf(identifier string) slot {
	sum := digest.BLAKE2b256.Of([]byte(identifier)).Bytes()

	return slot{
		key:     binary.BigEndian.Uint64(sum[:confirmSize]),
		confirm: binary.BigEndian.Uint64(sum[confirmSize : 2*confirmSize]),
	}
}

// lookup is the identifier's record and digest, or a zero record and a zero
// digest when the index has none for it: no record under its key, or
// another identifier's, which the next write replaces.
func (s *Store) lookup(place slot) (index.Record, digest.Digest, error) {
	rec, found, err := s.idx.Get(place.key)
	if err != nil {
		return index.Record{}, digest.Digest{}, fmt.Errorf("%w: %w", fault.ErrReadFailure, err)
	}

	if !found {
		return index.Record{}, digest.Digest{}, nil
	}

	confirm, dgst, err := decodeValue(rec.Value)
	if err != nil || confirm != place.confirm {
		return index.Record{}, digest.Digest{}, nil //nolint:nilerr // an unreadable record is no record, and is written over
	}

	return rec, dgst, nil
}
