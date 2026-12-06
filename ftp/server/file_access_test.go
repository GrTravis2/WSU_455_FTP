package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
	"wsu455ftp/ftp/common"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
)

func newFileAccessSession(t *testing.T, dir string, upload, download bool) *controlSession {
	t.Helper()
	session := makeDefaultControlSession(nil)
	session.MockDB[constants.DEFAULT_USER] = userAccount{constants.DEFAULT_PASS, dir, upload, download}
	reply, err := session.PassHandler(constants.DEFAULT_USER, &pi.PassArgs{Password: constants.DEFAULT_PASS})
	if err != nil || reply != constants.UserLoggedInReply {
		t.Fatalf("login: %v, %v", reply, err)
	}
	t.Cleanup(session.closeFileAccess)
	return &session
}

// Exercise the command router, passive data controller, and transfer helpers together.
func fileTransfer(t *testing.T, session *controlSession, cmd pi.FTPCommand, payload string) (pi.FTPReply, []byte) {
	t.Helper()
	control, peer := net.Pipe()
	defer control.Close()
	defer peer.Close()
	peer.SetDeadline(time.Now().Add(3 * time.Second))
	session.controlConn = control
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	defer func() { session.dataConnListener = nil }()
	session.dataConnListener = listener
	data, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	data.SetDeadline(time.Now().Add(3 * time.Second))
	done := make(chan error, 1)
	go func() {
		reply, err := session.RouteHandler(&cmd)
		if err == nil {
			err = common.SendReply(control, reply)
		}
		done <- err
		control.Close()
	}()
	reader := bufio.NewReader(peer)
	reply, err := common.WaitForReply(peer, reader)
	if err != nil {
		t.Fatal(err)
	}
	var received []byte
	if reply.Code == 150 {
		if cmd.Token == pi.STOR {
			_, err = io.WriteString(data, payload)
		} else {
			received, err = io.ReadAll(data)
		}
		data.Close()
		if err != nil {
			t.Fatal(err)
		}
		reply, err = common.WaitForReply(peer, reader)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); !errors.Is(err, net.ErrClosed) || session.dataConnListener != nil {
		t.Fatalf("transfer did not close and clear PASV listener: %v", err)
	}
	return reply, received
}

func TestFileAccess(t *testing.T) {
	dir := t.TempDir()
	session := newFileAccessSession(t, dir, true, true)
	for _, tc := range []struct {
		name        string
		fileType    pi.TypeCode
		local, wire string
	}{
		{"ASCII", pi.ASCII, "first\nsecond\rtail\r", "first\r\nsecond\r\x00tail\r\x00"},
		{"IMAGE", pi.IMAGE, string(MakePayload(300)), string(MakePayload(300))},
		{"short overwrite", pi.ASCII, "short", "short"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session.Type = tc.fileType
			if reply, _ := fileTransfer(t, session, pi.MakeStorCmd("file"), tc.wire); reply.Code != 226 {
				t.Fatal(reply)
			}
			if contents, err := os.ReadFile(filepath.Join(dir, "file")); err != nil || string(contents) != tc.local {
				t.Fatalf("stored %q, error %v", contents, err)
			}
			if reply, contents := fileTransfer(t, session, pi.MakeRetrCmd("file"), ""); reply.Code != 226 || string(contents) != tc.wire {
				t.Fatalf("download %q, reply %v", contents, reply)
			}
		})
	}
	for _, cmd := range []pi.FTPCommand{pi.MakeRetrCmd("file"), pi.MakeStorCmd("file")} {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listener.Close()
		session.dataConnListener = listener
		reply, err := session.RouteHandler(&cmd)
		if err != nil || reply != constants.DataConnectionFailToOpenReply || session.dataConnListener != nil {
			t.Fatalf("closed PASV listener: %v, %v", reply, err)
		}
		if reply, _ := fileTransfer(t, session, cmd, "recovered"); reply != constants.FileTransferSuccessfulReply {
			t.Fatal(reply)
		}
	}
}

func TestFileAccessPermissions(t *testing.T) {
	for _, tc := range []struct {
		name             string
		upload, download bool
	}{
		{"read and write", true, true}, {"read only", false, true},
		{"write only", true, false}, {"no permissions", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "existing"), []byte("unchanged"), 0o600); err != nil {
				t.Fatal(err)
			}
			session := newFileAccessSession(t, dir, tc.upload, tc.download)
			for _, op := range []struct {
				cmd     pi.FTPCommand
				allowed bool
			}{
				{pi.MakeRetrCmd("existing"), tc.download},
				{pi.MakeStorCmd("new"), tc.upload},
				{pi.MakeStorCmd("existing"), tc.upload},
			} {
				want := uint32(550)
				if op.allowed {
					want = 226
				}
				if reply, _ := fileTransfer(t, session, op.cmd, "short"); reply.Code != want {
					t.Fatalf("%v: %v", op.cmd, reply)
				}
			}
			want := "unchanged"
			if tc.upload {
				want = "short"
			}
			if contents, err := os.ReadFile(filepath.Join(dir, "existing")); err != nil || string(contents) != want {
				t.Fatalf("existing file: %q, %v", contents, err)
			}
			_, err := os.Stat(filepath.Join(dir, "new"))
			if tc.upload && err != nil || !tc.upload && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("new file: %v", err)
			}
		})
	}
}

func TestFileAccessPaths(t *testing.T) {
	base := t.TempDir()
	dir, other := filepath.Join(base, "alice"), filepath.Join(base, "bob")
	for _, path := range []string{filepath.Join(dir, "nested"), other} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(dir, "file"), filepath.Join(other, "file")} {
		if err := os.WriteFile(path, []byte("private"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "file"), []byte("bob private"), 0o600); err != nil {
		t.Fatal(err)
	}
	session := newFileAccessSession(t, dir, true, true)
	type pathCase struct {
		name, path, target string
		allowed            bool
	}
	cases := []pathCase{
		{"normal", "file", "", true},
		{"empty", "", "", false},
		{"invalid NUL", "bad\x00name", "", false},
		{"missing parent", "missing/file", "", false},
		{"directory", ".", "", false},
		{"parent inside root", "nested/../file", "", true},
		{"other user", "../bob/file", "", false},
		{"new outside file", "../bob/new", "", false},
		{"absolute", filepath.Join(other, "file"), "", false},
		{"absolute new", filepath.Join(other, "new"), "", false},
		{"absolute inside", filepath.Join(dir, "file"), "", false},
		{"relative symlink", "link", "../bob/file", false},
		{"absolute symlink", "link", filepath.Join(other, "file"), false},
		{"directory symlink", "link/new", "../bob", false},
		{"internal symlink", "link", "file", true},
		{"absolute internal symlink", "link", filepath.Join(dir, "file"), false},
	}
	if runtime.GOOS == "windows" {
		for _, path := range []string{`..\bob\file`, `..\bob\new`, `\Windows\win.ini`, `C:escape`, `\\localhost\share\file`, `NUL`, `bad?name`} {
			cases = append(cases, pathCase{path, path, "", false})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(dir, "link")
			if tc.target != "" {
				if err := os.Symlink(tc.target, link); err != nil {
					if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
						t.Skipf("symlink privilege unavailable: %v", err)
					}
					t.Fatal(err)
				}
				defer os.Remove(link)
			}
			for _, cmd := range []pi.FTPCommand{pi.MakeRetrCmd(tc.path), pi.MakeStorCmd(tc.path)} {
				want := uint32(550)
				if tc.allowed {
					want = 226
				}
				if reply, _ := fileTransfer(t, session, cmd, "private"); reply.Code != want {
					t.Fatalf("%v: %v", cmd, reply)
				}
			}
		})
	}
	if data, err := os.ReadFile(filepath.Join(other, "file")); err != nil || string(data) != "bob private" {
		t.Fatalf("outside file changed: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(other, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("outside file created: %v", err)
	}
	for _, tc := range []struct{ root, contents string }{{dir, "private"}, {other, "bob private"}} {
		user := newFileAccessSession(t, tc.root, true, true)
		if reply, contents := fileTransfer(t, user, pi.MakeRetrCmd("file"), ""); reply.Code != 226 || string(contents) != tc.contents {
			t.Fatalf("user root %s: %q, %v", tc.root, contents, reply)
		}
	}
}

func TestFileOpenErrorReplies(t *testing.T) {
	type errorCase struct {
		name string
		err  error
		code uint32
	}
	cases := []errorCase{
		{"missing", fs.ErrNotExist, 550}, {"permission", fs.ErrPermission, 550},
		{"invalid", fs.ErrInvalid, 550}, {"invalid argument", syscall.EINVAL, 550},
		{"not a directory", syscall.ENOTDIR, 550}, {"directory", syscall.EISDIR, 550},
		{"long name", syscall.ENAMETOOLONG, 550}, {"symlink loop", syscall.ELOOP, 550},
		{"root escape", errors.New("path escapes from parent"), 550}, {"empty path", errors.New("empty path"), 550},
		{"descriptor limit", syscall.EMFILE, 451}, {"system descriptor limit", syscall.ENFILE, 451},
		{"memory", syscall.ENOMEM, 451}, {"disk full", syscall.ENOSPC, 451},
		{"I/O", syscall.EIO, 451}, {"closed root", fs.ErrClosed, 451},
		{"unknown failure", errors.New("internal failure"), 451},
	}
	if runtime.GOOS == "windows" {
		for _, errno := range []syscall.Errno{123, 206, 267} {
			cases = append(cases, errorCase{errno.Error(), errno, 550})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A user-controlled filename must not make an internal error look like a root escape.
			err := &fs.PathError{Op: "openat", Path: "path escapes from parent", Err: tc.err}
			if reply, err := mapFileOpsErrorToFTPReply(err); err != nil || reply.Code != tc.code {
				t.Fatalf("reply %v, error %v", reply, err)
			}
		})
	}
	session := newFileAccessSession(t, t.TempDir(), true, true)
	session.root.Close()
	for _, cmd := range []pi.FTPCommand{pi.MakeRetrCmd("file"), pi.MakeStorCmd("file")} {
		if reply, _ := fileTransfer(t, session, cmd, ""); reply.Code != 451 {
			t.Fatalf("closed root: %v", reply)
		}
	}
}

func TestFileAccessTransferSettings(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "existing"), []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	session := newFileAccessSession(t, dir, true, true)
	for _, tc := range []struct {
		fileType  pi.TypeCode
		mode      pi.ModeCode
		structure pi.StructureCode
	}{{pi.LOCAL, pi.STREAM, pi.FILE}, {pi.ASCII, pi.BLOCK, pi.FILE}, {pi.IMAGE, pi.STREAM, pi.RECORD}} {
		session.Type, session.Mode, session.Structure = tc.fileType, tc.mode, tc.structure
		for _, path := range []string{"existing", "new"} {
			if reply, _ := fileTransfer(t, session, pi.MakeStorCmd(path), "overwrite"); reply.Code != 504 {
				t.Fatal(reply)
			}
		}
	}
	if contents, err := os.ReadFile(filepath.Join(dir, "existing")); err != nil || string(contents) != "unchanged" {
		t.Fatalf("unsupported settings truncated file: %q, %v", contents, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unsupported settings created file: %v", err)
	}
}

func TestFileAccessSessions(t *testing.T) {
	login := "USER user\r\nPASS password\r\n"
	for _, tc := range []struct {
		name, commands, root string
		replies              []pi.FTPReply
		failAt               int
	}{
		{"quit", login + "QUIT\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.UserLoggedInReply, constants.QuitConnectionReply}, 0},
		{"NOOP before USER", "NOOP\r\n" + login + "QUIT\r\n", "", []pi.FTPReply{constants.CommandOkReply, constants.UsernameOkReply, constants.UserLoggedInReply, constants.QuitConnectionReply}, 0},
		{"NOOP before PASS", "USER user\r\nNOOP\r\nPASS password\r\nQUIT\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.CommandOkReply, constants.UserLoggedInReply, constants.QuitConnectionReply}, 0},
		{"QUIT before USER", "QUIT\r\n", "", []pi.FTPReply{constants.QuitConnectionReply}, 0},
		{"QUIT before PASS", "USER user\r\nQUIT\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.QuitConnectionReply}, 0},
		{"reauthenticate", login + login + "QUIT\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.UserLoggedInReply, constants.UsernameOkReply, constants.UserLoggedInReply, constants.QuitConnectionReply}, 0},
		{"failed reauthentication", login + "USER user\r\nPASS wrong\r\nRETR file\r\nSTOR file\r\nQUIT\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.UserLoggedInReply, constants.UsernameOkReply, constants.NotLoggedInReply, constants.NotLoggedInReply, constants.NotLoggedInReply, constants.QuitConnectionReply}, 0},
		{"disconnect", login, "", []pi.FTPReply{constants.UsernameOkReply, constants.UserLoggedInReply}, 0},
		{"permissions denied", login + "RETR file\r\nSTOR file\r\nNOOP\r\nQUIT\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.UserLoggedInReply, constants.FileUnavailableReply, constants.FileUnavailableReply, constants.CommandOkReply, constants.QuitConnectionReply}, 0},
		{"unknown user", "USER unknown\r\n", "", []pi.FTPReply{constants.NotLoggedInReply}, 0},
		{"bad password", "USER user\r\nPASS wrong\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.NotLoggedInReply}, 0},
		{"missing root", login, "missing", []pi.FTPReply{constants.UsernameOkReply, constants.NotLoggedInReply}, 0},
		{"empty root", login, "empty", []pi.FTPReply{constants.UsernameOkReply, constants.NotLoggedInReply}, 0},
		{"username reply failure", "USER user\r\n", "", []pi.FTPReply{constants.NotLoggedInReply}, 2},
		{"login reply failure", login, "", []pi.FTPReply{constants.UsernameOkReply}, 3},
		{"USER revokes access", login + "USER user\r\nRETR file\r\nSTOR file\r\nQUIT\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.UserLoggedInReply, constants.UsernameOkReply, constants.NotLoggedInReply, constants.NotLoggedInReply, constants.QuitConnectionReply}, 0},
		{"PASS revokes access", login + "PASS wrong\r\nRETR file\r\nSTOR file\r\nQUIT\r\n", "", []pi.FTPReply{constants.UsernameOkReply, constants.UserLoggedInReply, pi.MakeFTPReply(530, "Login failed. PASS command must follow a USER command"), constants.NotLoggedInReply, constants.NotLoggedInReply, constants.QuitConnectionReply}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			switch tc.root {
			case "missing":
				dir = filepath.Join(dir, "missing")
			case "empty":
				dir = ""
			}
			session := makeDefaultControlSession(nil)
			allowed := tc.name != "permissions denied"
			session.MockDB[constants.DEFAULT_USER] = userAccount{constants.DEFAULT_PASS, dir, allowed, allowed}
			conn, client := net.Pipe()
			t.Cleanup(func() { client.Close() })
			client.SetDeadline(time.Now().Add(3 * time.Second))
			session.controlConn = &failingWriteConn{Conn: conn, failAt: tc.failAt}
			wait := startControlSession(t, session)
			reader := bufio.NewReader(client)
			readControlReply(t, reader, constants.ServiceReadyReply.String(), tc.name)
			if _, err := io.WriteString(client, tc.commands); err != nil {
				t.Fatal(err)
			}
			for _, reply := range tc.replies {
				readControlReply(t, reader, reply.String(), tc.name)
			}
			if tc.name == "disconnect" {
				client.Close()
			}
			wait()
		})
	}
	session := newFileAccessSession(t, t.TempDir(), true, true)
	root := session.root
	if reply, err := session.PassHandler("unknown", &pi.PassArgs{}); err != nil || reply != constants.NotLoggedInReply {
		t.Fatalf("unknown user with empty password: %v, %v", reply, err)
	}
	if file, err := root.Open("."); !errors.Is(err, fs.ErrClosed) {
		if file != nil {
			file.Close()
		}
		t.Fatalf("previous root was not closed: %v", err)
	}
}

func TestReauthentication(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("other user"), 0o600); err != nil {
		t.Fatal(err)
	}
	session := newFileAccessSession(t, t.TempDir(), true, true)
	session.MockDB["other"] = userAccount{"secret", dir, false, true}
	root := session.root
	cmd := pi.MakeUserCmd("other")
	if reply, err := session.RouteHandler(&cmd); err != nil || reply != constants.UsernameOkReply || session.root != nil || session.account != nil {
		t.Fatalf("USER did not revoke access: %v, %v", reply, err)
	}
	if file, err := root.Open("."); !errors.Is(err, fs.ErrClosed) {
		if file != nil {
			file.Close()
		}
		t.Fatalf("previous root was not closed: %v", err)
	}
	cmd = pi.MakePassCmd("secret")
	if reply, err := session.RouteHandler(&cmd); err != nil || reply != constants.UserLoggedInReply {
		t.Fatalf("reauthentication: %v, %v", reply, err)
	}
	if reply, _ := fileTransfer(t, session, pi.MakeStorCmd("file"), "overwrite"); reply != constants.FileUnavailableReply {
		t.Fatal(reply)
	}
	if reply, contents := fileTransfer(t, session, pi.MakeRetrCmd("file"), ""); reply != constants.FileTransferSuccessfulReply || string(contents) != "other user" {
		t.Fatalf("other user's root or permissions: %q, %v", contents, reply)
	}
	cmd = pi.MakeUserCmd(constants.DEFAULT_USER)
	if reply, err := session.RouteHandler(&cmd); err != nil || reply != constants.UsernameOkReply {
		t.Fatalf("USER: %v, %v", reply, err)
	}
	cmd = pi.MakePassCmd("wrong")
	if reply, err := session.RouteHandler(&cmd); err != nil || reply != constants.NotLoggedInReply || session.root != nil || session.account != nil {
		t.Fatalf("failed reauthentication retained access: %v, %v", reply, err)
	}
}

func TestDefaultFileRoot(t *testing.T) {
	for _, name := range []string{"created", "blocked"} {
		t.Run(name, func(t *testing.T) {
			blocked := name == "blocked"
			t.Chdir(t.TempDir())
			if blocked {
				if err := os.WriteFile(constants.DEFAULT_ROOT_DIR, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := Run(ctx, "127.0.0.1", "0"); (err != nil) != blocked {
				t.Fatalf("initialize root: %v", err)
			}
			session := makeDefaultControlSession(nil)
			defer session.closeFileAccess()
			reply, err := session.PassHandler(constants.DEFAULT_USER, &pi.PassArgs{Password: constants.DEFAULT_PASS})
			want := constants.UserLoggedInReply
			if blocked {
				want = constants.NotLoggedInReply
			}
			if err != nil || reply != want {
				t.Fatalf("default login: %v, %v", reply, err)
			}
		})
	}
}
