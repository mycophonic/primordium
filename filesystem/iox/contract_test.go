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

// The contract, from the io package's documentation and iox's own. A wrapper
// is the stream it wraps, buffered:
//   - io.Reader: a Read returns the stream's next bytes, at most len(p) of
//     them, and io.EOF only at the end. Over a source that never returns no
//     byte and no error, a Read of len(p) > 0 that returns no byte returns an
//     error; a source that does is outside this contract, as io.Reader
//     discourages it and tells the caller it means "nothing happened", so a
//     wrapper may pass it on (bufio's io.ErrNoProgress is a safeguard beyond
//     it). A source may return io.EOF with its last bytes or after them. A
//     source may return bytes and an error together: the caller sees that
//     error once, where the stream had it, before any byte past it.
//   - Buffering (iox docs): a Read reaches the source at most once; the
//     default buffer is 4096 bytes.
//   - ReadWriter: every byte written reaches the destination, in order, by
//     the time Flush or Close returns, and no later Flush or Close writes it
//     again; each returns its flush's error.
//   - Close closes the source if, and only if, it is an io.Closer.
// bytes.Reader over the same bytes is the reference stream.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

var (
	// errBroken is a broken contract; the message says which part.
	errBroken = errors.New("contract broken")
	// errFault is the error a source returns once, with the data before it.
	errFault = errors.New("source fault")
)

// source is the stream under a wrapper: a bytes.Reader that counts its calls,
// and that can return fewer bytes than asked (io.Reader allows it).
type source struct {
	reader *bytes.Reader
	chunk  int // most bytes one Read returns; 0 for no limit; -1 for no limit, with io.EOF on the last bytes
	reads  int
	asked  int // the size of the last Read asked of it
	gave   int // the bytes the last Read returned

	faultAt int  // the offset at which a Read returns errFault, once; -1 for none
	faulted bool // whether it has
}

func newSource(data []byte, chunk int) *source {
	return &source{reader: bytes.NewReader(data), chunk: chunk, faultAt: -1}
}

func (s *source) Read(p []byte) (int, error) {
	s.reads++
	s.asked = len(p)

	if s.chunk > 0 && len(p) > s.chunk {
		p = p[:s.chunk]
	}

	// A fault sits within the stream or at its end; past it, there is none.
	at := s.offset()
	fault := !s.faulted && s.faultAt >= at && s.faultAt < at+len(p) && s.faultAt <= int(s.reader.Size())

	if fault {
		p = p[:s.faultAt-at]
		s.faulted = true
	}

	n, err := s.reader.Read(p)
	s.gave = n

	if fault {
		return n, errFault
	}

	// io.Reader lets a source return io.EOF with the last bytes, not after.
	if s.chunk < 0 && err == nil && n > 0 && s.reader.Len() == 0 {
		return n, io.EOF
	}

	return n, err
}

// offset is where the source stands, past its end included.
func (s *source) offset() int {
	at, _ := s.reader.Seek(0, io.SeekCurrent) // bytes.Reader's never fails

	return int(at)
}

// closingSource is a source that is also an io.Closer.
type closingSource struct {
	*source

	closed int
	err    error
}

func (c *closingSource) Close() error {
	c.closed++

	return c.err
}

// op is one call on a wrapper: a Read of size bytes, or a Write of them.
type op struct {
	write bool
	size  int
}

// stream is the reference: where the wrapped stream is, what it holds, and
// whether an error is owed to the caller.
type stream struct {
	data []byte
	pos  int64

	source *source // whose fault, if any, the caller is owed
	owed   bool    // the source has faulted and the caller has not seen it
	seen   bool
}

// read checks a wrapper's Read against the reference, and moves it.
func (s *stream) read(asked, n int, got []byte, err error) error {
	switch {
	case n < 0 || n > asked:
		return fmt.Errorf("%w: read count out of range", errBroken)
	case asked > 0 && n == 0 && err == nil:
		return fmt.Errorf("%w: an empty read without an error", errBroken)
	case !bytes.Equal(got[:n], s.data[min(s.pos, int64(len(s.data))):min(s.pos+int64(n), int64(len(s.data)))]):
		return fmt.Errorf("%w: read bytes that are not the stream's next", errBroken)
	case n > 0 && s.pos+int64(n) > int64(len(s.data)):
		return fmt.Errorf("%w: read past the end", errBroken)
	}

	if s.owed && n > 0 && s.pos+int64(n) > int64(s.source.faultAt) {
		return fmt.Errorf("%w: read past the source's error without returning it", errBroken)
	}

	s.pos += int64(n)

	if errors.Is(err, io.EOF) && s.pos < int64(len(s.data)) {
		return fmt.Errorf("%w: io.EOF before the end", errBroken)
	}

	if errors.Is(err, errFault) {
		if s.seen || s.pos != int64(s.source.faultAt) {
			return fmt.Errorf("%w: the source's error returned at %d, or twice", errBroken, s.pos)
		}

		s.seen, s.owed = true, false
	}

	return nil
}

// note records, after each call, what the caller is owed of the source's
// fault: from the call in which the source faulted until the caller sees it.
func (s *stream) note() {
	if s.source != nil && s.source.faulted && !s.seen {
		s.owed = true
	}
}
