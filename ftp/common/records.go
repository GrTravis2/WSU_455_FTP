// WSU 455 Semester Project - FTP
// Stream-mode record framing(RFC 959 section 3.4.1)
package common

import (
	"bufio"
	"errors"
	"io"
)

const RecordEOR byte = 1
const RecordEOF byte = 2
const recordEscape byte = 0xff

var ErrInvalidRecord = errors.New("invalid FTP record stream")

// EncodeRecord escapes one converted record payload and writes its marker.
// The caller supplies record boundaries and ASCII conversion. Use EOR|EOF for
// the final record; EOF alone requires empty input after EOR or for an empty file.
func EncodeRecord(dst io.Writer, payload io.Reader, marker byte) error {
	if marker < RecordEOR || marker > RecordEOR|RecordEOF {
		return ErrInvalidRecord
	}
	writer := bufio.NewWriter(dst)
	reader := bufio.NewReader(payload)
	for {
		b, err := reader.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if marker == RecordEOF {
			return ErrInvalidRecord
		}
		if err := writer.WriteByte(b); err != nil {
			return err
		}
		if b == recordEscape {
			if err := writer.WriteByte(b); err != nil {
				return err
			}
		}
	}
	if _, err := writer.Write([]byte{recordEscape, marker}); err != nil {
		return err
	}
	return writer.Flush()
}

// DecodeRecord copies payload through the next marker and returns its flags.
// Reuse reader across calls and stop when RecordEOF is set. Malformed streams
// return ErrInvalidRecord; missing markers return io.ErrUnexpectedEOF.
// Neither helper closes streams or converts newlines. Abort on errors,
// which can leave partial output.
func DecodeRecord(dst io.Writer, reader *bufio.Reader) (byte, error) {
	writer := bufio.NewWriter(dst)
	escaped := false
	hasData := false
	for {
		b, err := reader.ReadByte()
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		if escaped {
			if b != recordEscape {
				if b < RecordEOR || b > RecordEOR|RecordEOF || b == RecordEOF && hasData {
					return 0, ErrInvalidRecord
				}
				return b, writer.Flush()
			}
			escaped = false
		} else if b == recordEscape {
			escaped = true
			continue
		}
		hasData = true
		if err := writer.WriteByte(b); err != nil {
			return 0, err
		}
	}
}
