package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
	"wsu455ftp/ftp/common"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
	nvtascii "wsu455ftp/telnet/nvt-ascii"
)

func TestArguments(t *testing.T) {
	var testCases = []struct {
		caseName string
		args     []string
		wantErr  bool
	}{
		{"missing operation", nil, true},
		{"unknown operation", []string{"other"}, true},
		{"help", []string{"--help"}, false},
		{"short help", []string{"-h"}, false},
		{"help command", []string{"help"}, false},
		{"server help", []string{"server", "--help"}, false},
		{"client help", []string{"client", "-h"}, false},
		{"missing host", []string{"server", "--host"}, true},
		{"empty host", []string{"server", "--host="}, true},
		{"invalid host", []string{"server", "--host", "999.0.0.1"}, true},
		{"IPv6", []string{"client", "--host", "::1"}, true},
		{"zero port", []string{"server", "--port", "0"}, true},
		{"negative port", []string{"client", "--port", "-1"}, true},
		{"large port", []string{"server", "--port", "65536"}, true},
		{"non-numeric port", []string{"client", "--port", "ftp"}, true},
		{"empty port", []string{"client", "--port="}, true},
		{"unknown flag", []string{"server", "--unknown"}, true},
		{"positional argument", []string{"client", "extra"}, true},
		{"empty user", []string{"client", "--user="}, true},
		{"invalid user", []string{"client", "--user", "user\r\nQUIT"}, true},
		{"password flag", []string{"client", "--password", "secret"}, true},
		{"server user flag", []string{"server", "--user", "user"}, true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			var output bytes.Buffer
			err := run(t.Context(), tc.args, strings.NewReader(""), &output)
			if (err != nil) != tc.wantErr {
				t.Fatalf("found error %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && !strings.Contains(output.String(), "Usage:") {
				t.Fatal("help did not include usage")
			}
		})
	}
}

func TestUnknownOperation(t *testing.T) {
	var output bytes.Buffer
	err := run(t.Context(), []string{"other"}, strings.NewReader(""), &output)
	if err == nil || !strings.HasSuffix(err.Error(), usage) || strings.Count(err.Error(), "unknown operation") != 1 {
		t.Fatalf("expected one unknown operation error with usage, found %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("unknown operation error appeared on stdout: %q", output.String())
	}
}

func TestFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"client", "--unknown"}, "flag provided but not defined: -unknown"},
		{[]string{"server", "--host"}, "flag needs an argument: -host"},
	} {
		t.Run(tc.args[1], func(t *testing.T) {
			var output bytes.Buffer
			err := run(t.Context(), tc.args, strings.NewReader(""), &output)
			if err == nil || strings.Count(err.Error(), tc.want) != 1 ||
				!strings.Contains(err.Error(), "Usage: ftp "+tc.args[0]+" [options]") {
				t.Fatalf("expected one flag error with usage, found %v", err)
			}
			if output.Len() != 0 {
				t.Fatalf("flag error appeared on stdout: %q", output.String())
			}
		})
	}
}

// Start one scripted peer on an available port.
func startCLIPeer(t *testing.T, handle func(net.Conn)) []string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				t.Errorf("accept: %v", err)
			}
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		handle(conn)
	}()
	t.Cleanup(func() {
		listener.Close()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("scripted peer did not stop")
		}
	})
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return []string{"client", "--host", host, "--port", port}
}

func exchangeCLICommand(t *testing.T, conn net.Conn, reader *bufio.Reader, command string, reply pi.FTPReply) bool {
	t.Helper()
	actual, err := reader.ReadString('\n')
	if err != nil || actual != command+nvtascii.CRLF {
		t.Errorf("expected %q, found %q, error %v", command, actual, err)
		return false
	}
	if err := common.SendReply(conn, reply); err != nil {
		t.Errorf("sending reply: %v", err)
		return false
	}
	return true
}

func loginCLIPeer(t *testing.T, conn net.Conn, reader *bufio.Reader) bool {
	t.Helper()
	if err := common.SendReply(conn, constants.ServiceReadyReply); err != nil {
		t.Errorf("sending greeting: %v", err)
		return false
	}
	return exchangeCLICommand(t, conn, reader, "USER user", constants.UsernameOkReply) &&
		exchangeCLICommand(t, conn, reader, "PASS password", constants.UserLoggedInReply)
}

// TODO(active-ftp): Extend CLI command tests for PORT, RETR, and STOR once they are exposed.
// Cover help text, malformed PORT arguments, server rejection, dispatch, and transfer failure output.
func TestClientCommands(t *testing.T) {
	args := startCLIPeer(t, func(conn net.Conn) {
		reader := bufio.NewReader(conn)
		if !loginCLIPeer(t, conn, reader) {
			return
		}
		var commands = []struct {
			command string
			reply   pi.FTPReply
		}{
			{"TYPE A N", pi.MakeFTPReply(502, "Command not implemented")},
			{"TYPE I", constants.CommandOkReply},
			{"TYPE L 8", constants.CommandOkReply},
			{"MODE S", constants.CommandOkReply},
			{"STRU F", constants.CommandOkReply},
			{"QUIT", constants.QuitConnectionReply},
		}
		for _, cmd := range commands {
			if !exchangeCLICommand(t, conn, reader, cmd.command, cmd.reply) {
				return
			}
		}
		if _, err := reader.ReadByte(); err != io.EOF {
			t.Errorf("expected connection cleanup, found %v", err)
		}
	})
	input := "password\n\nhelp\nRETR file\nSTOR file\nPORT 127,0,0,1,8,1\nUSER other\nPASS secret\nNOOP\nunknown\nTYPE X\nMODE S extra\nSTRU\nQUIT extra\ntype a\nType i\nTYPE l 8\nmode s\nstru f\nquit\nTYPE I\n"
	var output bytes.Buffer
	if err := run(t.Context(), args, strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Logged in", "Commands (case insensitive)", "Command unavailable", "Invalid command arguments", "Command failed:", "Command accepted."} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing output %q", want)
		}
	}
	if strings.Contains(output.String(), "password") || strings.Contains(output.String(), "secret") {
		t.Fatal("credentials appeared in output")
	}
	if !strings.Contains(output.String(), "Command failed: FTP command rejected: 502 Command not implemented\nftp> ") {
		t.Fatal("command rejection should end with one newline before the next prompt")
	}
}

func TestClientEOF(t *testing.T) {
	args := startCLIPeer(t, func(conn net.Conn) {
		reader := bufio.NewReader(conn)
		if loginCLIPeer(t, conn, reader) {
			exchangeCLICommand(t, conn, reader, "QUIT", constants.QuitConnectionReply)
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Errorf("expected EOF after quit, found %v", err)
			}
		}
	})
	if err := run(t.Context(), args, strings.NewReader("password\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestClientInvalidPassword(t *testing.T) {
	for _, password := range []string{"", "\n", "secreté\n", "secret\x00\n", "secret\rQUIT\n"} {
		t.Run(password, func(t *testing.T) {
			var output bytes.Buffer
			err := run(t.Context(), []string{"client"}, strings.NewReader(password), &output)
			if err == nil {
				t.Fatal("expected invalid password error")
			}
			if strings.Contains(err.Error()+output.String(), "secret") {
				t.Fatal("password appeared in error or output")
			}
		})
	}
}

func TestClientInputError(t *testing.T) {
	err := run(t.Context(), []string{"client"}, iotest.ErrReader(io.ErrUnexpectedEOF), io.Discard)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected input error, found %v", err)
	}
}

func TestPasswordCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	input, writer := io.Pipe()
	t.Cleanup(func() { input.Close(); writer.Close() })
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"client"}, input, io.Discard) }()
	if _, err := io.WriteString(writer, "partial password"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("expected cancellation, found %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("password prompt did not stop")
	}
}

func TestClientFailureCleanup(t *testing.T) {
	for _, failure := range []string{"login", "disconnect", "malformed reply", "quit"} {
		t.Run(failure, func(t *testing.T) {
			args := startCLIPeer(t, func(conn net.Conn) {
				reader := bufio.NewReader(conn)
				if failure == "login" {
					common.SendReply(conn, constants.ServiceReadyReply)
					exchangeCLICommand(t, conn, reader, "USER user", constants.NotLoggedInReply)
				} else {
					if !loginCLIPeer(t, conn, reader) {
						return
					}
					command, err := reader.ReadString('\n')
					if err != nil {
						t.Error(err)
						return
					}
					if failure == "disconnect" {
						return
					}
					if failure == "quit" {
						if command != "QUIT\r\n" {
							t.Errorf("expected QUIT, found %q", command)
						}
						common.SendReply(conn, constants.CommandOkReply)
					} else {
						io.WriteString(conn, "malformed\r\n")
					}
				}
				if _, err := reader.ReadByte(); err != io.EOF {
					t.Errorf("expected cleanup after failure, found %v", err)
				}
			})
			input := "password\nMODE S\n"
			if failure == "quit" {
				input = "password\nQUIT\n"
			}
			if err := run(t.Context(), args, strings.NewReader(input), io.Discard); err == nil {
				t.Fatal("expected session failure")
			}
		})
	}
}

func TestClientCancellation(t *testing.T) {
	for _, phase := range []string{"greeting", "authentication", "idle", "command"} {
		t.Run(phase, func(t *testing.T) {
			ready := make(chan struct{})
			args := startCLIPeer(t, func(conn net.Conn) {
				reader := bufio.NewReader(conn)
				if phase == "authentication" {
					common.SendReply(conn, constants.ServiceReadyReply)
					if !exchangeCLICommand(t, conn, reader, "USER user", constants.UsernameOkReply) {
						return
					}
					if cmd, err := reader.ReadString('\n'); err != nil || cmd != "PASS password\r\n" {
						t.Errorf("expected PASS, found %q, error %v", cmd, err)
						return
					}
				} else if phase != "greeting" {
					if !loginCLIPeer(t, conn, reader) {
						return
					}
					if phase == "command" {
						if cmd, err := reader.ReadString('\n'); err != nil || cmd != "MODE S\r\n" {
							t.Errorf("expected MODE, found %q, error %v", cmd, err)
							return
						}
					}
				}
				if phase != "idle" {
					close(ready)
				}
				if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
					t.Errorf("expected connection closed on cancellation, found %v", err)
				}
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			input, writer := io.Pipe()
			t.Cleanup(func() { input.Close(); writer.Close() })
			var output io.Writer = io.Discard
			if phase == "idle" {
				outputReader, outputWriter := io.Pipe()
				t.Cleanup(func() { outputReader.Close(); outputWriter.Close() })
				output = outputWriter
				go func() {
					defer outputReader.Close()
					// Wait until the client has read the login reply and reached its prompt.
					if _, err := bufio.NewReader(outputReader).ReadString('>'); err != nil {
						t.Errorf("reading client prompt: %v", err)
						return
					}
					close(ready)
				}()
			}
			done := make(chan error, 1)
			go func() { done <- run(ctx, args, input, output) }()
			if _, err := io.WriteString(writer, "password\n"); err != nil {
				t.Fatal(err)
			}
			if phase == "command" {
				if _, err := io.WriteString(writer, "MODE S\n"); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-ready:
			case <-time.After(3 * time.Second):
				t.Fatal("client did not reach cancellation point")
			}
			cancel()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("client did not stop on cancellation")
			}
		})
	}
}

func TestServerShutdown(t *testing.T) {
	t.Chdir(t.TempDir())
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"server", "--host", "127.0.0.1", "--port", port}, nil, io.Discard)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("server shutdown: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("server did not stop")
		}
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, 25*time.Millisecond)
		if err == nil {
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			reader := bufio.NewReader(conn)
			if _, err := reader.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			args := []string{"client", "--host", "127.0.0.1", "--port", port}
			if err := run(t.Context(), args, strings.NewReader("password\nTYPE I\nMODE S\nSTRU F\nQUIT\n"), &output); err != nil {
				t.Fatalf("client against project server: %v", err)
			}
			if !strings.Contains(output.String(), "Logged in") {
				t.Fatal("client did not authenticate with the project server")
			}
			cancel()
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Errorf("server did not close active connection: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
