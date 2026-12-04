package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
	"wsu455ftp/ftp/common"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
	"wsu455ftp/ftp/server"
)

const DUMMY_IP string = "127.0.0.1"
const DUMMPY_PORT string = "4567"

func newTestClient(t *testing.T) (*clientSession, net.Conn) {
	t.Helper()
	conn, peer := net.Pipe()
	t.Cleanup(func() {
		conn.Close()
		peer.Close()
	})
	conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	peer.SetDeadline(time.Now().Add(3 * time.Second))
	return &clientSession{openConn: conn, reader: *bufio.NewReader(conn)}, peer
}

func TestClientSettings(t *testing.T) {
	var testCases = []struct {
		caseName string
		command  string
		send     func(*clientSession) error
	}{
		{"TYPE ASCII", "TYPE A N\r\n", func(client *clientSession) error { return client.SetType(pi.ASCII, pi.NONPRINT, 0) }},
		{"TYPE Image", "TYPE I\r\n", func(client *clientSession) error { return client.SetType(pi.IMAGE, pi.NONE, 0) }},
		{"TYPE Telnet", "TYPE A T\r\n", func(client *clientSession) error { return client.SetType(pi.ASCII, pi.TELNET, 0) }},
		{"TYPE EBCDIC", "TYPE E N\r\n", func(client *clientSession) error { return client.SetType(pi.EBCDIC, pi.NONPRINT, 0) }},
		{"TYPE Local", "TYPE L 8\r\n", func(client *clientSession) error { return client.SetType(pi.LOCAL, pi.NONE, 8) }},
		{"MODE Stream", "MODE S\r\n", func(client *clientSession) error { return client.SetMode(pi.STREAM) }},
		{"MODE Block", "MODE B\r\n", func(client *clientSession) error { return client.SetMode(pi.BLOCK) }},
		{"MODE Compressed", "MODE C\r\n", func(client *clientSession) error { return client.SetMode(pi.COMPRESSED) }},
		{"STRU File", "STRU F\r\n", func(client *clientSession) error { return client.SetStru(pi.FILE) }},
		{"STRU Record", "STRU R\r\n", func(client *clientSession) error { return client.SetStru(pi.RECORD) }},
		{"STRU Page", "STRU P\r\n", func(client *clientSession) error { return client.SetStru(pi.PAGE) }},
	}
	var replies = []struct {
		caseName string
		reply    pi.FTPReply
		wantErr  bool
		rejected bool
	}{
		{"success", constants.CommandOkReply, false, false},
		{"different success message", pi.MakeFTPReply(200, "Setting accepted"), false, false},
		{"invalid arguments", pi.MakeFTPReply(501, "Syntax error in parameters or arguments"), true, true},
		{"unsupported parameter", pi.MakeFTPReply(504, "Command not implemented for that parameter"), true, true},
		{"unexpected reply", pi.MakeFTPReply(202, "Command not implemented, superfluous at this site"), true, false},
	}
	for _, tc := range testCases {
		for _, response := range replies {
			t.Run(tc.caseName+"/"+response.caseName, func(t *testing.T) {
				client, peer := newTestClient(t)
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer peer.Close()
					reader := bufio.NewReader(peer)
					for i, command := range []string{tc.command, "QUIT\r\n"} {
						actual, err := reader.ReadString('\n')
						if err != nil {
							t.Errorf("unable to read command: %v", err)
							return
						}
						if actual != command {
							t.Errorf("found command %q, expected %q", actual, command)
						}
						reply := response.reply
						if i == 1 {
							reply = constants.QuitConnectionReply
						}
						if err := common.SendReply(peer, reply); err != nil {
							t.Errorf("unable to send reply: %v", err)
							return
						}
					}
				}()
				oldType, oldMode, oldStructure := client.Type, client.Mode, client.Structure
				err := tc.send(client)
				if (err != nil) != response.wantErr {
					t.Errorf("found error %v, expected error: %v", err, response.wantErr)
				}
				if errors.Is(err, ErrCommandRejected) != response.rejected {
					t.Errorf("found error %v, expected command rejection: %v", err, response.rejected)
				}
				if response.wantErr && (client.Type != oldType || client.Mode != oldMode || client.Structure != oldStructure) {
					t.Error("failed setting command changed client state")
				}
				if response.wantErr && err != nil && !strings.Contains(err.Error(), response.reply.String()) {
					t.Errorf("error does not include server reply: %v", err)
				}
				if err := client.Quit(); err != nil {
					t.Errorf("unable to quit after setting command: %v", err)
				}
				<-done
			})
		}
	}
}

func TestClientSettingsIOErrors(t *testing.T) {
	var testCases = []struct {
		caseName string
		send     func(*clientSession) error
	}{
		{"TYPE", func(client *clientSession) error { return client.SetType(pi.IMAGE, pi.NONE, 0) }},
		{"MODE", func(client *clientSession) error { return client.SetMode(pi.STREAM) }},
		{"STRU", func(client *clientSession) error { return client.SetStru(pi.FILE) }},
	}
	for _, tc := range testCases {
		for _, failure := range []string{"write error", "read error", "malformed reply"} {
			t.Run(tc.caseName+"/"+failure, func(t *testing.T) {
				client, peer := newTestClient(t)
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer peer.Close()
					if failure == "write error" {
						return
					}
					if _, err := bufio.NewReader(peer).ReadString('\n'); err != nil {
						t.Errorf("unable to read command: %v", err)
						return
					}
					if failure == "malformed reply" {
						if _, err := io.WriteString(peer, "invalid reply\r\n"); err != nil {
							t.Errorf("unable to send malformed reply: %v", err)
						}
					}
				}()
				if err := tc.send(client); err == nil || errors.Is(err, ErrCommandRejected) {
					t.Errorf("expected connection or reply error, found %v", err)
				}
				<-done
			})
		}
	}
}

func TestClientClose(t *testing.T) {
	for _, caseName := range []string{"idle", "waiting for reply"} {
		t.Run(caseName, func(t *testing.T) {
			client, peer := newTestClient(t)
			result := make(chan error, 1)
			if caseName == "waiting for reply" {
				go func() { result <- client.SetMode(pi.STREAM) }()
				if _, err := bufio.NewReader(peer).ReadString('\n'); err != nil {
					t.Fatal(err)
				}
			}
			if err := client.Close(); err != nil {
				t.Fatalf("unable to close client connection: %v", err)
			}
			if caseName == "waiting for reply" {
				select {
				case err := <-result:
					if err == nil || errors.Is(err, ErrCommandRejected) {
						t.Errorf("expected connection error after close, found %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("closing client did not unblock command")
				}
			}
			if b, err := bufio.NewReader(peer).ReadByte(); err != io.EOF {
				t.Fatalf("expected EOF without a QUIT command, found byte %q and error %v", b, err)
			}
		})
	}
}

func TestNewSessionContextErrors(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	deadlineCtx, deadlineCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer deadlineCancel()
	var testCases = []struct {
		caseName string
		ctx      context.Context
		wantErr  error
	}{
		{"canceled", canceledCtx, context.Canceled},
		{"deadline exceeded", deadlineCtx, context.DeadlineExceeded},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			_, err := NewSessionContext(tc.ctx, constants.DEFAULT_USER, constants.DEFAULT_PASS, "127.0.0.1", constants.DEFAULT_CONTROL_PORT)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error matching %v, found %v", tc.wantErr, err)
			}
		})
	}
}

func startServer(t *testing.T, serverIP string, serverPort string) {
	t.Chdir(t.TempDir())
	ctx := t.Context()
	runOutput := make(chan error, 1)
	go func() {
		runOutput <- server.Run(ctx, serverIP, serverPort)
	}()
	// Run this function when testing scope ends (its tied to t.Context lifetime)
	t.Cleanup(func() {
		select {
		case err := <-runOutput: // block on result of run function
			if err != nil {
				t.Errorf("server stopped with error: %v", err)
			}
		// start a timer channel, if it returns before
		case <-time.After(time.Second * 30):
			t.Error("server failed to stop after timeout")
		}
	})
	// loop until server is ready to accept connections before continuing
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		conn, err := net.DialTimeout("tcp", serverIP+":"+serverPort, 25*time.Millisecond)
		if err == nil { // once connection succeeds, break and go to real test
			conn.Close()
			break
		}
		select {
		case <-timeout.C:
			t.Fatalf("server failed to connect within timeout: %v", err)
		case <-ticker.C: // fall through to trigger retry every tick
		}
	}
}

func setupTest(t *testing.T) clientSession {
	// create a channel to store result of server run spawned in its own thread
	startServer(t, DUMMY_IP, DUMMPY_PORT)
	// create the client which completes login sequence
	client, err := NewSession(constants.DEFAULT_USER, constants.DEFAULT_PASS, DUMMY_IP, DUMMPY_PORT)
	if err != nil {
		t.Fatalf("error creating new control session: %v", err)
	}
	return client
}

func TestClientLogin(t *testing.T) {
	// create a channel to store result of server run spawned in its own thread
	startServer(t, DUMMY_IP, DUMMPY_PORT)
	// create the client which completes login sequence
	client, err := NewSession(constants.DEFAULT_USER, constants.DEFAULT_PASS, DUMMY_IP, DUMMPY_PORT)
	if err != nil {
		t.Fatalf("error creating new control session: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	if err := client.openConn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if client.Type != pi.ASCII || client.Mode != pi.STREAM || client.Structure != pi.FILE {
		t.Fatal("client defaults must be ASCII, Stream, File")
	}
	for _, tc := range []struct {
		name      string
		send      func() error
		rejected  bool
		fileType  pi.TypeCode
		structure pi.StructureCode
	}{
		{"Record", func() error { return client.SetStru(pi.RECORD) }, false, pi.ASCII, pi.RECORD},
		{"Image under Record", func() error { return client.SetType(pi.IMAGE, pi.NONE, 0) }, true, pi.ASCII, pi.RECORD},
		{"Block mode", func() error { return client.SetMode(pi.BLOCK) }, true, pi.ASCII, pi.RECORD},
		{"Page structure", func() error { return client.SetStru(pi.PAGE) }, true, pi.ASCII, pi.RECORD},
		{"File lowercase", func() error { return client.SetStru('f') }, false, pi.ASCII, pi.FILE},
		{"Image under File", func() error { return client.SetType(pi.IMAGE, pi.NONE, 0) }, false, pi.IMAGE, pi.FILE},
		{"Record under Image", func() error { return client.SetStru(pi.RECORD) }, true, pi.IMAGE, pi.FILE},
		{"ASCII", func() error { return client.SetType(pi.ASCII, pi.NONPRINT, 0) }, false, pi.ASCII, pi.FILE},
		{"Stream lowercase", func() error { return client.SetMode('s') }, false, pi.ASCII, pi.FILE},
		{"Record lowercase", func() error { return client.SetStru('r') }, false, pi.ASCII, pi.RECORD},
	} {
		err := tc.send()
		if (err != nil) != tc.rejected || errors.Is(err, ErrCommandRejected) != tc.rejected {
			t.Fatalf("%s: rejected=%v, error %v", tc.name, tc.rejected, err)
		}
		if client.Type != tc.fileType || client.Mode != pi.STREAM || client.Structure != tc.structure {
			t.Fatalf("%s: client state %c/%c/%c, expected %c/S/%c", tc.name, client.Type, client.Mode, client.Structure, tc.fileType, tc.structure)
		}
	}
	err = client.Quit()
	if err != nil {
		t.Fatalf("error quitting control session: %v", err)
	}
}

func TestClientStore(t *testing.T) {
	startServer(t, DUMMY_IP, DUMMPY_PORT)
	client, err := NewSession(constants.DEFAULT_USER, constants.DEFAULT_PASS, DUMMY_IP, DUMMPY_PORT)
	if err != nil {
		t.Fatalf("error creating new control session: %v", err)
	}

	var testCases = []struct {
		fileName string
		caseName string
	}{
		{"file1.txt", "simple file"},
	}

	for _, tc := range testCases {
		// NOTE: '*' is replaced by a unique hash by temp file creator
		temp, err := os.CreateTemp("", fmt.Sprintf("*-%s", tc.fileName))
		if err != nil {
			t.Fatalf("Unable to create tempfile: %v", err)
		}
		defer os.Remove(temp.Name())

		err = client.Store(tc.fileName)
		if err != nil {
			t.Fatalf("%s case: store failed: %v", tc.caseName, err)
		}
	}
	err = client.Quit()
	if err != nil {
		t.Fatalf("error quitting control session: %v", err)
	}
	// time.Sleep(20 * time.Second) // sleep to let TCP port be free'd (its not instant)
}

func TestClientRetrieve(t *testing.T) {
	startServer(t, DUMMY_IP, DUMMPY_PORT)
	client, err := NewSession(
		constants.DEFAULT_USER,
		constants.DEFAULT_PASS,
		DUMMY_IP,
		DUMMPY_PORT,
	)
	if err != nil {
		t.Fatalf("error creating new control session: %v", err)
	}

	var testCases = []struct {
		fileName string
		caseName string
	}{
		{"file1.txt", "simple file"},
	}

	for _, tc := range testCases {
		// NOTE: '*' is replaced by a unique hash by temp file creator
		temp, err := os.CreateTemp("", fmt.Sprintf("*-%s", tc.fileName))
		if err != nil {
			t.Fatalf("Unable to create tempfile: %v", err)
		}
		defer os.Remove(temp.Name())
		err = client.Store(temp.Name())
		if err != nil {
			t.Fatalf("%s case: setup store failed: %v", tc.caseName, err)
		}
		err = client.Retrieve(temp.Name())
		if err != nil {
			t.Fatalf("%s case: Retrieve failed: %v", tc.caseName, err)
		}
	}
	err = client.Quit()
	if err != nil {
		t.Fatalf("error quitting control session: %v", err)
	}
}
