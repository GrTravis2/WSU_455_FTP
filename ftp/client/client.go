// WSU 455 Semester Project - FTP
// FTP Client functionality
package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"
	"unicode"

	"wsu455ftp/ftp/common"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
	"wsu455ftp/ftp/server"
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

func (client *clientSession) Retrieve(localPath string, remotePath string) error {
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
		localPath,
		pi.MakeRetrCmd(remotePath),
		// retrieve a file from the server and "store" locally
		server.StoreHelper,
	)
}

func (client *clientSession) Store(localPath string, remotePath string) error {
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
		localPath,
		pi.MakeStorCmd(remotePath),
		// client is "retrieving" a local file and storing on server
		server.RetrieveHelper,
	)
}

func fileOperationHelper(
	client *clientSession,
	dataConn net.Conn,
	path string,
	cmd pi.FTPCommand,
	dataHandlerFn func(net.Conn, *os.File, pi.TypeCode, pi.ModeCode, pi.StructureCode) error,
) error {
	// defer close in case of early return, its ok to close twice after handler called
	// net.Conn.Close() does not panic if already closed :)
	defer dataConn.Close()
	// send command and catch responses
	reply, err := client.sendCmd(cmd)
	if err != nil {
		return err
	}
	// check if data transfer started
	if reply.Code != constants.FileStatusOkReply.Code {
		return fmt.Errorf("Retrieve initiation failed: %v", reply.String())
	}
	_, err = os.Stat(path)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		if cmd.Token == pi.STOR { // client can't store a file that DNE locally
			return constants.ErrFileNotFound
		}
		// must be a retrieve command
	}
	var file *os.File = nil
	if cmd.Token == pi.STOR {
		file, err = os.OpenFile(path, os.O_RDONLY, 0o644)
	} else {
		file, err = os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	}
	if err != nil { // some misc error
		return fmt.Errorf("%w: %w", constants.ErrFileNotFound, err)
	}
	err = dataHandlerFn(dataConn, file, client.Type, client.Mode, client.Structure)
	if err != nil { // error in retrieve file operation
		return err
	}
	dataConn.Close() // close connection to trigger server reply
	reply, err = common.WaitForReply(client.openConn, &client.reader)
	if reply.Code != constants.FileTransferSuccessfulReply.Code {
		return fmt.Errorf("File operation failed: %v", reply.String())
	}
	return nil
}

// func RetrieveHelper(
// 	conn net.Conn,
// 	file *os.File,
// 	fileType pi.TypeCode,
// 	fileMode pi.ModeCode,
// 	fileStructure pi.StructureCode,
// ) error {
// 	// common.NotImplementedError()
// 	return nil
// }

// func StoreHelper(
// 	conn net.Conn,
// 	file *os.File,
// 	fileType pi.TypeCode,
// 	fileMode pi.ModeCode,
// 	fileStructure pi.StructureCode,
// ) error {
// 	// common.NotImplementedError()
// 	return nil
// }
