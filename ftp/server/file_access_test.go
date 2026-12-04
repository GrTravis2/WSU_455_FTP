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

func TestFileAccess(t *testing.T) {
	session := newFileAccessSession(t, t.TempDir(), true, true)
	for _, contents := range []string{"original contents", "short"} {
		file, err := session.openFile("file", true)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := io.WriteString(file, contents)
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatalf("upload: %v, %v", writeErr, closeErr)
		}
		file, err = session.openFile("file", false)
		if err != nil {
			t.Fatal(err)
		}
		data, readErr := io.ReadAll(file)
		closeErr = file.Close()
		if readErr != nil || closeErr != nil || string(data) != contents {
			t.Fatalf("download: %q, %v, %v", data, readErr, closeErr)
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
				upload  bool
				allowed bool
			}{
				{pi.MakeRetrCmd("existing"), false, tc.download},
				{pi.MakeStorCmd("existing"), true, tc.upload},
			} {
				want := uint32(502)
				if !op.allowed {
					want = constants.FileUnavailableReply.Code
				}
				if reply, err := session.RouteHandler(&op.cmd); err != nil || reply.Code != want {
					t.Fatalf("%v: %v, %v", op.cmd.Token, reply, err)
				}
				if op.allowed {
					path := "existing"
					if op.upload {
						path = "new"
					}
					file, err := session.openFile(path, op.upload)
					if err != nil {
						t.Fatalf("permitted %v: %v", op.cmd.Token, err)
					}
					if err := file.Close(); err != nil {
						t.Fatal(err)
					}
					continue
				}
				for _, path := range []string{"existing", "new"} {
					file, err := session.openFile(path, op.upload)
					if file != nil {
						file.Close()
					}
					if file != nil || !errors.Is(err, fs.ErrPermission) {
						t.Fatalf("denied %v opened %q: %v", op.cmd.Token, path, err)
					}
				}
			}
			if data, err := os.ReadFile(filepath.Join(dir, "existing")); err != nil || string(data) != "unchanged" {
				t.Fatalf("existing file changed: %q, %v", data, err)
			}
			_, err := os.Stat(filepath.Join(dir, "new"))
			if tc.upload && err != nil || !tc.upload && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("upload permission=%v, new file: %v", tc.upload, err)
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
	session := newFileAccessSession(t, dir, true, true)
	type pathCase struct {
		name, path, target string
		allowed            bool
	}
	cases := []pathCase{
		{"normal", "file", "", true},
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
		for _, path := range []string{`..\bob\file`, `..\bob\new`, `\Windows\win.ini`, `C:escape`, `\\localhost\share\file`, `NUL`} {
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
			for _, upload := range []bool{false, true} {
				file, err := session.openFile(tc.path, upload)
				if file != nil {
					file.Close()
				}
				if (err == nil) != tc.allowed || (file != nil) != tc.allowed {
					t.Fatalf("upload=%v, allowed=%v: %v", upload, tc.allowed, err)
				}
			}
		})
	}
	if data, err := os.ReadFile(filepath.Join(other, "file")); err != nil || string(data) != "private" {
		t.Fatalf("outside file changed: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(other, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("outside file created: %v", err)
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
		{"disconnect", login, "", []pi.FTPReply{constants.UsernameOkReply, constants.UserLoggedInReply}, 0},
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
			session.MockDB[constants.DEFAULT_USER] = userAccount{constants.DEFAULT_PASS, dir, true, true}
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
