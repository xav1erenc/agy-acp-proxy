package acp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
)

// ErrMessageTooLarge is returned when a line exceeds the configured limit.
var ErrMessageTooLarge = errors.New("ACP message exceeds maximum size")

// Reader reads newline-delimited JSON-RPC messages without Scanner's token cap.
type Reader struct {
	br  *bufio.Reader
	max int
}

func NewReader(r io.Reader, maxBytes int) *Reader {
	if maxBytes <= 0 {
		maxBytes = 64 << 20
	}
	return &Reader{br: bufio.NewReaderSize(r, 64*1024), max: maxBytes}
}

// Read returns the next non-empty line with surrounding whitespace removed.
func (r *Reader) Read() ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(buf)+len(frag) > r.max {
				return nil, fmt.Errorf("%w (%d bytes)", ErrMessageTooLarge, r.max)
			}
			buf = append(buf, frag...)
		}
		switch {
		case err == bufio.ErrBufferFull:
			continue
		case err == nil:
			line := bytes.TrimSpace(buf)
			if len(line) == 0 {
				buf = buf[:0]
				continue
			}
			return append([]byte(nil), line...), nil
		case errors.Is(err, io.EOF):
			line := bytes.TrimSpace(buf)
			if len(line) > 0 {
				return append([]byte(nil), line...), nil
			}
			return nil, io.EOF
		default:
			return nil, err
		}
	}
}

// WriteLine writes a message terminated by a single newline.
func WriteLine(w io.Writer, raw []byte) error {
	if len(raw) == 0 {
		return errors.New("empty message")
	}
	buf := make([]byte, 0, len(raw)+1)
	buf = append(buf, raw...)
	buf = append(buf, '\n')
	for len(buf) > 0 {
		n, err := w.Write(buf)
		if err != nil {
			return err
		}
		buf = buf[n:]
	}
	return nil
}
