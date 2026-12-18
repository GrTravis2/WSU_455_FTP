// WSU 455 Semester Project - FTP
// FTP Server Tests
package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
	"wsu455ftp/ftp/common"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
)

const ServerIP string = "127.0.0.1"
const ServerPort string = "5678"

// start a control session and check cleanup when it ends
func startControlSession(t *testing.T, session controlSession) func() {
	t.Helper()
	active_sessions := map[net.Conn]struct{}{session.controlConn: {}}
	var mutex sync.Mutex
	var wg sync.WaitGroup
	wg.Add(1)
	go controlSessionHandler(&session, &wg, &mutex, active_sessions)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	wait := func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("control session did not finish")
		}
		if session.root != nil || session.account != nil {
			t.Fatal("terminated session retained file access")
		}
		mutex.Lock()
		defer mutex.Unlock()
		if len(active_sessions) != 0 {
			t.Fatal("terminated session is still active")
		}
	}
	t.Cleanup(func() {
		session.controlConn.Close()
		wait()
	})
	return wait
}

func readControlReply(t *testing.T, reader *bufio.Reader, expected string, caseName string) {
	t.Helper()
	actual, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("%s case: unable to read reply: %v", caseName, err)
	}
	if actual != expected {
		t.Fatalf("%s case: found reply %q, expected %q", caseName, actual, expected)
	}
}

func TestControlSessionLifecycle(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir(constants.DEFAULT_ROOT_DIR, 0o700); err != nil {
		t.Fatal(err)
	}
	conn, client := net.Pipe()
	t.Cleanup(func() { client.Close() })
	client.SetDeadline(time.Now().Add(3 * time.Second))
	wait := startControlSession(t, makeDefaultControlSession(conn))
	reader := bufio.NewReader(client)
	readControlReply(t, reader, "220 Service ready\r\n", "service ready greeting")
	if _, err := io.WriteString(client, "USER user\r\n"); err != nil {
		t.Fatal(err)
	}
	readControlReply(t, reader, constants.UsernameOkReply.String(), "user check")
	if _, err := io.WriteString(client, "PASS password\r\n"); err != nil {
		t.Fatal(err)
	}
	readControlReply(t, reader, constants.UserLoggedInReply.String(), "pass check")

	// repeated commands show that NOOP leaves the connection open
	for i := 0; i < 2; i++ {
		if _, err := io.WriteString(client, "NOOP\r\n"); err != nil {
			t.Fatal(err)
		}
		readControlReply(t, reader, "200 Command okay\r\n", "connection open")
	}
	// a parsed but unimplemented command must not produce 000
	if _, err := io.WriteString(client, "USER alice\r\n"); err != nil {
		t.Fatal(err)
	}
	readControlReply(t, reader, constants.NotLoggedInReply.String(), "user not found")

	// buffered commands after QUIT must not be processed
	if _, err := io.WriteString(client, "QUIT\r\nNOOP\r\n"); err != nil {
		t.Fatal(err)
	}
	readControlReply(t, reader, "221 Service closing control connection\r\n", "commands after quit must not be parsed")
	if b, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("expected EOF after QUIT, found byte %q and error %v", b, err)
	}
	wait()
}

func TestControlSessionDisconnect(t *testing.T) {
	for _, caseName := range []string{"before greeting", "EOF", "partial command", "read error"} {
		t.Run(caseName, func(t *testing.T) {
			conn, client := net.Pipe()
			t.Cleanup(func() { client.Close() })
			client.SetDeadline(time.Now().Add(3 * time.Second))
			if caseName == "before greeting" {
				client.Close()
			}
			wait := startControlSession(t, makeDefaultControlSession(conn))
			if caseName != "before greeting" {
				readControlReply(t, bufio.NewReader(client), "220 Service ready\r\n", caseName)
				if caseName == "partial command" {
					if _, err := io.WriteString(client, "NOOP\r"); err != nil {
						t.Fatal(err)
					}
				}
				if caseName == "read error" {
					conn.Close()
				} else {
					client.Close()
				}
			}
			wait()
		})
	}
}

// fail a selected write while keeping the other end of the pipe open
type failingWriteConn struct {
	net.Conn
	writes int
	failAt int
	short  bool
}

func (conn *failingWriteConn) Write(b []byte) (int, error) {
	conn.writes++
	if conn.writes == conn.failAt {
		if conn.short {
			return len(b) - 1, nil
		}
		return 0, io.ErrClosedPipe
	}
	return conn.Conn.Write(b)
}

func TestControlSessionFailedWrite(t *testing.T) {
	var testCases = []struct {
		caseName string
		command  string
		failAt   int
		short    bool
	}{
		{"greeting", "", 1, false},
		{"NOOP reply", "NOOP\r\n", 2, false},
		{"QUIT reply", "QUIT\r\n", 2, false},
		{"500 reply", "UNKNOWN\r\n", 2, false},
		{"501 reply", "TYPE X\r\n", 2, false},
		{"short error reply", "QUIT extra\r\n", 2, true},
		{"short greeting", "", 1, true},
		{"short reply", "NOOP\r\n", 2, true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			conn, client := net.Pipe()
			t.Cleanup(func() { client.Close() })
			client.SetDeadline(time.Now().Add(3 * time.Second))
			failingConn := &failingWriteConn{Conn: conn, failAt: tc.failAt, short: tc.short}
			wait := startControlSession(t, makeDefaultControlSession(failingConn))
			reader := bufio.NewReader(client)
			if tc.command != "" {
				readControlReply(t, reader, "220 Service ready\r\n", tc.caseName)
				if _, err := io.WriteString(client, tc.command); err != nil {
					t.Fatal(err)
				}
			}
			wait()
			if b, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("expected closed connection, found byte %q and error %v", b, err)
			}
		})
	}
}

func TestControlSessionErrorRecovery(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir(constants.DEFAULT_ROOT_DIR, 0o700); err != nil {
		t.Fatal(err)
	}
	conn, client := net.Pipe()
	t.Cleanup(func() { client.Close() })
	client.SetDeadline(time.Now().Add(3 * time.Second))
	wait := startControlSession(t, makeDefaultControlSession(conn))
	reader := bufio.NewReader(client)
	readControlReply(t, reader, "220 Service ready\r\n", "service ready greeting")
	if _, err := io.WriteString(client, "USER user\r\n"); err != nil {
		t.Fatal(err)
	}
	readControlReply(t, reader, constants.UsernameOkReply.String(), "user check")
	if _, err := io.WriteString(client, "PASS password\r\n"); err != nil {
		t.Fatal(err)
	}
	readControlReply(t, reader, constants.UserLoggedInReply.String(), "pass check")

	var testCases = []struct {
		command  string
		reply    string
		caseName string
	}{
		{"RETR report.txt", constants.DataConnectionFailToOpenReply.String(), "RETR before PASV"},
		{"STOR report.txt", constants.DataConnectionFailToOpenReply.String(), "STOR before PASV"},
		{"UNKNOWN", "500 Syntax error, command unrecognized\r\n", "unknown cmd"},
		{"TYPE X", "501 Syntax error in parameters or arguments\r\n", "basic type"},
		{"MODE X", "501 Syntax error in parameters or arguments\r\n", "basic mode"},
		{"STRU X", "501 Syntax error in parameters or arguments\r\n", "basic stru"},
		{"PORT 1,2,3", "501 Syntax error in parameters or arguments\r\n", "basic port"},
		{"USER", "501 Syntax error in parameters or arguments\r\n", "user no args"},
		{"NOOP extra", "501 Syntax error in parameters or arguments\r\n", "noop extra args"},
		{"QUIT extra", "501 Syntax error in parameters or arguments\r\n", "quit extra args"},
		{"USER alice", fmt.Sprintf("%d %s\r\n", constants.NotLoggedInReply.Code, constants.NotLoggedInReply.Msg), "user not found"},
		{"PASS secret", "530 Login failed. PASS command must follow a USER command\r\n", "pass not recognized"},
		{"TYPE I", "200 Command okay\r\n", "TYPE I"},
		{"TYPE A", "200 Command okay\r\n", "TYPE A"},
		{"type a n", "200 Command okay\r\n", "type a n"},
		{"type i", "200 Command okay\r\n", "type i"},
		{"TYPE A T", "504 Command not implemented for that parameter\r\n", "TYPE A T"},
		{"TYPE A C", "504 Command not implemented for that parameter\r\n", "TYPE A C"},
		{"TYPE E", "504 Command not implemented for that parameter\r\n", "TYPE E"},
		{"TYPE E N", "504 Command not implemented for that parameter\r\n", "TYPE E N"},
		{"TYPE E T", "504 Command not implemented for that parameter\r\n", "TYPE E T"},
		{"TYPE E C", "504 Command not implemented for that parameter\r\n", "TYPE E C"},
		{"TYPE L 8", "504 Command not implemented for that parameter\r\n", "TYPE L 8"},
		{"TYPE L 16", "504 Command not implemented for that parameter\r\n", "TYPE L 16"},
		{"TYPE", "501 Syntax error in parameters or arguments\r\n", "TYPE"},
		{"TYPE A X", "501 Syntax error in parameters or arguments\r\n", "TYPE A X"},
		{"TYPE A N 8", "501 Syntax error in parameters or arguments\r\n", "TYPE A extra byte size"},
		{"TYPE E N 8", "501 Syntax error in parameters or arguments\r\n", "TYPE E extra byte size"},
		{"TYPE I extra", "501 Syntax error in parameters or arguments\r\n", "TYPE I extra"},
		{"TYPE L", "501 Syntax error in parameters or arguments\r\n", "TYPE L"},
		{"TYPE L 0", "501 Syntax error in parameters or arguments\r\n", "TYPE L 0"},
		{"TYPE L 8 N", "501 Syntax error in parameters or arguments\r\n", "TYPE L extra format"},
		{"TYPE L 256", "501 Syntax error in parameters or arguments\r\n", "TYPE L invalid byte size"},
		{"MODE S", "200 Command okay\r\n", "MODE S"},
		{"mode s", "200 Command okay\r\n", "mode s"},
		{"MODE B", "504 Command not implemented for that parameter\r\n", "MODE B"},
		{"MODE C", "504 Command not implemented for that parameter\r\n", "MODE C"},
		{"MODE", "501 Syntax error in parameters or arguments\r\n", "MODE"},
		{"MODE S extra", "501 Syntax error in parameters or arguments\r\n", "MODE S extra"},
		{"STRU F", "200 Command okay\r\n", "STRU F"},
		{"stru f", "200 Command okay\r\n", "stru f"},
		{"STRU R", "504 Command not implemented for that parameter\r\n", "STRU R"},
		{"STRU P", "504 Command not implemented for that parameter\r\n", "STRU P"},
		{"STRU", "501 Syntax error in parameters or arguments\r\n", "STRU"},
		{"STRU F extra", "501 Syntax error in parameters or arguments\r\n", "STRU F extra"},
		{"RETR report.txt", constants.NotLoggedInReply.String(), "access revoked after USER"},
		{"STOR report.txt", constants.NotLoggedInReply.String(), "access revoked after USER"},
	}
	for _, tc := range testCases {
		// the next command must work even when both arrive in one write
		if _, err := io.WriteString(client, tc.command+"\r\nNOOP\r\n"); err != nil {
			t.Fatal(err)
		}
		readControlReply(t, reader, tc.reply, tc.caseName)
		readControlReply(t, reader, "200 Command okay\r\n", tc.caseName)
	}
	if _, err := io.WriteString(client, "QUIT\r\n"); err != nil {
		t.Fatal(err)
	}
	readControlReply(t, reader, "221 Service closing control connection\r\n", "quit session closes connection")
	if b, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("expected EOF after QUIT, found byte %q and error %v", b, err)
	}
	wait()
}

func TestTransferCancellation(t *testing.T) {
	for _, phase := range []string{"accept RETR", "accept STOR", "upload", "download"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			if phase == "download" {
				if err := os.WriteFile(filepath.Join(dir, "file"), MakePayload(8*1024*1024), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			control, client := net.Pipe()
			defer client.Close()
			client.SetDeadline(time.Now().Add(3 * time.Second))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			session := makeDefaultControlSession(control)
			session.ctx, session.dataConnListener = ctx, listener
			session.MockDB[constants.DEFAULT_USER] = userAccount{constants.DEFAULT_PASS, dir, true, true}
			wait := startControlSession(t, session)
			reader := bufio.NewReader(client)
			readControlReply(t, reader, constants.ServiceReadyReply.String(), phase)
			if _, err := io.WriteString(client, "USER user\r\nPASS password\r\n"); err != nil {
				t.Fatal(err)
			}
			readControlReply(t, reader, constants.UsernameOkReply.String(), phase)
			readControlReply(t, reader, constants.UserLoggedInReply.String(), phase)
			if !strings.HasPrefix(phase, "accept") {
				data, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer data.Close()
				if err := data.(*net.TCPConn).SetReadBuffer(1024); err != nil {
					t.Fatal(err)
				}
			}
			command := "RETR file\r\n"
			if phase == "upload" || phase == "accept STOR" {
				command = "STOR file\r\n"
			}
			if _, err := io.WriteString(client, command); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(phase, "accept") {
				readControlReply(t, reader, constants.FileStatusOkReply.String(), phase)
			}
			cancel()
			control.Close()
			wait()
			if err := listener.Close(); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("passive listener remained open: %v", err)
			}
		})
	}
}

func TestControlSessionHandlers(t *testing.T) {
	session := controlSession{
		Path: "/files", Type: pi.ASCII,
		Mode: pi.STREAM, Structure: pi.FILE,
	}
	expected := session
	reply, err := session.RouteHandler(&pi.FTPCommand{Token: pi.NOOP})
	if err != nil || reply.String() != "200 Command okay\r\n" || !ControlSessionsMatch(&session, &expected) {
		t.Fatalf("NOOP changed state or returned an unexpected result: %#v, %v, %#v", reply, err, session)
	}
	reply, err = session.RouteHandler(&pi.FTPCommand{Token: pi.QUIT})
	expected.Done = true
	if err != nil || reply.String() != "221 Service closing control connection\r\n" || !ControlSessionsMatch(&session, &expected) {
		t.Fatalf("QUIT did not finish session correctly: %#v, %v, %#v", reply, err, session)
	}
}

func TestTypeHandler(t *testing.T) {
	var testCases = []struct {
		command  string
		code     uint32
		expected pi.TypeCode
		caseName string
	}{
		{"TYPE A", 200, pi.ASCII, "ASCII default format"},
		{"TYPE A N", 200, pi.ASCII, "ASCII Non-print"},
		{"TYPE I", 200, pi.IMAGE, "Image"},
		{"TYPE A T", 504, pi.IMAGE, "ASCII Telnet"},
		{"TYPE A C", 504, pi.IMAGE, "ASCII carriage control"},
		{"TYPE E N", 504, pi.IMAGE, "EBCDIC Non-print"},
		{"TYPE E T", 504, pi.IMAGE, "EBCDIC Telnet"},
		{"TYPE E C", 504, pi.IMAGE, "EBCDIC carriage control"},
		{"TYPE L 8", 504, pi.IMAGE, "Local 8"},
		{"TYPE L 16", 504, pi.IMAGE, "Local 16"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			session := makeDefaultControlSession(nil)
			session.Path, session.Type = "/files", pi.IMAGE
			if tc.code == 200 && tc.expected == pi.IMAGE {
				session.Type = pi.ASCII
			}
			expected := session
			expected.Type = tc.expected
			cmds, err := pi.Interpret(tc.command + "\r\n")
			if err != nil || len(cmds) != 1 {
				t.Fatalf("unable to interpret %q: %v", tc.command, err)
			}
			reply, err := session.RouteHandler(&cmds[0])
			if err != nil || reply.Code != tc.code ||
				session.Path != expected.Path || session.Type != expected.Type ||
				session.Mode != expected.Mode || session.Structure != expected.Structure ||
				session.Done != expected.Done || len(session.MockDB) != 1 ||
				session.MockDB[constants.DEFAULT_USER].Password != constants.DEFAULT_PASS {
				t.Fatalf("unexpected TYPE result: %#v, %v, session %#v, expected %#v", reply, err, session, expected)
			}
		})
	}
}

func TestModeHandler(t *testing.T) {
	var testCases = []struct {
		command  string
		code     uint32
		expected pi.ModeCode
		caseName string
	}{
		{"MODE S", 200, pi.STREAM, "Stream"},
		{"MODE B", 504, pi.STREAM, "Block"},
		{"MODE C", 504, pi.STREAM, "Compressed"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			session := makeDefaultControlSession(nil)
			session.Path, session.Type = "/files", pi.IMAGE
			if tc.code == 200 {
				session.Mode = pi.BLOCK
			}
			expected := session
			expected.Mode = tc.expected
			cmds, err := pi.Interpret(tc.command + "\r\n")
			if err != nil || len(cmds) != 1 {
				t.Fatalf("unable to interpret %q: %v", tc.command, err)
			}
			reply, err := session.RouteHandler(&cmds[0])
			if err != nil || reply.Code != tc.code ||
				session.Path != expected.Path || session.Type != expected.Type ||
				session.Mode != expected.Mode || session.Structure != expected.Structure ||
				session.Done != expected.Done || len(session.MockDB) != 1 ||
				session.MockDB[constants.DEFAULT_USER].Password != constants.DEFAULT_PASS {
				t.Fatalf("unexpected MODE result: %#v, %v, session %#v, expected %#v", reply, err, session, expected)
			}
		})
	}
}

func TestStructureHandler(t *testing.T) {
	var testCases = []struct {
		command  string
		code     uint32
		expected pi.StructureCode
		caseName string
	}{
		{"STRU F", 200, pi.FILE, "File"},
		{"STRU R", 200, pi.RECORD, "Record"},
		{"STRU P", 504, pi.FILE, "Page"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			session := makeDefaultControlSession(nil)
			session.Path, session.Type = "/files", pi.ASCII
			if tc.code == 200 && tc.expected == pi.FILE {
				session.Structure = pi.RECORD
			}
			expected := session
			expected.Structure = tc.expected
			cmds, err := pi.Interpret(tc.command + "\r\n")
			if err != nil || len(cmds) != 1 {
				t.Fatalf("unable to interpret %q: %v", tc.command, err)
			}
			reply, err := session.RouteHandler(&cmds[0])
			if err != nil || reply.Code != tc.code ||
				session.Path != expected.Path || session.Type != expected.Type ||
				session.Mode != expected.Mode || session.Structure != expected.Structure ||
				session.Done != expected.Done || len(session.MockDB) != 1 ||
				session.MockDB[constants.DEFAULT_USER].Password != constants.DEFAULT_PASS {
				t.Fatalf("unexpected STRU result: %#v, %v, session %#v, expected %#v", reply, err, session, expected)
			}
		})
	}
}

// Testing Helpers

// Compare two control sessions, return true if all values outside of the mock
// database map are the same, false otherwise.
func ControlSessionsMatch(lhs *controlSession, rhs *controlSession) bool {
	return lhs.Path == rhs.Path &&
		lhs.Type == rhs.Type &&
		lhs.Mode == rhs.Mode &&
		lhs.Structure == rhs.Structure &&
		lhs.Done == rhs.Done
}

// Temp file Helper
func TempFileHelper(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.txt")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// payloadGen
func MakePayload(size int) []byte {
	rng := rand.New(rand.NewSource(1))
	data := make([]byte, size)
	rng.Read(data)
	if size >= 4 {
		data[0] = '\r'
		data[1] = '\n'
		data[2] = 0
		data[size-1] = 0xFF
	}
	return data
}

// run-retrieve Helper
// this will connect a fake client to the retrievehelper
func RunRetrieveHelper(
	t *testing.T,
	path string,
	fileType pi.TypeCode,
	fileStructure pi.StructureCode,
	receiver io.Writer,
) (int64, error) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		return 0, constants.ErrFileNotFound
	}
	defer file.Close()
	serverSideDataConn, clientSideDataConn := net.Pipe()
	defer clientSideDataConn.Close()
	serverSideDataConn.SetDeadline(time.Now().Add(3 * time.Second))
	clientSideDataConn.SetDeadline(time.Now().Add(3 * time.Second))

	type copyResult struct {
		bytesCopied int64
		err         error
	}
	endChannel := make(chan copyResult, 1)
	go func() {
		// reciever, readError = io.ReadAll(client)
		n, readError := io.Copy(receiver, clientSideDataConn)
		clientSideDataConn.Close()
		endChannel <- copyResult{n, readError}
		close(endChannel)
	}()
	helpErr := common.RetrieveHelper(serverSideDataConn, file, fileType, pi.STREAM, fileStructure)
	serverSideDataConn.Close()
	result := <-endChannel
	return result.bytesCopied, errors.Join(result.err, helpErr)
}

// helper to check that the bytes recieved match the bytes expected
// on a missmatch it will report where they differ without printing the contents
func CompareBytesHelper(t *testing.T, recieved []byte, wanted []byte, caseFail string) {
	t.Helper()
	if bytes.Equal(recieved, wanted) {
		return
	}
	counter := 0
	for counter < len(recieved) && counter < len(wanted) && recieved[counter] == wanted[counter] {
		counter++
	}
	t.Fatalf("%s Case: recieved %d total bytes, wanted %d byte amount, first mismatch occured at index %d", caseFail, len(recieved), len(wanted), counter)
}

// this test is for verifying retrieve is able to retrieve a small file properly.
func TestRetrieveHelperSmallFile(t *testing.T) {
	testString := []byte("test line one\ntest line two\n")
	var received bytes.Buffer
	path := TempFileHelper(t, testString)
	retrieved, err := RunRetrieveHelper(t, path, pi.IMAGE, pi.FILE, &received)
	if err != nil {
		t.Fatalf("%v error occured", err)
	}
	if retrieved != int64(len(testString)) { // cast ok int64 > int
		t.Fatalf("not all bytes received")
	}
	CompareBytesHelper(t, received.Bytes(), testString, "small file")
}

// this test is for verifying that an empty file is retrieved as zero bytes
func TestRetrieveHelperEmptyFile(t *testing.T) {
	testString := []byte("")
	var received bytes.Buffer
	path := TempFileHelper(t, testString)
	retrieved, err := RunRetrieveHelper(t, path, pi.IMAGE, pi.FILE, &received)
	if err != nil {
		t.Fatalf("%v error occured", err)
	}
	if retrieved != int64(len(testString)) { // cast ok int64 > int
		t.Fatalf("not all bytes received")
	}
	CompareBytesHelper(t, received.Bytes(), testString, "empty file")
}

// this test is for verifying that binary data is loading, this includes \r, \n, NUL, and 0xFF is retrieved byte for byte.
func TestRetrieveHelperBinaryFile(t *testing.T) {
	testdata := MakePayload(300)
	var received bytes.Buffer
	path := TempFileHelper(t, testdata)
	retrieved, err := RunRetrieveHelper(t, path, pi.IMAGE, pi.FILE, &received)
	if err != nil {
		t.Fatalf("%v error occured", err)
	}
	if retrieved != int64(len(testdata)) { // cast ok int64 > int
		t.Fatalf("not all bytes received")
	}
	CompareBytesHelper(t, received.Bytes(), testdata, "binary file")
}

// this test is for verifying that the retrievehelper is able to process large files.
func TestRetrieveHelperLargeFile(t *testing.T) {
	testdata := MakePayload(4*1024*1024 + 133)
	var received bytes.Buffer
	path := TempFileHelper(t, testdata)
	retrieved, err := RunRetrieveHelper(t, path, pi.IMAGE, pi.FILE, &received)
	if err != nil {
		t.Fatalf("%v error occured", err)
	}
	if retrieved != int64(len(testdata)) { // cast ok int64 > int
		t.Fatalf("not all bytes received")
	}
	CompareBytesHelper(t, received.Bytes(), testdata, "large file")
}

// Verifies that retrieving a file that does not exist will return not found and sends nothing over the connection.
func TestRetrieveHelperMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.txt")
	var received bytes.Buffer
	retrieved, err := RunRetrieveHelper(t, path, pi.IMAGE, pi.FILE, &received)
	if err == nil {
		t.Fatalf("Expected an error for a missing file, found nil")
	}
	if !errors.Is(err, constants.ErrFileNotFound) {
		t.Fatalf("Expected ErrFileNotFound, found %v", err)
	}
	if retrieved != 0 {
		t.Fatalf("Expected no bytes sent, found %d", retrieved)
	}
}

// Verifies that retrieving the directory returns ERRFileNotFound and sends nothing
func TestRetrieveHelperDirectoryPath(t *testing.T) {
	path := t.TempDir()
	var received bytes.Buffer
	retrieved, err := RunRetrieveHelper(t, path, pi.IMAGE, pi.FILE, &received)
	if err == nil {
		t.Fatalf("Expected an error for a directory, found nil")
	}
	if !errors.Is(err, constants.ErrFileNotFound) {
		t.Fatalf("Expected ErrFileNotFound, found %v", err)
	}
	if retrieved != 0 {
		t.Fatalf("Expected no bytes sent, found %d", retrieved)
	}
}

// func TestRetrieveHelperUnreadableFile(t *testing.T){
// 	if runtime.G00S == "windows" || os.Geteuid() == 0 {
// 		t.Skip
// 	}
// }

//RETR
//ASCII File (Done for now)
//Unreadable file

// STOR
func RunStoreHelper(
	t *testing.T,
	path string,
	fileType pi.TypeCode,
	fileStructure pi.StructureCode,
	reader io.Reader,
) (int64, error) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, constants.ErrFileNotFound
	}
	defer file.Close()
	serverSideDataConn, clientSideDataConn := net.Pipe()

	serverSideDataConn.SetDeadline(time.Now().Add(3 * time.Second))
	clientSideDataConn.SetDeadline(time.Now().Add(3 * time.Second))

	type copyResult struct {
		bytesCopied int64
		err         error
	}
	endChannel := make(chan copyResult, 1)
	go func() {
		n, readError := io.Copy(clientSideDataConn, reader)
		clientSideDataConn.Close() // method call: ends the upload
		endChannel <- copyResult{n, readError}
		close(endChannel)
	}()
	helpErr := common.StoreHelper(serverSideDataConn, file, fileType, pi.STREAM, fileStructure)
	serverSideDataConn.Close()
	result := <-endChannel
	return result.bytesCopied, errors.Join(result.err, helpErr)
}

// Small file(WIP)
func TestStoreHelperSmallFile(t *testing.T) {
	testString := []byte("test line one\ntest line two\n")
	reader := bytes.NewBuffer(testString)
	path := filepath.Join(t.TempDir(), "test.txt")
	sentBytes, err := RunStoreHelper(t, path, pi.IMAGE, pi.FILE, reader)
	if err != nil {
		t.Fatalf("StoreHelper returned an error: %v", err)
	}
	if sentBytes != int64(len(testString)) {
		t.Fatalf("not all bytes received")
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("Stored file could not be read:%v ", readErr)
	}
	CompareBytesHelper(t, data, testString, "small file")
}

// Empty file(WIP)
func TestStoreHelperEmptyFile(t *testing.T) {
	testString := bytes.NewBuffer([]byte{})
	path := filepath.Join(t.TempDir(), "test.txt")
	sentBytes, err := RunStoreHelper(t, path, pi.IMAGE, pi.FILE, testString)
	if err != nil {
		t.Fatalf("StoreHelper returned an error: %v", err)
	}
	if sentBytes != int64(len(testString.Bytes())) {
		t.Fatalf("not all bytes received")
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("Stored file could not be read:%v ", readErr)
	}
	if len(data) != 0 {
		t.Fatalf("Expected empty file, found %d bytes", len(data))
	}
}

// Binary file(WIP)
func TestStoreHelperBinaryFile(t *testing.T) {
	testdata := MakePayload(300)
	path := filepath.Join(t.TempDir(), "test.txt")
	sentBytes, err := RunStoreHelper(t, path, pi.IMAGE, pi.FILE, bytes.NewBuffer(testdata))
	if err != nil {
		t.Fatalf("StoreHelper returned an error: %v", err)
	}
	if sentBytes != int64(len(testdata)) {
		t.Fatalf("not all bytes received")
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("Stored file could not be read:%v ", readErr)
	}
	CompareBytesHelper(t, data, testdata, "binary file")
}

//ASCII file(WIP)
// func TestStoreHelperASCIIFile(t *testing.T) {
//     testdata := []byte("test line one\ntest line two\n")
//     path := filepath.Join(t.TempDir(), "test.txt")
//     err := RunStoreHelper(t, path, pi.ASCII, pi.FILE, testdata)
//     if err != nil {
//         t.Fatalf("StoreHelper returned an error: %v", err)
//     }
//     data, readErr := os.ReadFile(path)
//     if readErr != nil {
//         t.Fatalf("Stored file could not be read:%v ", readErr)
//     }
//     CompareBytesHelper(t, data, testdata, "ASCII file")
// }
//Large file(WIP)
//Overwrite existing file(WIP)
//Invalid destination(WIP)

func TestRetrieveHelper(t *testing.T) {
	var testCases = []struct {
		inputPath     string
		fileType      pi.TypeCode
		fileStructure pi.StructureCode
		caseName      string
	}{
		{"dog1.jpg", pi.IMAGE, pi.FILE, "simple jpg"},
		{"GoDZILLA.png", pi.IMAGE, pi.FILE, "simple png"},
		{"rowley.gif", pi.IMAGE, pi.FILE, "high quality gif"},
		{"german1.txt", pi.ASCII, pi.FILE, "simple txt"},
		{"technical1.txt", pi.ASCII, pi.FILE, "longer txt"},
	}

	for _, tc := range testCases {
		// Open file and compute size and hash to check
		// against helper later
		expected := sha256.New()
		path := filepath.Join(constants.ARTIFACT_DIR, tc.inputPath)
		srcFile, err := os.Open(path)
		if err != nil {
			t.Fatalf("%s case: Failed to open file: %v", tc.caseName, err)
		}
		expectedSize, err := io.Copy(expected, srcFile)
		srcFile.Close()
		if err != nil {
			t.Fatal(err)
		}

		// do the same using the helper to test
		received := sha256.New()
		receivedSize, err := RunRetrieveHelper(
			t,
			path,
			tc.fileType,
			tc.fileStructure,
			received,
		)
		if err != nil {
			t.Fatalf("%s case: Retrieve helper failed %v", tc.caseName, err)
		}

		// compare byte length and content (using hash)
		if receivedSize != expectedSize {
			t.Fatalf("%s case: expected %d bytes read, found %d",
				tc.caseName, expectedSize, receivedSize)
		}
		if !bytes.Equal(received.Sum(nil), expected.Sum(nil)) {
			t.Fatalf("%s case: received file contents do not match expected!",
				tc.caseName)
		}
	}
}

func TestStoreHelper(t *testing.T) {
	var testCases = []struct {
		inputPath     string
		fileType      pi.TypeCode
		fileStructure pi.StructureCode
		caseName      string
	}{
		{"dog1.jpg", pi.IMAGE, pi.FILE, "simple jpg"},
		{"GoDZILLA.png", pi.IMAGE, pi.FILE, "simple png"},
		{"rowley.gif", pi.IMAGE, pi.FILE, "high quality gif"},
		{"german1.txt", pi.ASCII, pi.FILE, "simple txt"},
		{"technical1.txt", pi.ASCII, pi.FILE, "longer txt"},
	}

	for _, tc := range testCases {
		// Open file and compute size and hash to check
		// against helper later
		expected := sha256.New()
		path := filepath.Join(constants.ARTIFACT_DIR, tc.inputPath)
		srcFile, err := os.Open(path)
		if err != nil {
			t.Fatalf("%s case: Failed to open file: %v", tc.caseName, err)
		}
		expectedSize, err := io.Copy(expected, srcFile)
		if err != nil {
			t.Fatal(err)
		}
		var reader bytes.Buffer
		srcFile.Seek(0, io.SeekStart) // reset file
		_, err = io.Copy(&reader, srcFile)
		if err != nil {
			t.Fatalf("%s case: unable to read from src file: %v", tc.caseName, err)
		}
		srcFile.Close()

		// do the same using the helper to test
		tempFile, err := os.CreateTemp(t.TempDir(), "*-stor")
		if err != nil {
			t.Fatalf("%s case: failed to create temp file for STOR", tc.caseName)
		}
		tempFile.Close()
		receivedSize, err := RunStoreHelper(
			t,
			tempFile.Name(),
			tc.fileType,
			tc.fileStructure,
			&reader,
		)
		if err != nil {
			t.Fatalf("%s case: Retrieve helper failed %v", tc.caseName, err)
		}
		received := sha256.New()
		file, err := os.Open(tempFile.Name())
		if err != nil {
			t.Fatalf("%s case: failed to open received file", tc.caseName)
		}
		defer file.Close()
		_, err = io.Copy(received, file)
		if err != nil {
			t.Fatalf("%s case: failed to digest received file", tc.caseName)
		}

		// compare byte length and content (using hash)
		if receivedSize != expectedSize {
			t.Fatalf("%s case: expected %d bytes read, found %d",
				tc.caseName, expectedSize, receivedSize)
		}
		if !bytes.Equal(received.Sum(nil), expected.Sum(nil)) {
			t.Fatalf("%s case: received file contents do not match expected!", tc.caseName)
		}
	}
}

func TestRecordTransfers(t *testing.T) {
	for _, tc := range []struct {
		name, local, upload, download string
	}{
		{"empty file", "", "\xff\x02", "\xff\x02"},
		{"empty record", "\n", "\xff\x03", "\xff\x03"},
		{"separate EOF", "one\n", "one\xff\x01\xff\x02", "one\xff\x03"},
		{"empty records", "\none\n\ntwo\n\n", "\xff\x01one\xff\x01\xff\x01two\xff\x01\xff\x03", "\xff\x01one\xff\x01\xff\x01two\xff\x01\xff\x03"},
		{"payload controls", "a\\r\\nb\\r\x00\\n\\\\\x00\x01\x02\x03\xff\n", "a\r\nb\r\x00\n\\\x00\x01\x02\x03\xff\xff\xff\x03", "a\r\nb\r\x00\n\\\x00\x01\x02\x03\xff\xff\xff\x03"},
		{"large record", strings.Repeat("x", 32767) + "\xff\nlast\n", strings.Repeat("x", 32767) + "\xff\xff\xff\x01last\xff\x03", strings.Repeat("x", 32767) + "\xff\xff\xff\x01last\xff\x03"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			session := newFileAccessSession(t, dir, true, true)
			reply, err := session.StructureHandler(&pi.StructureArgs{Code: pi.RECORD})
			if err != nil || reply != constants.CommandOkReply {
				t.Fatalf("STRU R: %v, %v", reply, err)
			}
			if reply, _ := fileTransfer(t, session, pi.MakeStorCmd("file"), tc.upload); reply != constants.FileTransferSuccessfulReply {
				t.Fatal(reply)
			}
			if local, err := os.ReadFile(filepath.Join(dir, "file")); err != nil || string(local) != tc.local {
				t.Fatalf("stored %d bytes, expected %d, error %v", len(local), len(tc.local), err)
			}
			if reply, wire := fileTransfer(t, session, pi.MakeRetrCmd("file"), ""); reply != constants.FileTransferSuccessfulReply || string(wire) != tc.download {
				t.Fatalf("download %d bytes, expected %d, reply %v", len(wire), len(tc.download), reply)
			}
		})
	}
}

func TestRetrieveRecordsLocalLines(t *testing.T) {
	for _, tc := range []struct {
		name, local, wire string
		err               error
	}{
		{"unterminated final record", "one\nlast", "one\xff\x01last\xff\x03", nil},
		{"CRLF lines", "one\r\n\r\nlast\r\n", "one\xff\x01\xff\x01last\xff\x03", nil},
		{"split local escape", strings.Repeat("x", 32767) + "\\r\\n\\\\\n", strings.Repeat("x", 32767) + "\r\n\\\xff\x03", nil},
		{"split CRLF", strings.Repeat("x", 32767) + "\r\n\n", strings.Repeat("x", 32767) + "\xff\x01\xff\x03", nil},
		{"trailing escape", "one\\", "", constants.ErrDataServerIssue},
		{"invalid escape", "one\\q", "", constants.ErrDataServerIssue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			_, err := RunRetrieveHelper(t, TempFileHelper(t, []byte(tc.local)), pi.ASCII, pi.RECORD, &wire)
			if !errors.Is(err, tc.err) {
				t.Fatalf("error %v, expected %v", err, tc.err)
			}
			if tc.err == nil {
				CompareBytesHelper(t, wire.Bytes(), []byte(tc.wire), tc.name)
			}
		})
	}
}

func TestStoreRecordsSplitControls(t *testing.T) {
	wire := "first\r\nline\xff\x01\xff\x01last\xff\xff\xff\x03"
	path := filepath.Join(t.TempDir(), "file")
	_, err := RunStoreHelper(t, path, pi.ASCII, pi.RECORD, iotest.OneByteReader(strings.NewReader(wire)))
	if err != nil {
		t.Fatal(err)
	}
	local, err := os.ReadFile(path)
	if err != nil || string(local) != "first\\r\\nline\n\nlast\xff\n" {
		t.Fatalf("local %q, error %v", local, err)
	}
}

func TestStoreRecordsInvalidStream(t *testing.T) {
	for _, wire := range []string{"", "payload", "payload\xff", "\xff\xff", "one\xff\x01", "one\xff\x02", "\xff\x00", "\xff\x04"} {
		t.Run(wire, func(t *testing.T) {
			session := newFileAccessSession(t, t.TempDir(), true, true)
			session.Structure = pi.RECORD
			if reply, _ := fileTransfer(t, session, pi.MakeStorCmd("file"), wire); reply != constants.DataConnectionAbortedReply {
				t.Fatalf("malformed stream returned %v", reply)
			}
		})
	}
}

func TestRecordTransferPermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("unchanged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path    string
		allowed bool
	}{{"file", false}, {"../escape", true}} {
		session := newFileAccessSession(t, dir, tc.allowed, tc.allowed)
		session.Structure = pi.RECORD
		for _, cmd := range []pi.FTPCommand{pi.MakeRetrCmd(tc.path), pi.MakeStorCmd(tc.path)} {
			if reply, _ := fileTransfer(t, session, cmd, "replacement\xff\x03"); reply != constants.FileUnavailableReply {
				t.Fatalf("%s: %v", cmd.String(), reply)
			}
		}
	}
	if local, err := os.ReadFile(filepath.Join(dir, "file")); err != nil || string(local) != "unchanged\n" {
		t.Fatalf("denied upload modified file: %q, %v", local, err)
	}
}

func TestRecordTransferIOErrors(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "records")
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	peer.SetDeadline(time.Now().Add(3 * time.Second))
	// A completed frame must report a local write error as 451, not 426.
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(peer, "one\xff\x03")
		done <- err
	}()
	if err := common.StoreHelper(conn, file, pi.ASCII, pi.STREAM, pi.RECORD); !errors.Is(err, constants.ErrDataServerIssue) {
		t.Fatalf("closed destination: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	peer.Close()
	file, err = os.Open(TempFileHelper(t, []byte("one\n")))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := common.RetrieveHelper(conn, file, pi.ASCII, pi.STREAM, pi.RECORD); !errors.Is(err, constants.ErrDataConnectionClosed) {
		t.Fatalf("closed receiver: %v", err)
	}
}

// newPortSession returns a server session whose control connection
// is real TCP, because PortHandler needs to read the clients IP address
func newPortSession(t *testing.T) *controlSession {
	// report failures at the callers line rather than inside the helper
	t.Helper()

	// opens a temp listener and lets the system pick a free port.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// only needed to make this connection so we close it on return.
	defer listener.Close()

	// connect to the listener and this is playing the part of the FTP client
	client, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	// close client after test finishes
	t.Cleanup(func() {
		client.Close()
	})

	// accepts that connection and this is the servers end.
	connection, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}

	// builds a session with default non logged in settings.
	session := makeDefaultControlSession(connection)

	// after the test it will close the control connection and any passive listener that PASV opened
	t.Cleanup(func() {
		connection.Close()
		if session.dataConnListener != nil {
			session.dataConnListener.Close()
		}
	})
	// returns the pointer so the test works with this.
	return &session
}

// sendPort gives PortHandler an IP and port as if the client had sent the
// PORT command and it returns the reply from the server.
func sendPort(t *testing.T, session *controlSession, ip string, port uint16) pi.FTPReply {
	// report failures at the callers line rather than inside the helper
	t.Helper()

	// converting the ip string to an address and call handler directly.
	reply, err := session.PortHandler(&pi.PortArgs{Ip: netip.MustParseAddr(ip), Port: port})

	// err means that the handler itself failed and a rejected address is not an error.
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// TestPortValidation verifies that the PORT command is accepted and returns a 200 reply.
func TestPortValidation(t *testing.T) {
	// each case is one PORT request and whether the server is going to accept it or not.
	testCases := []struct {
		name     string
		ip       string
		port     uint16
		accepted bool
	}{
		// Same IP as the test client, with allowed port.
		{"valid IPv4", "127.0.0.1", 50000, true},
		// ports below 1024 are not allowed.
		{"privilaged port", "127.0.0.1", 1023, false},
		// not the client ip, so sever must not connect to it.
		{"different host", "127.0.0.2", 50000, false},
	}

	for _, tc := range testCases {
		// run each case as its own subtest.
		t.Run(tc.name, func(t *testing.T) {
			// fresh session so cases are not affected by eachother.
			session := newPortSession(t)
			reply := sendPort(t, session, tc.ip, tc.port)

			// the expected is 200 (OK), or 501 (invalid) if rejected.
			want := constants.CommandOkReply
			if !tc.accepted {
				want = constants.InvalidArgumentsReply
			}
			if reply != want {
				t.Fatalf("replied with %v, wanted %v", reply, want)
			}
		})
	}

	// // Sets up a session with a real TCP control connection.
	// session := newPortSession(t)

	// // the test client is connected at 127.0.0.1 so this ip and port should be accepted by the server.
	// reply := sendPort(t, session, "127.0.0.1", 50000)

	// // CommandOkReply is the expected reply code for a successful PORT command.
	// if reply != constants.CommandOkReply {
	// 	t.Fatalf("expected 200 reply, found %v", reply)
	// }
}
