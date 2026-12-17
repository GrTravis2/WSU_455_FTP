package server

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
	"wsu455ftp/ftp/common"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
)

func startTCPServer(t *testing.T, dir string) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Errorf("accept: %v", err)
				}
				return
			}
			session := makeDefaultControlSession(conn)
			session.MockDB[constants.DEFAULT_USER] = userAccount{constants.DEFAULT_PASS, dir, true, true}
			startControlSession(t, session)
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("test server did not stop")
		}
	})
	return listener
}

func newTCPControlSession(t *testing.T, dir string) (net.Conn, *bufio.Reader) {
	t.Helper()
	listener := startTCPServer(t, dir)
	conn, err := net.DialTimeout("tcp4", listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	readControlReply(t, reader, constants.ServiceReadyReply.String(), "TCP greeting")
	tcpCommand(t, conn, reader, "USER "+constants.DEFAULT_USER, 331)
	tcpCommand(t, conn, reader, "PASS "+constants.DEFAULT_PASS, 230)
	return conn, reader
}

func tcpCommand(t *testing.T, conn net.Conn, reader *bufio.Reader, command string, code uint32) pi.FTPReply {
	t.Helper()
	if _, err := io.WriteString(conn, command+"\r\n"); err != nil {
		t.Fatal(err)
	}
	reply, err := common.WaitForReply(conn, reader)
	if err != nil || reply.Code != code {
		t.Fatalf("%s: expected FTP %d, found %v, error %v", command, code, reply, err)
	}
	return reply
}

func passiveConnection(t *testing.T, conn net.Conn, reader *bufio.Reader) net.Conn {
	t.Helper()
	addr, err := pi.ParseFTPPasvReply(tcpCommand(t, conn, reader, "PASV", 227))
	if err != nil {
		t.Fatal(err)
	}
	data, err := net.DialTimeout("tcp4", net.JoinHostPort(addr.Ip.String(), strconv.Itoa(int(addr.Port))), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { data.Close() })
	if err := data.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return data
}

func tcpTransfer(t *testing.T, conn net.Conn, reader *bufio.Reader, cmd pi.FTPCommand, payload []byte) []byte {
	t.Helper()
	data := passiveConnection(t, conn, reader)
	defer data.Close()
	tcpCommand(t, conn, reader, cmd.String(), 150)
	var received []byte
	var err error
	if cmd.Token == pi.STOR {
		_, err = io.Copy(data, bytes.NewReader(payload))
	} else {
		received, err = io.ReadAll(data)
	}
	if err != nil {
		t.Fatal(err)
	}
	data.Close()
	readControlReply(t, reader, constants.FileTransferSuccessfulReply.String(), cmd.String())
	return received
}

func TestIntegrationTransfers(t *testing.T) {
	dir := t.TempDir()
	conn, reader := newTCPControlSession(t, dir)
	payload := MakePayload(1000000)
	for _, tc := range []struct {
		caseName    string
		settings    []string
		local, wire []byte
	}{
		{"default ASCII", nil, []byte("first\nsecond\rtail\r"), []byte("first\r\nsecond\r\x00tail\r\x00")},
		{"large IMAGE", []string{"TYPE I"}, payload, payload},
		{"empty overwrite", nil, nil, nil},
		{"record", []string{"TYPE A", "STRU R"}, []byte("first\n\nr\\n\\r\\\\\xff\n"), []byte("first\xff\x01\xff\x01r\n\r\\\xff\xff\xff\x03")},
	} {
		t.Run(tc.caseName, func(t *testing.T) {
			for _, setting := range tc.settings {
				tcpCommand(t, conn, reader, setting, 200)
			}
			tcpTransfer(t, conn, reader, pi.MakeStorCmd("file"), tc.wire)
			contents, err := os.ReadFile(filepath.Join(dir, "file"))
			if err != nil {
				t.Fatal(err)
			}
			CompareBytesHelper(t, contents, tc.local, "STOR "+tc.caseName)
			contents = tcpTransfer(t, conn, reader, pi.MakeRetrCmd("file"), nil)
			CompareBytesHelper(t, contents, tc.wire, "RETR "+tc.caseName)
		})
	}
	tcpCommand(t, conn, reader, "QUIT", 221)
}

func TestIntegrationRecovery(t *testing.T) {
	conn, reader := newTCPControlSession(t, t.TempDir())
	data := passiveConnection(t, conn, reader)
	tcpCommand(t, conn, reader, "RETR missing", 550)
	data.Close()
	tcpCommand(t, conn, reader, "STRU R", 200)
	data = passiveConnection(t, conn, reader)
	tcpCommand(t, conn, reader, "STOR interrupted", 150)
	if _, err := data.Write([]byte("incomplete\xff")); err != nil {
		t.Fatal(err)
	}
	data.Close()
	readControlReply(t, reader, constants.DataConnectionAbortedReply.String(), "missing record EOF")
	tcpCommand(t, conn, reader, "STRU F", 200)
	tcpTransfer(t, conn, reader, pi.MakeStorCmd("recovered"), []byte("complete"))
	contents := tcpTransfer(t, conn, reader, pi.MakeRetrCmd("recovered"), nil)
	CompareBytesHelper(t, contents, []byte("complete"), "recovered transfer")
	tcpCommand(t, conn, reader, "QUIT", 221)
}

func TestIntegrationSessions(t *testing.T) {
	dir := t.TempDir()
	first, firstReader := newTCPControlSession(t, dir)
	second, secondReader := newTCPControlSession(t, dir)
	tcpCommand(t, first, firstReader, "TYPE I", 200)
	firstData := passiveConnection(t, first, firstReader)
	secondData := passiveConnection(t, second, secondReader)
	tcpCommand(t, first, firstReader, "STOR binary", 150)
	tcpCommand(t, second, secondReader, "STOR ascii", 150)
	for _, data := range []net.Conn{firstData, secondData} {
		if _, err := io.WriteString(data, "line\r\n"); err != nil {
			t.Fatal(err)
		}
		data.Close()
	}
	readControlReply(t, firstReader, constants.FileTransferSuccessfulReply.String(), "binary upload")
	readControlReply(t, secondReader, constants.FileTransferSuccessfulReply.String(), "ASCII upload")
	for _, tc := range []struct {
		conn       net.Conn
		reader     *bufio.Reader
		path, want string
	}{
		{first, firstReader, "binary", "line\r\n"},
		{second, secondReader, "ascii", "line\n"},
	} {
		contents, err := os.ReadFile(filepath.Join(dir, tc.path))
		if err != nil {
			t.Fatal(err)
		}
		CompareBytesHelper(t, contents, []byte(tc.want), tc.path)
		contents = tcpTransfer(t, tc.conn, tc.reader, pi.MakeRetrCmd(tc.path), nil)
		CompareBytesHelper(t, contents, []byte("line\r\n"), "session download")
		tcpCommand(t, tc.conn, tc.reader, "QUIT", 221)
	}
}
