// Package xz decompresses the .xz format and the legacy .lzma ("LZMA
// alone") format with github.com/ulikunitz/xz, and writes .xz files of
// stored data (StoredWriter).
//
// An .xz file is one or more streams, with stream padding between them.
// Its blocks are LZMA2; other filters (delta, the BCJ filters) are
// refused. The block check (none, CRC32, CRC64 or SHA-256) is verified, as
// are the block sizes and the index.
//
// A declared dictionary size above Options.MaxWindow is refused before
// anything is decoded, and the dictionary is allocated as the output grows.
// The output is not bounded: callers reading untrusted data wrap the reader
// in io.LimitReader.
package xz

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	uxz "github.com/ulikunitz/xz"
	"github.com/ulikunitz/xz/lzma"
)

// DefaultMaxWindow is the dictionary limit of a zero Options: what xz -6
// (the default preset, and dpkg's) declares.
const DefaultMaxWindow = 8 << 20

// Options bound a reader's memory.
type Options struct {
	// MaxWindow is the largest dictionary a stream may declare, in bytes;
	// 0 means DefaultMaxWindow. Below 4 KiB every stream is refused.
	MaxWindow int
}

func (o Options) maxWindow() int {
	if o.MaxWindow <= 0 {
		return DefaultMaxWindow
	}
	return o.MaxWindow
}

// NewReader reads the .xz data of r. It reads the first stream header and
// fails if r does not start with one.
func NewReader(r io.Reader, opts Options) (io.Reader, error) {
	tail := &tail{r: r}
	src := &source{r: bufio.NewReader(tail), tail: tail}
	z, err := uxz.ReaderConfig{DictCap: opts.maxWindow()}.NewReader(src)
	if err != nil {
		return nil, fmt.Errorf("xz: not an .xz stream: %w", err)
	}
	return &reader{r: z, src: src, max: opts.maxWindow()}, nil
}

// NewLZMAReader reads the legacy .lzma format: a properties byte, the
// dictionary size (32 bits) and the uncompressed size (64 bits, all ones
// when unknown; the data then ends with the end marker), then LZMA data.
func NewLZMAReader(r io.Reader, opts Options) (io.Reader, error) {
	br := bufio.NewReader(r)
	// The library takes any lc and lp; as liblzma, refuse lc + lp > 4,
	// which the properties byte, (pb*5 + lp)*9 + lc, encodes.
	if h, err := br.Peek(1); err == nil && h[0]%9+h[0]/9%5 > 4 {
		return nil, errors.New("xz: not an .lzma stream (lc + lp > 4)")
	}
	z, err := lzma.ReaderConfig{DictCap: opts.maxWindow()}.NewReader(br)
	if err != nil {
		return nil, wrap(err, opts.maxWindow())
	}
	return &reader{r: z, max: opts.maxWindow()}, nil
}

// wrap names a dictionary above the limit in our words: callers show it.
func wrap(err error, max int) error {
	if d := (*lzma.ErrDictSize)(nil); errors.As(err, &d) {
		return fmt.Errorf("xz: the dictionary size %d is above the limit %d (compressed with a preset above -6?): %w", d.HeaderDictSize, max, err)
	}
	return fmt.Errorf("xz: %w", err)
}

// reader keeps the first error, which the library's readers do not, and
// checks how an .xz input ended.
type reader struct {
	r   io.Reader
	src *source // nil for .lzma
	max int
	err error
}

func (z *reader) Read(p []byte) (int, error) {
	if z.err != nil {
		return 0, z.err
	}
	n, err := z.r.Read(p)
	switch {
	case z.src != nil && errors.Is(err, errEnd) && z.src.whole():
		z.err = io.EOF
	case z.src != nil && (errors.Is(err, errEnd) || err == io.EOF):
		z.err = fmt.Errorf("xz: %w", io.ErrUnexpectedEOF)
	case err == io.EOF:
		z.err = io.EOF
	case err != nil:
		z.err = wrap(err, z.max)
	}
	return n, z.err
}

// The library takes io.EOF inside or before a block header for the end of
// the stream, so that a changed or cut input could read as a shorter one
// (with no error). source gives it errEnd for the end of the input instead,
// and the data is whole only if the library met the end where a next stream
// may begin: in its read of the next header's magic number, 4 bytes of a
// 12-byte header, after a stream footer. Should another version of the
// library read otherwise, whole streams fail (the tests show it).
var errEnd = errors.New("unexpected end of input")

type source struct {
	r        io.Reader
	tail     *tail
	boundary bool // the end was met where a stream may begin
}

func (s *source) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err == io.EOF {
		s.boundary = len(p) == 4 && cap(p) == 12
		err = errEnd
	}
	return n, err
}

func (s *source) whole() bool { return s.boundary && s.tail.endsInFooter() }

// tail keeps the last 12 bytes of r up to its last one that is not zero:
// a whole .xz input ends with a stream footer, then stream padding.
type tail struct {
	r     io.Reader
	last  [12]byte
	zeros int // read since last
}

func (t *tail) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	i := n
	for i > 0 && p[i-1] == 0 {
		i--
	}
	if i == 0 {
		t.zeros += n
		return n, err
	}
	// last = the last 12 bytes of last, the zeros and p[:i]
	keep := max(len(t.last)-i, 0)
	zeros := min(t.zeros, keep)
	copy(t.last[:], t.last[len(t.last)-(keep-zeros):])
	clear(t.last[keep-zeros : keep])
	copy(t.last[keep:], p[i-(len(t.last)-keep):i])
	t.zeros = n - i
	return n, err
}

// endsInFooter reports whether the last bytes are a stream footer: a CRC32,
// the index size and flags it covers, and "YZ".
func (t *tail) endsInFooter() bool {
	f := t.last[:]
	return bytes.Equal(f[10:], []byte("YZ")) && crc32.ChecksumIEEE(f[4:10]) == binary.LittleEndian.Uint32(f)
}
