//go:build integration

package server

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"wsu455ftp/ftp/client"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
)

func interoperabilityTransfers(t *testing.T, dir string, store, retrieve func(string) error) {
	t.Helper()
	t.Chdir(t.TempDir())
	payload := MakePayload(1 << 20)
	for _, tc := range []struct {
		name           string
		send           func(string) error
		source, target string
	}{
		{"STOR", store, "upload", filepath.Join(dir, "upload")},
		{"RETR", retrieve, filepath.Join(dir, "download"), "download"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(tc.source, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.name == "RETR" {
				if err := os.WriteFile(tc.target, []byte("old contents"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := time.Now()
			err := tc.send(filepath.Base(tc.source))
			elapsed := time.Since(before)
			if err != nil {
				t.Fatalf("%s after %s: %v", tc.name, elapsed, err)
			}
			contents, err := os.ReadFile(tc.target)
			if err != nil {
				t.Fatal(err)
			}
			CompareBytesHelper(t, contents, payload, tc.name)
			t.Logf("%s bytes=%d client_elapsed_ms=%.3f MiB/s=%.2f", tc.name, len(contents), float64(elapsed)/float64(time.Millisecond), float64(len(contents))/(1<<20)/elapsed.Seconds())
		})
	}
}

func interoperabilityGoClient(t *testing.T, addr, dir string) {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	send := func(path string, upload bool) error {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		session, err := client.NewSessionContext(ctx, constants.DEFAULT_USER, constants.DEFAULT_PASS, host, port)
		if err != nil {
			return err
		}
		defer session.Close()
		if err := session.SetType(pi.IMAGE, pi.NONE, 0); err != nil {
			return err
		}
		if upload {
			err = session.Store(path)
		} else {
			err = session.Retrieve(path)
		}
		if err != nil {
			return err
		}
		return session.Quit()
	}
	interoperabilityTransfers(t, dir,
		func(path string) error { return send(path, true) },
		func(path string) error { return send(path, false) },
	)
}

func TestInteroperabilityLoopbackCurlClient(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal("curl with FTP support is required")
	}
	dir := t.TempDir()
	addr := startTCPServer(t, dir).Addr().String()
	send := func(args ...string) error {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		args = append([]string{"--disable", "--silent", "--show-error", "--noproxy", "*", "--user", constants.DEFAULT_USER + ":" + constants.DEFAULT_PASS}, args...)
		output, err := exec.CommandContext(ctx, curl, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, output)
		}
		return nil
	}
	interoperabilityTransfers(t, dir,
		func(path string) error { return send("--upload-file", path, "ftp://"+addr+"/"+path) },
		func(path string) error { return send("--output", path, "ftp://"+addr+"/"+path) },
	)
}

func TestInteroperabilityLoopbackExternalServer(t *testing.T) {
	python, err := exec.LookPath("python")
	if err != nil {
		python, err = exec.LookPath("python3")
	}
	if err != nil {
		t.Fatal("Python with pyftpdlib is required")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-u", "-c", `
import sys
from pyftpdlib.authorizers import DummyAuthorizer
from pyftpdlib.handlers import FTPHandler
from pyftpdlib.servers import FTPServer
authorizer = DummyAuthorizer()
authorizer.add_user(sys.argv[2], sys.argv[3], sys.argv[1], perm="elrw")
FTPHandler.authorizer = authorizer
server = FTPServer(("127.0.0.1", 0), FTPHandler)
print(server.socket.getsockname()[1], flush=True)
server.serve_forever()
`, dir, constants.DEFAULT_USER, constants.DEFAULT_PASS)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); cmd.Wait() })
	port, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("pyftpdlib startup failed (install with python -m pip install pyftpdlib): %v", err)
	}
	interoperabilityGoClient(t, net.JoinHostPort("127.0.0.1", strings.TrimSpace(port)), dir)
}

func TestInteroperabilityLoopbackGoClientServer(t *testing.T) {
	dir := t.TempDir()
	interoperabilityGoClient(t, startTCPServer(t, dir).Addr().String(), dir)
}
