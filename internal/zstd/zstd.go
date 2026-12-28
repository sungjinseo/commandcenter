// Package zstd decompresses Zstandard data (RFC 8878) with
// github.com/klauspost/compress: one or more frames, skippable frames among
// them. The content size and the content checksum are verified when a frame
// has them. Frames that need a dictionary are refused.
//
// A declared window above Options.MaxWindow is refused before the frame is
// decoded. The output is not bounded: callers reading untrusted data wrap
// the reader in io.LimitReader.
package zstd

import (
	"bufio"
	"errors"
	"fmt"
	"io"

	kzstd "github.com/klauspost/compress/zstd"
)

// DefaultMaxWindow is the window limit of a zero Options: what zstd
// levels 17 to 19 (and --long) use, and the size decoders must support
// (RFC 8878, section 3.1.1.1.2).
const DefaultMaxWindow = 8 << 20

// Options bound a reader's memory.
type Options struct {
	// MaxWindow is the largest window a frame may declare, in bytes; 0
	// means DefaultMaxWindow. Below 1 KiB it is an error.
	MaxWindow int
}

// NewReader reads the Zstandard data of r. It reads the first frame's
// header, unless a skippable frame comes first, and fails if r does not
// start with a frame.
//
// The reader needs no Close: it starts no goroutine, so one that is not
// read to the end is garbage collected.
func NewReader(r io.Reader, opts Options) (io.Reader, error) {
	window := opts.MaxWindow
	if window <= 0 {
		window = DefaultMaxWindow
	}
	br := bufio.NewReader(r)
	if err := checkHeader(br, window); err != nil {
		return nil, err
	}
	// With a concurrency of 1 the decoder reads and decodes in Read, on the
	// caller's goroutine. br has no Bytes method, so the input is never
	// decoded whole into memory.
	d, err := kzstd.NewReader(br,
		kzstd.WithDecoderMaxWindow(uint64(window)),
		kzstd.WithDecoderConcurrency(1),
		kzstd.WithDecoderLowmem(true))
	if err != nil {
		return nil, fmt.Errorf("zstd: %w", err)
	}
	return &reader{d: d, max: window}, nil
}

// checkHeader checks the header of br's first frame without consuming it:
// the library reads input without a frame as empty, and reports what is
// wrong with a header only from Read.
func checkHeader(br *bufio.Reader, window int) error {
	b, err := br.Peek(kzstd.HeaderMaxSize)
	if err != nil && err != io.EOF { // the data may be shorter
		return fmt.Errorf("zstd: %w", err)
	}
	var h kzstd.Header
	switch err := h.Decode(b); {
	case len(b) < 4 || errors.Is(err, kzstd.ErrMagicMismatch):
		return errors.New("zstd: not a zstd frame")
	case err != nil:
		return fmt.Errorf("zstd: %w", err)
	}
	if h.DictionaryID != 0 {
		return fmt.Errorf("zstd: the frame needs dictionary %d: dictionaries are not supported", h.DictionaryID)
	}
	// The library takes a content size of all ones for none.
	if !h.SingleSegment && h.HasFCS && h.FrameContentSize >= 1<<62 {
		return fmt.Errorf("zstd: corrupt data: frame content size %d", h.FrameContentSize)
	}
	size := h.WindowSize
	if h.SingleSegment {
		size = h.FrameContentSize
	}
	if size > uint64(window) {
		return fmt.Errorf("zstd: the window size %d is above the limit %d (compressed with --long or --ultra?)", size, window)
	}
	return nil
}

// reader closes the decoder at the end of the data or the first error,
// which it keeps.
type reader struct {
	d   *kzstd.Decoder
	max int
	err error
}

func (z *reader) Read(p []byte) (int, error) {
	if z.err != nil {
		return 0, z.err
	}
	n, err := z.d.Read(p)
	if err == nil {
		return n, nil
	}
	switch {
	case err == io.EOF:
		z.err = io.EOF
	case errors.Is(err, kzstd.ErrWindowSizeExceeded), errors.Is(err, kzstd.ErrDecoderSizeExceeded):
		z.err = fmt.Errorf("zstd: the window size is above the limit %d (compressed with --long or --ultra?): %w", z.max, err)
	default:
		z.err = fmt.Errorf("zstd: %w", err)
	}
	z.d.Close()
	z.d = nil
	return n, z.err
}
