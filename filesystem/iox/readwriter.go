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

package iox

import (
	"bufio"
	"errors"
	"io"
)

// ReadWriter buffers the reads and the writes of an io.ReadWriter, each in a
// buffer of its own. It is for a stream whose two directions are apart, a
// connection or a pipe, and for one direction of a file: over one file read
// then written, the two share an offset that the read buffer has moved past
// what Read returned, and the write lands there.
//
// A Write that succeeds has reached the buffer, not the destination. The
// error of the write that carries it there is Flush's or Close's: a caller
// that drops it takes a file cut short for a whole one.
type ReadWriter struct {
	r   *bufio.Reader
	w   *bufio.Writer
	src io.ReadWriter
}

// NewReadWriter returns a new ReadWriter with the default buffer size (4096 bytes).
func NewReadWriter(rw io.ReadWriter) *ReadWriter {
	return NewReadWriterWithSize(rw, defaultBufferSize)
}

// NewReadWriterWithSize returns a new ReadWriter with buffers of at least size bytes.
func NewReadWriterWithSize(readWriter io.ReadWriter, size int) *ReadWriter {
	if size <= 0 {
		size = defaultBufferSize
	}

	return &ReadWriter{
		r:   bufio.NewReaderSize(readWriter, size),
		w:   bufio.NewWriterSize(readWriter, size),
		src: readWriter,
	}
}

// Read reads up to len(p) bytes from the buffered reader.
//
//nolint:wrapcheck // I/O wrapper must return unwrapped errors (io.EOF, etc.)
func (rw *ReadWriter) Read(p []byte) (int, error) {
	return rw.r.Read(p)
}

// Write writes p to the buffered writer.
//
//nolint:wrapcheck // I/O wrapper must return unwrapped errors
func (rw *ReadWriter) Write(p []byte) (int, error) {
	return rw.w.Write(p)
}

// Flush writes what is buffered to the destination.
//
//nolint:wrapcheck // I/O wrapper must return unwrapped errors
func (rw *ReadWriter) Flush() error {
	return rw.w.Flush()
}

// Close flushes the write buffer, then closes the underlying reader/writer
// if it implements io.Closer. Its error is the flush's and the close's.
//
//nolint:wrapcheck // passthrough to underlying closer
func (rw *ReadWriter) Close() error {
	flushErr := rw.w.Flush()

	if closer, ok := rw.src.(io.Closer); ok {
		return errors.Join(flushErr, closer.Close())
	}

	return flushErr
}
