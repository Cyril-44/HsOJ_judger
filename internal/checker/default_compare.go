package checker

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"syscall"
)

const checkerBufferSize = 64 << 10

type defaultLine struct {
	data []byte
	raw  extent // normalized byte extent in the source file
	eof  bool
}

type defaultLineReader struct {
	ctx    context.Context
	reader *bufio.Reader
	offset int64
}

func newDefaultLineReader(ctx context.Context, f *os.File) *defaultLineReader {
	return &defaultLineReader{ctx: ctx, reader: bufio.NewReaderSize(f, checkerBufferSize)}
}

func (r *defaultLineReader) next() (defaultLine, error) {
	if err := r.ctx.Err(); err != nil {
		return defaultLine{}, err
	}
	start := r.offset
	part, err := r.reader.ReadSlice('\n')
	r.offset += int64(len(part))
	if err != bufio.ErrBufferFull {
		if err != nil && err != io.EOF {
			return defaultLine{}, err
		}
		if len(part) == 0 && err == io.EOF {
			return defaultLine{eof: true}, nil
		}
		if len(part) > 0 && part[len(part)-1] == '\n' {
			part = part[:len(part)-1]
		}
		part = trimDiffWhitespace(part)
		return defaultLine{data: part, raw: extent{start: start, size: int64(len(part))}}, nil
	}

	// The line exceeds the reusable bufio buffer. Consume it without retaining
	// fragments while tracking the end of its normalized contents.
	lastNonspace := int64(start)
	fragmentStart := r.offset - int64(len(part))
	content := part
	if hasLF(content) {
		content = content[:len(content)-1]
	}
	if n := len(trimDiffWhitespace(content)); n > 0 {
		lastNonspace = fragmentStart + int64(n)
	}
	for !hasLF(part) {
		if checkErr := r.ctx.Err(); checkErr != nil {
			return defaultLine{}, checkErr
		}
		part, err = r.reader.ReadSlice('\n')
		fragmentStart = r.offset
		r.offset += int64(len(part))
		content = part
		if hasLF(content) {
			content = content[:len(content)-1]
		}
		if n := len(trimDiffWhitespace(content)); n > 0 {
			lastNonspace = fragmentStart + int64(n)
		}
		if err != nil && err != bufio.ErrBufferFull && err != io.EOF {
			return defaultLine{}, err
		}
		if err == io.EOF || (err == nil && hasLF(part)) {
			break
		}
	}
	return defaultLine{raw: extent{start: start, size: lastNonspace - start}}, nil
}

func hasLF(b []byte) bool { return len(b) > 0 && b[len(b)-1] == '\n' }

func trimDiffWhitespace(b []byte) []byte {
	for len(b) > 0 {
		if isDiffTrailingByte(b[len(b)-1]) {
			b = b[:len(b)-1]
			continue
		}
		break
	}
	return b
}

func isDiffTrailingByte(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

func isDiffBinary(ctx context.Context, f *os.File) (bool, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return false, err
	}
	size := int64(st.Blksize)
	if size < 1 {
		size = 4096
	}
	// GNU diff uses buffer_lcm(sizeof(word), st_blksize), so unusual block
	// sizes can make its first-I/O NUL probe larger than one filesystem block.
	const word = int64(8)
	size = size / gcd(size, word) * word
	var buf [checkerBufferSize]byte
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		want := min(int64(len(buf)), size-off)
		n, err := f.ReadAt(buf[:want], off)
		if bytes.IndexByte(buf[:n], 0) >= 0 {
			return true, nil
		}
		off += int64(n)
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if n == 0 {
			return false, io.ErrUnexpectedEOF
		}
	}
	return false, nil
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func compareDefault(ctx context.Context, actual, expected *os.File) (line, word int64, equal bool, err error) {
	leftBinary, err := isDiffBinary(ctx, actual)
	if err != nil {
		return 0, 0, false, err
	}
	rightBinary, err := isDiffBinary(ctx, expected)
	if err != nil {
		return 0, 0, false, err
	}
	if leftBinary || rightBinary {
		ok, err := compareRawFiles(ctx, actual, expected)
		return -1, 0, ok, err
	}
	left, right := newDefaultLineReader(ctx, actual), newDefaultLineReader(ctx, expected)
	var comparator *rangeComparator
	getComparator := func() *rangeComparator {
		if comparator == nil {
			comparator = newRangeComparator(ctx, actual, expected)
		}
		return comparator
	}
	for line = 1; ; line++ {
		a, err := left.next()
		if err != nil {
			return 0, 0, false, err
		}
		b, err := right.next()
		if err != nil {
			return 0, 0, false, err
		}
		if a.eof && b.eof {
			return 0, 0, true, nil
		}
		if a.eof || b.eof {
			return line, 1, false, nil
		}
		var same bool
		var offset int64
		if a.data != nil && b.data != nil {
			same = bytes.Equal(a.data, b.data)
			if !same {
				limit := min(len(a.data), len(b.data))
				for i := 0; i < limit && a.data[i] == b.data[i]; i++ {
					offset++
				}
			}
		} else {
			offset, same, err = getComparator().firstDifference(a.raw, b.raw)
			if err != nil {
				return 0, 0, false, err
			}
		}
		if !same {
			wa, e := getComparator().wordOrdinal(actual, a.raw, offset)
			if e != nil {
				return 0, 0, false, e
			}
			wb, e := getComparator().wordOrdinal(expected, b.raw, offset)
			if e != nil {
				return 0, 0, false, e
			}
			return line, max(int64(1), min(wa, wb)), false, nil
		}
	}
}

func compareRawFiles(ctx context.Context, a, b *os.File) (bool, error) {
	var aa, bb [checkerBufferSize]byte
	var off int64
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, ea := a.ReadAt(aa[:], off)
		m, eb := b.ReadAt(bb[:], off)
		if ea != nil && ea != io.EOF && ea != io.ErrUnexpectedEOF {
			return false, ea
		}
		if eb != nil && eb != io.EOF && eb != io.ErrUnexpectedEOF {
			return false, eb
		}
		if n != m || !bytes.Equal(aa[:n], bb[:m]) {
			return false, nil
		}
		off += int64(n)
		if ea == io.EOF || eb == io.EOF {
			return ea == io.EOF && eb == io.EOF, nil
		}
		if n == 0 {
			return false, fmt.Errorf("unexpected empty read")
		}
	}
}
