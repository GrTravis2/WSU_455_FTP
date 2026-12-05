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
const RecordEscape byte = 0xff

var ErrInvalidRecord = errors.New("invalid FTP record stream")

// EncodeRecord escapes payload and writes EOR, EOF (empty payload), or both.
func EncodeRecord(dst io.Writer, payload io.Reader, marker byte) error {
	if marker < RecordEOR || marker > RecordEOR|RecordEOF {
		return ErrInvalidRecord
	}
	writer := bufio.NewWriter(dst)
	reader := bufio.NewReader(payload)
	var encoded [2]byte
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
		if _, err := writer.Write(AppendRecordByte(encoded[:0], b)); err != nil {
			return err
		}
	}
	if _, err := writer.Write([]byte{RecordEscape, marker}); err != nil {
		return err
	}
	return writer.Flush()
}

// AppendRecordByte appends a payload byte, doubling the escape byte.
func AppendRecordByte(dst []byte, b byte) []byte {
	dst = append(dst, b)
	if b == RecordEscape {
		dst = append(dst, b)
	}
	return dst
}

// DecodeRecord copies through the next marker; reuse reader until RecordEOF.
func DecodeRecord(dst io.Writer, reader *bufio.Reader) (byte, error) {
	writer := bufio.NewWriter(dst)
	var decoder RecordDecoder
	for {
		b, err := reader.ReadByte()
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		data, marker, err := decoder.DecodeByte(b)
		if err != nil {
			return 0, err
		}
		if marker != 0 {
			return marker, writer.Flush()
		}
		if data {
			if err := writer.WriteByte(b); err != nil {
				return 0, err
			}
		}
	}
}

// RecordDecoder retains framing state across input buffers.
type RecordDecoder struct{ escaped, hasData bool }

// DecodeByte identifies a payload byte or marker, rejecting invalid controls.
func (decoder *RecordDecoder) DecodeByte(b byte) (data bool, marker byte, err error) {
	if decoder.escaped {
		decoder.escaped = false
		if b != RecordEscape {
			if b < RecordEOR || b > RecordEOR|RecordEOF || b == RecordEOF && decoder.hasData {
				return false, 0, ErrInvalidRecord
			}
			decoder.hasData = false
			return false, b, nil
		}
	} else if b == RecordEscape {
		decoder.escaped = true
		return false, 0, nil
	}
	decoder.hasData = true
	return true, 0, nil
}
