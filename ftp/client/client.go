// WSU 455 Semester Project - FTP
// FTP Client functionality
package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
	"unicode"

	"wsu455ftp/ftp/common"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
	nvtascii "wsu455ftp/telnet/nvt-ascii"
)

type clientSession struct {
	username   string
	password   string
	serverIp   string
	serverPort string
	openConn   net.Conn
	reader     bufio.Reader
	Type       pi.TypeCode
	Mode       pi.ModeCode
	Structure  pi.StructureCode
}

var ErrLoginFailed = errors.New("FTP login failed")
var ErrCommandRejected = errors.New("FTP command rejected")

// Create and authenticate a new client session
func NewSession(user string, pass string, ipV4 string, port string) (clientSession, error) {
	return NewSessionContext(context.Background(), user, pass, ipV4, port)
}

// Create and authenticate a session that can be interrupted during login.
func NewSessionContext(ctx context.Context, user string, pass string, ipV4 string, port string) (clientSession, error) {
	dialer := net.Dialer{Timeout: time.Second * 5}
	conn, err := dialer.DialContext(ctx, "tcp", ipV4+":"+port)
	if err != nil {
		return clientSession{}, fmt.Errorf("unable to establish connection: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	client := clientSession{
		user,
		pass,
		ipV4,
		port,
		conn,
		*bufio.NewReader(conn),
		pi.ASCII,
		pi.STREAM,
		pi.FILE,
	}
	// check server is available, it always sends a reply when initiating a connection!
	reply, err := common.WaitForReply(client.openConn, &client.reader)
	if err != nil {
		conn.Close()
		return clientSession{}, err
	}
	if reply.Code != constants.ServiceReadyReply.Code {
		conn.Close()
		return clientSession{}, fmt.Errorf("unexpected server response: %s", reply.String())
	}

	// Make sure authentication succeeds before anything else
	err = client.login()
	if err != nil {
		conn.Close()
		return clientSession{}, ErrLoginFailed
	}

	return client, nil
}

// Send an FTP command and wait for server reply,
func (client *clientSession) sendCmd(cmd pi.FTPCommand) (pi.FTPReply, error) {
	var reply pi.FTPReply
	msg, err := nvtascii.FromString(cmd.String() + nvtascii.CRLF)
	if err != nil {
		return pi.FTPReply{}, fmt.Errorf("unable to convert FTP cmd to nvt-ascii: %v", err)
	}
	_, err = client.openConn.Write(msg)
	if err != nil {
		return pi.FTPReply{}, err
	}
	reply, err = common.WaitForReply(client.openConn, &client.reader)
	return reply, err
}

func (client *clientSession) login() error {
	// establish connection to FTP server
	// start with sending username and checking reply
	reply, err := client.sendCmd(pi.MakeUserCmd(client.username))
	if err != nil {
		return err
	}
	if reply.Code != constants.UsernameOkReply.Code {
		return fmt.Errorf("unexpected server reply: %s", reply.String())
	}
	// username good, finish login by sending password
	reply, err = client.sendCmd(pi.MakePassCmd(client.password))
	if err != nil {
		return err
	}
	if reply.Code != constants.UserLoggedInReply.Code {
		return fmt.Errorf("unexpected server reply: %s", reply.String())
	}
	return nil
}

func (client *clientSession) Quit() error {
	defer client.openConn.Close()
	reply, err := client.sendCmd(pi.MakeQuitCmd())
	if err != nil {
		return err
	}
	if reply.Code != constants.QuitConnectionReply.Code {
		return fmt.Errorf("unexpected server reply: %s", reply.String())
	}
	return nil
}

func (client *clientSession) Close() error {
	return client.openConn.Close()
}

// TODO(active-ftp): Bind an IPv4 listener and send PORT with its actual port; close it on rejection and session close.
// Tests: port 0 advertises the allocated port; invalid IP, rejected reply, and listener cleanup.
func (client *clientSession) SetPort(ipV4 string, port uint16) error {
	common.NotImplementedError()
	return nil
}

func (client *clientSession) SetType(typeCode pi.TypeCode, formatCode pi.FormatCode, byteSize uint8) error {
	reply, err := client.sendCmd(pi.MakeTypeCmd(typeCode, formatCode, byteSize))
	if err != nil {
		return err
	}
	if reply.Code >= 400 && reply.Code < 600 {
		return fmt.Errorf("%w: %s", ErrCommandRejected, reply.String())
	}
	if reply.Code != constants.CommandOkReply.Code {
		return fmt.Errorf("unexpected server reply: %s", reply.String())
	}
	client.Type = typeCode
	return nil
}

func (client *clientSession) SetMode(code pi.ModeCode) error {
	reply, err := client.sendCmd(pi.MakeModeCmd(code))
	if err != nil {
		return err
	}
	if reply.Code >= 400 && reply.Code < 600 {
		return fmt.Errorf("%w: %s", ErrCommandRejected, reply.String())
	}
	if reply.Code != constants.CommandOkReply.Code {
		return fmt.Errorf("unexpected server reply: %s", reply.String())
	}
	client.Mode = pi.ModeCode(unicode.ToUpper(rune(code)))
	return nil
}

func (client *clientSession) SetStru(code pi.StructureCode) error {
	reply, err := client.sendCmd(pi.MakeStruCmd(code))
	if err != nil {
		return err
	}
	if reply.Code >= 400 && reply.Code < 600 {
		return fmt.Errorf("%w: %s", ErrCommandRejected, reply.String())
	}
	if reply.Code != constants.CommandOkReply.Code {
		return fmt.Errorf("unexpected server reply: %s", reply.String())
	}
	client.Structure = pi.StructureCode(unicode.ToUpper(rune(code)))
	return nil
}

func (client *clientSession) Retrieve(path string) error {
	// TODO(active-ftp): Use the SetPort listener when configured; otherwise preserve the PASV path.
	// Tests: active callback, preliminary reply ordering, accept timeout, cleanup, and PASV fallback.
	// establish connection to FTP server
	// start with sending username and checking reply
	reply, err := client.sendCmd(pi.MakePASVCmd())
	if err != nil {
		return err
	}
	dataPortInfo, err := pi.ParseFTPPasvReply(reply)
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(dataPortInfo.Ip.String(), fmt.Sprintf("%d", dataPortInfo.Port))
	dataConn, err := net.DialTimeout("tcp4", addr, 5*time.Second)
	if err != nil {
		return fmt.Errorf("unable to connect to server: %v", err)
	}

	return fileOperationHelper(
		client,
		dataConn,
		path,
		pi.MakeRetrCmd(path),
		retrieveHelper,
	)
}

func (client *clientSession) Store(path string) error {
	// TODO(active-ftp): Use the SetPort listener when configured; otherwise preserve the PASV path.
	// Tests: active callback, preliminary reply ordering, accept timeout, cleanup, and PASV fallback.
	// establish connection to FTP server
	// start with sending username and checking reply
	reply, err := client.sendCmd(pi.MakePASVCmd())
	if err != nil {
		return err
	}
	dataPortInfo, err := pi.ParseFTPPasvReply(reply)
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(dataPortInfo.Ip.String(), fmt.Sprintf("%d", dataPortInfo.Port))
	dataConn, err := net.DialTimeout("tcp4", addr, 5*time.Second)
	if err != nil {
		return fmt.Errorf("unable to connect to server: %v", err)
	}

	return fileOperationHelper(
		client,
		dataConn,
		path,
		pi.MakeStorCmd(path),
		storeHelper,
	)
}

func fileOperationHelper(
	client *clientSession,
	dataConn net.Conn,
	localPath string,
	transferCommand pi.FTPCommand,
	transferHandler func(net.Conn, string, pi.TypeCode, pi.ModeCode, pi.StructureCode) error,
) error {
	// TODO(active-ftp): Accept data connections from a configured active listener.
	// defer close in case of early return, its ok to close twice after handler called
	// net.Conn.Close() does not panic if already closed :)
	defer dataConn.Close()
	// send command and catch responses
	transferReply, err := client.sendCmd(transferCommand)
	if err != nil {
		return err
	}
	// check if data transfer started
	if transferReply.Code != constants.FileStatusOkReply.Code {
		return fmt.Errorf("Retrieve initiation failed: %v", transferReply.String())
	}
	transferErr := transferHandler(dataConn, localPath, client.Type, client.Mode, client.Structure)
	closeErr := dataConn.Close() // close connection to trigger server reply
	transferReply, err = common.WaitForReply(client.openConn, &client.reader)
	if err != nil {
		return fmt.Errorf("unable to read transfer result: %w", err)
	}
	if transferErr != nil {
		return fmt.Errorf("file operation failed: %w (server reply: %s)", transferErr, transferReply.String())
	}
	if closeErr != nil {
		return fmt.Errorf("unable to close data connection: %w", closeErr)
	}
	if transferReply.Code != constants.FileTransferSuccessfulReply.Code {
		return fmt.Errorf("File operation failed: %v", transferReply.String())
	}
	return nil
}

func retrieveHelper(
	dataConn net.Conn,
	localPath string,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
) (transferErr error) {
	if err := validateClientTransferSettings(fileType, fileMode, fileStructure); err != nil {
		return err
	}
	localFile, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("creating local file: %w", err)
	}
	defer func() {
		if closeErr := localFile.Close(); closeErr != nil {
			transferErr = errors.Join(transferErr, fmt.Errorf("closing local file: %w", closeErr))
		}
	}()

	inputBuffer := make([]byte, 32*1024)
	decodedBuffer := make([]byte, 0, 2*len(inputBuffer)+2)
	hasPendingCarriageReturn := false
	isRecordStructure := fileStructure == pi.RECORD
	var recordDecoder common.RecordDecoder
	reachedRecordEOF := false

	for {
		if err := dataConn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, err)
		}
		bytesRead, dataReadErr := dataConn.Read(inputBuffer)
		wireChunk := inputBuffer[:bytesRead]
		localChunk := wireChunk
		if fileType == pi.ASCII {
			decodedBuffer = decodedBuffer[:0]
			for byteIndex, wireByte := range wireChunk {
				if isRecordStructure {
					isPayloadByte, recordMarker, decodeErr := recordDecoder.DecodeByte(wireByte)
					if decodeErr != nil {
						return fmt.Errorf("decoding record data: %w", decodeErr)
					}
					if !isPayloadByte {
						if recordMarker&common.RecordEOR != 0 {
							decodedBuffer = append(decodedBuffer, '\n')
						}
						if recordMarker&common.RecordEOF != 0 {
							if byteIndex != len(wireChunk)-1 {
								return common.ErrInvalidRecord
							}
							reachedRecordEOF = true
							break
						}
						continue
					}
					switch wireByte {
					case '\r':
						decodedBuffer = append(decodedBuffer, '\\', 'r')
					case '\n':
						decodedBuffer = append(decodedBuffer, '\\', 'n')
					case '\\':
						decodedBuffer = append(decodedBuffer, '\\', '\\')
					default:
						decodedBuffer = append(decodedBuffer, wireByte)
					}
					continue
				}

				if hasPendingCarriageReturn {
					hasPendingCarriageReturn = false
					switch wireByte {
					case '\n':
						decodedBuffer = append(decodedBuffer, '\n')
						continue
					case 0:
						decodedBuffer = append(decodedBuffer, '\r')
						continue
					default:
						decodedBuffer = append(decodedBuffer, '\r')
					}
				}
				if wireByte == '\r' {
					hasPendingCarriageReturn = true
				} else {
					decodedBuffer = append(decodedBuffer, wireByte)
				}
			}
			if dataReadErr == io.EOF && !isRecordStructure && hasPendingCarriageReturn {
				decodedBuffer = append(decodedBuffer, '\r')
				hasPendingCarriageReturn = false
			}
			localChunk = decodedBuffer
		}

		if len(localChunk) > 0 {
			bytesWritten, localWriteErr := localFile.Write(localChunk)
			if localWriteErr != nil {
				return fmt.Errorf("writing local file: %w", localWriteErr)
			}
			if bytesWritten != len(localChunk) {
				return fmt.Errorf("writing local file: %w", io.ErrShortWrite)
			}
		}
		if reachedRecordEOF {
			break
		}
		if dataReadErr == io.EOF {
			if isRecordStructure {
				return fmt.Errorf("reading record data: %w", io.ErrUnexpectedEOF)
			}
			break
		}
		if dataReadErr != nil {
			return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, dataReadErr)
		}
	}
	return nil
}

func storeHelper(
	dataConn net.Conn,
	localPath string,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
) (transferErr error) {
	if err := validateClientTransferSettings(fileType, fileMode, fileStructure); err != nil {
		return err
	}
	localFile, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("opening local file: %w", err)
	}
	defer func() {
		if closeErr := localFile.Close(); closeErr != nil {
			transferErr = errors.Join(transferErr, fmt.Errorf("closing local file: %w", closeErr))
		}
	}()
	fileInfo, err := localFile.Stat()
	if err != nil {
		return fmt.Errorf("reading local file information: %w", err)
	}
	if fileInfo.IsDir() {
		return fmt.Errorf("opening local file: %w", errors.ErrUnsupported)
	}

	writeAllToDataConn := func(wireData []byte) error {
		for len(wireData) > 0 {
			if err := dataConn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
				return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, err)
			}
			bytesWritten, writeErr := dataConn.Write(wireData)
			if writeErr != nil {
				return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, writeErr)
			}
			if bytesWritten == 0 {
				return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, io.ErrShortWrite)
			}
			wireData = wireData[bytesWritten:]
		}
		return nil
	}

	sourceBuffer := make([]byte, 32*1024)
	wireBuffer := make([]byte, 0, 2*len(sourceBuffer)+4)
	isRecordStructure := fileStructure == pi.RECORD
	currentRecordHasData := false
	hasPendingEndOfRecord := false
	pendingRecordHasData := false
	hasPendingEscape := false

	for {
		bytesRead, localReadErr := localFile.Read(sourceBuffer)
		sourceChunk := sourceBuffer[:bytesRead]
		wireChunk := sourceChunk
		if fileType == pi.ASCII {
			wireBuffer = wireBuffer[:0]
			for _, sourceByte := range sourceChunk {
				if isRecordStructure {
					if hasPendingEscape {
						hasPendingEscape = false
						switch sourceByte {
						case 'r':
							sourceByte = '\r'
						case 'n':
							sourceByte = '\n'
						case '\\':
						default:
							return fmt.Errorf("encoding record data: %w", common.ErrInvalidRecord)
						}
						if hasPendingEndOfRecord {
							wireBuffer = append(wireBuffer, common.RecordEscape, common.RecordEOR)
							hasPendingEndOfRecord = false
						}
						currentRecordHasData = true
						wireBuffer = common.AppendRecordByte(wireBuffer, sourceByte)
						continue
					}
					if sourceByte == '\\' {
						hasPendingEscape = true
						continue
					}
					if hasPendingEndOfRecord {
						wireBuffer = append(wireBuffer, common.RecordEscape, common.RecordEOR)
						hasPendingEndOfRecord = false
					}
					if sourceByte == '\n' {
						hasPendingEndOfRecord = true
						pendingRecordHasData = currentRecordHasData
						currentRecordHasData = false
						continue
					}
					currentRecordHasData = true
					wireBuffer = common.AppendRecordByte(wireBuffer, sourceByte)
					continue
				}
				switch sourceByte {
				case '\r':
					wireBuffer = append(wireBuffer, '\r', 0)
				case '\n':
					wireBuffer = append(wireBuffer, '\r', '\n')
				default:
					wireBuffer = append(wireBuffer, sourceByte)
				}
			}
			if localReadErr == io.EOF && isRecordStructure {
				if hasPendingEscape {
					return fmt.Errorf("encoding record data: %w", common.ErrInvalidRecord)
				}
				switch {
				case hasPendingEndOfRecord && pendingRecordHasData:
					wireBuffer = append(wireBuffer, common.RecordEscape, common.RecordEOR)
					wireBuffer = append(wireBuffer, common.RecordEscape, common.RecordEOF)
				case hasPendingEndOfRecord:
					wireBuffer = append(wireBuffer, common.RecordEscape, common.RecordEOR|common.RecordEOF)
				case currentRecordHasData:
					wireBuffer = append(wireBuffer, common.RecordEscape, common.RecordEOR|common.RecordEOF)
				default:
					wireBuffer = append(wireBuffer, common.RecordEscape, common.RecordEOF)
				}
			}
			wireChunk = wireBuffer
		}

		if len(wireChunk) > 0 {
			if err := writeAllToDataConn(wireChunk); err != nil {
				return err
			}
		}
		if localReadErr == io.EOF {
			break
		}
		if localReadErr != nil {
			return fmt.Errorf("reading local file: %w", localReadErr)
		}
	}
	return nil
}

func validateClientTransferSettings(fileType pi.TypeCode, fileMode pi.ModeCode, fileStructure pi.StructureCode) error {
	if fileMode != pi.STREAM ||
		(fileType != pi.ASCII && fileType != pi.IMAGE) ||
		(fileStructure != pi.FILE && (fileStructure != pi.RECORD || fileType != pi.ASCII)) {
		return fmt.Errorf("unsupported FTP transfer settings: %w", errors.ErrUnsupported)
	}
	return nil
}
