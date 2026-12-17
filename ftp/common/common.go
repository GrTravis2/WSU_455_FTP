// WSU 455 Semester Project - FTP
// Functions which are used across the project
// for utility purposes.
package common

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
	nvtascii "wsu455ftp/telnet/nvt-ascii"
)

/* Constanst */

// Timeout for waiting on replies
const READ_TIMEOUT = 15 * time.Second

func NotImplementedError() {
	panic("not implemented!")
}

// format and send a reply over the control connection
func SendReply(conn net.Conn, reply pi.FTPReply) error {
	b, err := nvtascii.FromString(reply.String())
	if err != nil {
		return err
	}
	n, err := conn.Write(b)
	if err != nil {
		return err
	}
	if n != len(b) {
		return io.ErrShortWrite
	}
	return nil
}

func WaitForReply(conn net.Conn, reader *bufio.Reader) (pi.FTPReply, error) {
	var reply pi.FTPReply = pi.FTPReply{}
	var err error = nil
	// read from control connection with timeout
	err = conn.SetReadDeadline(time.Now().Add(READ_TIMEOUT))
	if err != nil {
		err = fmt.Errorf("Failed to set read timeout: %v", err)
		return pi.FTPReply{}, err
	}
	msg, err := reader.ReadString('\n')
	if err != nil {
		err = fmt.Errorf("Transmission failed: %v", err)
		return pi.FTPReply{}, err
	}
	reply, err = pi.ParseFTPReply(msg)
	if err != nil {
		err = fmt.Errorf("Unable to parse server reply: %v", err)
		return pi.FTPReply{}, err
	}
	return reply, err
}

func RetrieveHelper(
	conn net.Conn,
	file *os.File,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
) error {
	info, err := file.Stat()
	// without file info the helper can't continue
	if err != nil {
		return constants.ErrDataServerIssue
	}
	// a directory is not a retrievable file
	if info.IsDir() {
		return constants.ErrFileNotFound
	}

	buf := make([]byte, 32*1024) // holds each chunk read from the file
	out := make([]byte, 0, 2*len(buf)+2)
	pendingCR := false // a CR is held until the next byte resolves it (ASCII only)
	// Record files use local lines; \r, \n, and \\ escape payload bytes.
	record := fileStructure == pi.RECORD
	escaped, pendingEOR := false, false
	recordMarker := RecordEOF

	for {
		// Read can return data AND an error together, so handle the bytes first
		n, readErr := file.Read(buf)
		chunk := buf[:n]

		if fileType == pi.ASCII {
			out = out[:0] // reuse the output buffer, starting empty
			for _, b := range chunk {
				if record {
					recordMarker = RecordEOR | RecordEOF
					if pendingEOR {
						out = append(out, RecordEscape, RecordEOR)
						pendingEOR = false
					}
				}
				// Resolve a CR as either a line ending or a payload byte.
				if pendingCR {
					pendingCR = false
					if b == '\n' {
						if record {
							pendingEOR = true
						} else {
							out = append(out, '\r', '\n')
						}
						continue
					}
					out = append(out, '\r')
					if !record {
						out = append(out, 0)
					}
				}
				if record {
					if escaped {
						escaped = false
						switch b {
						case 'r':
							b = '\r'
						case 'n':
							b = '\n'
						case '\\':
						default:
							return fmt.Errorf("%w: %w", constants.ErrDataServerIssue, ErrInvalidRecord)
						}
						out = AppendRecordByte(out, b)
						continue
					}
					if b == '\\' {
						escaped = true
						continue
					}
				}
				switch b {
				case '\r':
					pendingCR = true
				case '\n':
					if record {
						pendingEOR = true
					} else {
						out = append(out, '\r', '\n')
					}
				default:
					if record {
						out = AppendRecordByte(out, b)
					} else {
						out = append(out, b)
					}
				}
			}
			if readErr == io.EOF && record {
				if escaped {
					return fmt.Errorf("%w: %w", constants.ErrDataServerIssue, io.ErrUnexpectedEOF)
				}
				if pendingCR {
					out = AppendRecordByte(out, '\r')
				}
				out = append(out, RecordEscape, recordMarker)
			} else if readErr == io.EOF && pendingCR {
				out = append(out, '\r', 0)
				pendingCR = false
			}
			chunk = out // send the converted bytes instead of the raw ones
		}

		if len(chunk) > 0 {
			// renew the write deadline before every write, so only a peer that
			// stops reading times out, not a long transfer
			if derr := conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); derr != nil {
				return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, derr)
			}
			// a write failure or timeout is a network problem
			if n, writeErr := conn.Write(chunk); writeErr != nil || n != len(chunk) {
				if writeErr == nil {
					writeErr = io.ErrShortWrite
				}
				return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, writeErr)
			}
		}

		// io.EOF means the whole file was sent
		if readErr == io.EOF {
			break
		}
		// any other read error is a disk problem, not a network problem
		if readErr != nil {
			return fmt.Errorf("%w: %w", constants.ErrDataServerIssue, readErr)
		}
	}

	return nil
}

func StoreHelper(
	conn net.Conn,
	file *os.File,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
) error {
	buf := make([]byte, 32*1024)       // holds each chunk read from the connection
	out := make([]byte, 0, len(buf)+1) // holds the converted chunk (ASCII only)
	pendingCR := false                 // true when the last byte seen was a CR that
	// may be half of a CRLF pair (ASCII only)
	var transferErr error
	var decoder RecordDecoder
	record := fileStructure == pi.RECORD
	recordEOF := false

	for {
		// renew the read deadline before every read, so only an uploader
		// that stops sending times out, not a long upload
		if derr := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); derr != nil && !errors.Is(derr, io.ErrClosedPipe) {
			transferErr = fmt.Errorf("%w, %w", constants.ErrDataConnectionClosed, derr)
			break
		}
		// Read can return data AND an error in the same call, so the bytes
		// are handled first and the error is checked after
		n, readErr := conn.Read(buf)
		chunk := buf[:n] // only the bytes actually read

		if fileType == pi.ASCII {
			out = out[:0] // reuse the output buffer, starting empty
			for _, b := range chunk {
				if record {
					data, marker, err := decoder.DecodeByte(b)
					if err != nil {
						transferErr = fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, err)
						break
					}
					if !data {
						if marker&RecordEOR != 0 {
							out = append(out, '\n')
						}
						if marker&RecordEOF != 0 {
							recordEOF = true
							break
						}
						continue
					}
					switch b {
					case '\r':
						out = append(out, '\\', 'r')
					case '\n':
						out = append(out, '\\', 'n')
					case '\\':
						out = append(out, '\\', '\\')
					default:
						out = append(out, b)
					}
					continue
				}
				// Resolve a CR that may pair with this byte as CRLF or CR NUL.
				if pendingCR {
					pendingCR = false
					switch b {
					case '\n':
						out = append(out, '\n')
						continue
					case 0:
						out = append(out, '\r')
						continue
					default:
						out = append(out, '\r')
					}
				}
				// hold a CR back until the next byte shows what it belongs to
				// (the next byte may be in the next chunk)
				if b == '\r' {
					pendingCR = true
					continue
				}
				out = append(out, b)
			}
			chunk = out // write the converted bytes instead of the raw ones
		}
		if transferErr != nil {
			break
		}
		// write whatever this pass produced; a write failure is a disk
		// problem, not a network problem
		if len(chunk) > 0 {
			if _, writeErr := file.Write(chunk); writeErr != nil {
				transferErr = fmt.Errorf("%w, %w", constants.ErrDataServerIssue, writeErr)
				break
			}
		}

		if recordEOF {
			break
		}
		// io.EOF means the sender closed the connection: in stream mode
		// that is how the end of the file is signalled, so the upload is done
		if readErr == io.EOF {
			if record {
				transferErr = fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, io.ErrUnexpectedEOF)
			}
			break
		}
		// any other read error (reset, timeout) is a network failure
		if readErr != nil {
			transferErr = fmt.Errorf("%w, %w", constants.ErrDataConnectionClosed, readErr)
			break
		}

	}
	// the stream ended while a CR was still being held back, so it was never
	// followed by an LF; write it out instead of dropping it
	if transferErr == nil && pendingCR {
		if _, writeErr := file.Write([]byte{'\r'}); writeErr != nil {
			transferErr = fmt.Errorf("%w, %w", constants.ErrDataServerIssue, writeErr)
		}
	}

	return transferErr
}
