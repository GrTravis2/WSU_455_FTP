// WSU 455 Semester Project - FTP
// FTP Client functionality
package client

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"time"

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

// Create and authenticate a new client session
func NewSession(user string, pass string, serverIP string, serverPort string) (clientSession, error) {
	conn, err := net.DialTimeout("tcp", serverIP+":"+serverPort, time.Second*5)
	if err != nil {
		return clientSession{}, fmt.Errorf("unable to establish connection: %v", err)
	}
	client := clientSession{
		username:   user,
		password:   pass,
		serverIp:   serverIP,
		serverPort: serverPort,
		openConn:   conn,
		reader:     *bufio.NewReader(conn),
		Type:       pi.ASCII,
		Mode:       pi.STREAM,
		Structure:  pi.FILE,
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

func (client *clientSession) SetPort(ipV4 string, port uint16) error {
	common.NotImplementedError()
	return nil
}

func (client *clientSession) SetType(typeCode pi.TypeCode, formatCode pi.FormatCode, byteSize uint8) error {
	common.NotImplementedError()
	return nil
}

func (client *clientSession) SetMode(code pi.ModeCode) error {
	common.NotImplementedError()
	return nil
}

func (client *clientSession) SetStru(code pi.StructureCode) error {
	common.NotImplementedError()
	return nil
}

func (client *clientSession) Retrieve(path string) error {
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
	path string,
	cmd pi.FTPCommand,
	dataHandlerFn func(net.Conn, string, pi.TypeCode, pi.ModeCode, pi.StructureCode) error,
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
	err = dataHandlerFn(dataConn, path, client.Type, client.Mode, client.Structure)
	if err != nil { // error in retrieve file operation
		return fmt.Errorf("File operation failed failed: %v", reply.String())
	}
	dataConn.Close() // close connection to trigger server reply
	reply, err = common.WaitForReply(client.openConn, &client.reader)
	if reply.Code != constants.FileTransferSuccessfulReply.Code {
		return fmt.Errorf("File operation failed: %v", reply.String())
	}
	return nil
}

func retrieveHelper(
	conn net.Conn,
	path string,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
) error {
	// common.NotImplementedError()
	return nil
}

func storeHelper(
	conn net.Conn,
	path string,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
) error {
	// common.NotImplementedError()
	return nil
}
