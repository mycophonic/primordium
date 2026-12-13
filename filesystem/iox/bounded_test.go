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

package iox_test

// The bounded check: every sequence of up to three calls, over every small
// stream, buffer size and source (one that returns all it can, one that
// returns a byte at a time), held to the contract after every call. Sizes sit
// at and around the edges: empty, one, the buffer's size and past it, the
// stream's end and past it.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/mycophonic/primordium/filesystem/iox"
)

var (
	errWrite = errors.New("write failed")
	errClose = errors.New("close failed")
)

func streamLengths() []int { return []int{0, 1, 2, 3, 5, 8} }

func bufferSizes() []int { return []int{1, 2, 3, 5} }

// chunks are how a source returns its bytes: all it can, a byte at a time, or
// all it can with io.EOF on the last of them.
func chunks() []int { return []int{0, 1, -1} }

// faults are where a source returns its error with data: never, at the start,
// one byte in, and three.
func faults() []int { return []int{-1, 0, 1, 3} }

func streamData(length int) []byte {
	data := make([]byte, length)
	for i := range data {
		data[i] = byte('a' + i)
	}

	return data
}

// sequences calls visit with every sequence of up to depth ops.
func sequences(ops []op, depth int, visit func([]op)) {
	var walk func(prefix []op)

	walk = func(prefix []op) {
		visit(prefix)

		if len(prefix) < depth {
			for _, next := range ops {
				walk(append(slices.Clip(prefix), next))
			}
		}
	}

	walk(nil)
}

// text is an error as a failure message shows it, nil included.
func text(err error) string {
	if err == nil {
		return "no error"
	}

	return err.Error()
}

// runReader plays reads of the given sizes on r over data, held to the
// contract: the stream's bytes, in order, and one source read at most each.
func runReader(r io.Reader, src *source, data []byte, sizes []int) error {
	ref := &stream{data: data, source: src}

	for i, size := range sizes {
		before := src.reads
		buf := make([]byte, size)
		n, err := r.Read(buf)

		if checkErr := ref.read(size, n, buf, err); checkErr != nil {
			return fmt.Errorf("read %d, Read(%d) = %d, %s: %w", i, size, n, text(err), checkErr)
		}

		if src.reads-before > 1 {
			return fmt.Errorf("%w: read %d, Read(%d) reached the source %d times", errBroken, i, size, src.reads-before)
		}

		ref.note()
	}

	return nil
}

func readOps(bufferSize int) []op {
	var ops []op

	for _, size := range []int{0, 1, 2, bufferSize, bufferSize + 1, 8} {
		ops = append(ops, op{size: size})
	}

	return ops
}

func sizesOf(ops []op) []int {
	sizes := make([]int, len(ops))
	for i, call := range ops {
		sizes[i] = call.size
	}

	return sizes
}

func TestBoundedReader(t *testing.T) {
	t.Parallel()

	for _, length := range streamLengths() {
		for _, bufferSize := range bufferSizes() {
			for _, chunk := range chunks() {
				for _, fault := range faults() {
					data := streamData(length)

					sequences(readOps(bufferSize), 4, func(ops []op) {
						src := newSource(data, chunk)
						src.faultAt = fault

						if err := runReader(
							iox.NewReaderWithSize(src, bufferSize),
							src,
							data,
							sizesOf(ops),
						); err != nil {
							t.Fatalf(
								"stream %q, buffer %d, chunk %d, fault %d: %v",
								data,
								bufferSize,
								chunk,
								fault,
								err,
							)
						}
					})
				}
			}
		}
	}
}

// split is a ReadWriter whose reads come from a source and whose writes go
// to a destination, so each side is checked on its own.
type split struct {
	*source

	dest   bytes.Buffer
	writes int
	failW  error
}

func (s *split) Write(p []byte) (int, error) {
	s.writes++

	if s.failW != nil {
		return 0, s.failW
	}

	return s.dest.Write(p)
}

func TestBoundedReadWriter(t *testing.T) {
	t.Parallel()

	for _, length := range streamLengths() {
		for _, bufferSize := range bufferSizes() {
			ops := append(readOps(bufferSize), op{write: true, size: 1}, op{write: true, size: bufferSize + 1})

			sequences(ops, 4, func(calls []op) {
				data := streamData(length)
				dest := &split{source: newSource(data, 0)}
				wrapper := iox.NewReadWriterWithSize(dest, bufferSize)
				ref := &stream{data: data}

				var written []byte

				for i, call := range calls {
					if call.write {
						chunk := bytes.Repeat([]byte{byte('A' + i)}, call.size)
						if n, err := wrapper.Write(chunk); n != len(chunk) || err != nil {
							t.Fatalf("Write(%d) = %d, %v", call.size, n, err)
						}

						written = append(written, chunk...)

						continue
					}

					buf := make([]byte, call.size)
					n, err := wrapper.Read(buf)

					if checkErr := ref.read(call.size, n, buf, err); checkErr != nil {
						t.Fatalf(
							"stream %q, buffer %d, %+v, Read(%d): %v",
							data,
							bufferSize,
							calls,
							call.size,
							checkErr,
						)
					}
				}

				if err := wrapper.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				if !bytes.Equal(dest.dest.Bytes(), written) {
					t.Fatalf(
						"buffer %d, %+v: destination holds %q after Close, want %q",
						bufferSize,
						calls,
						dest.dest.Bytes(),
						written,
					)
				}
			})
		}
	}
}

// TestReadWriterCloseReportsFlush: a flush that fails is Close's error, and a
// closing destination is still closed.
func TestReadWriterCloseReportsFlush(t *testing.T) {
	t.Parallel()

	plain := &split{source: newSource(nil, 0), failW: errWrite}
	wrapper := iox.NewReadWriterWithSize(plain, 4)
	_, _ = wrapper.Write([]byte("ab"))

	if err := wrapper.Close(); !errors.Is(err, errWrite) {
		t.Fatalf("Close = %v, want the flush's error", err)
	}

	closing := &closingReadWriter{split: &split{source: newSource(nil, 0), failW: errWrite}, err: errClose}
	wrapper = iox.NewReadWriterWithSize(closing, 4)
	_, _ = wrapper.Write([]byte("ab"))

	err := wrapper.Close()
	if !errors.Is(err, errWrite) || !errors.Is(err, errClose) || closing.closed != 1 {
		t.Fatalf("Close = %v, closed %d times; want both errors and one close", err, closing.closed)
	}
}

// TestReadWriterFlush: a Write smaller than the buffer reaches the
// destination with Flush and not before, a Flush or a Close after it writes
// nothing again, and a flush that fails is Flush's error.
func TestReadWriterFlush(t *testing.T) {
	t.Parallel()

	dest := &split{source: newSource(nil, 0)}
	wrapper := iox.NewReadWriterWithSize(dest, 16)

	if n, err := wrapper.Write([]byte("ab")); n != 2 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}

	if dest.writes != 0 {
		t.Fatalf("the destination was written %d times before Flush, with %q", dest.writes, dest.dest.Bytes())
	}

	for _, flush := range []func() error{wrapper.Flush, wrapper.Flush, wrapper.Close} {
		if err := flush(); err != nil {
			t.Fatal(err)
		}

		if dest.writes != 1 || dest.dest.String() != "ab" {
			t.Fatalf("the destination holds %q in %d writes, want \"ab\" in one", dest.dest.Bytes(), dest.writes)
		}
	}

	failing := &split{source: newSource(nil, 0), failW: errWrite}
	wrapper = iox.NewReadWriterWithSize(failing, 16)
	_, _ = wrapper.Write([]byte("ab"))

	if err := wrapper.Flush(); !errors.Is(err, errWrite) {
		t.Fatalf("Flush = %v, want the write's error", err)
	}
}

type closingReadWriter struct {
	*split

	closed int
	err    error
}

func (c *closingReadWriter) Close() error {
	c.closed++

	return c.err
}

// TestClose: every wrapper closes its source if, and only if, it is an
// io.Closer, once, and returns its error.
func TestClose(t *testing.T) {
	t.Parallel()

	closingReader := &closingSource{source: newSource(nil, 0), err: errClose}
	if err := iox.NewReader(closingReader).Close(); !errors.Is(err, errClose) || closingReader.closed != 1 {
		t.Fatalf("Close = %v, closed %d times; want its error, once", err, closingReader.closed)
	}

	if err := iox.NewReader(newSource(nil, 0)).Close(); err != nil {
		t.Fatalf("Close over a non-Closer = %v", err)
	}

	closing := &closingReadWriter{split: &split{source: newSource(nil, 0)}}
	if err := iox.NewReadWriter(closing).Close(); err != nil || closing.closed != 1 {
		t.Fatalf("ReadWriter Close = %v, closed %d times", err, closing.closed)
	}

	if err := iox.NewReadWriter(&split{source: newSource(nil, 0)}).Close(); err != nil {
		t.Fatalf("ReadWriter Close over a non-Closer = %v", err)
	}
}

// TestDefaultBufferSize: the default buffer is 4096 bytes, so a small first
// Read asks the source for 4096.
func TestDefaultBufferSize(t *testing.T) {
	t.Parallel()

	data := streamData(8)

	for name, wrap := range map[string]func(*source) io.Reader{
		"Reader":     func(s *source) io.Reader { return iox.NewReader(s) },
		"ReadWriter": func(s *source) io.Reader { return iox.NewReadWriter(&split{source: s}) },
	} {
		src := newSource(data, 0)
		if _, err := wrap(src).Read(make([]byte, 1)); err != nil || src.asked != 4096 {
			t.Fatalf("%s: a first one-byte Read asked the source for %d bytes (%v), want 4096", name, src.asked, err)
		}
	}
}

// TestIOTestConformance runs the standard library's own conformance check
// for readers, testing/iotest.TestReader, on every small stream
// and buffer size.
func TestIOTestConformance(t *testing.T) {
	t.Parallel()

	for _, length := range append(streamLengths(), 100) {
		for _, bufferSize := range append(bufferSizes(), 4096) {
			data := streamData(length)

			if err := iotest.TestReader(iox.NewReaderWithSize(bytes.NewReader(data), bufferSize), data); err != nil {
				t.Errorf("Reader, stream %d, buffer %d: %v", length, bufferSize, err)
			}
		}
	}
}
