package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"wsu455ftp/ftp/client"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
	"wsu455ftp/ftp/server"
	nvtascii "wsu455ftp/telnet/nvt-ascii"
)

const usage = `Usage: ftp <server|client> [options]
  server  Start the FTP server
  client  Connect and log in to an FTP server
Use ftp <server|client> --help for options.
`

// TODO(active-ftp): Expose PORT, RETR, and STOR in the interactive client after the client API supports them.
// Tests: help lists commands; valid/malformed PORT; server rejection; RETR/STOR dispatch and transfer errors.
const commandHelp = `Commands (case insensitive):
  TYPE <A [N|T|C]|E [N|T|C]|I|L byte-size>
  MODE <S|B|C>
  STRU <F|R|P>
  STOR <relative path>
  RETR <relative path>
  QUIT
  HELP
Settings depend on server support. PORT, RETR, and STOR are unavailable.
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "Error:", strings.TrimSpace(err.Error()))
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(output, usage)
		return errors.New("expected server or client")
	}
	operation := args[0]
	if operation == "help" || operation == "-h" || operation == "--help" {
		fmt.Fprint(output, usage)
		return nil
	}
	if operation != "server" && operation != "client" {
		return fmt.Errorf("unknown operation %q\n%s", operation, usage)
	}
	flags := flag.NewFlagSet(operation, flag.ContinueOnError)
	var flagOutput strings.Builder
	flags.SetOutput(&flagOutput)
	host := flags.String("host", "127.0.0.1", "IPv4 address")
	port := flags.String("port", constants.DEFAULT_CONTROL_PORT, "control port (1-65535)")
	var user string
	if operation == "client" {
		flags.StringVar(&user, "user", constants.DEFAULT_USER, "login username; password is prompted on stdin")
	}
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(), "Usage: ftp %s [options]\n", operation)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(output, flagOutput.String())
			return nil
		}
		return errors.New(strings.TrimSpace(flagOutput.String()))
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments; use --help for options")
	}
	ip := net.ParseIP(*host)
	if ip == nil || ip.To4() == nil {
		return errors.New("host must be an IPv4 address")
	}
	portNumber, err := strconv.ParseUint(*port, 10, 16)
	if err != nil || portNumber == 0 {
		return errors.New("port must be an integer between 1 and 65535")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if operation == "server" {
		fmt.Fprintf(output, "Starting FTP server on %s:%d (Ctrl+C to stop)\n", ip, portNumber)
		return server.Run(ctx, ip.String(), strconv.FormatUint(portNumber, 10))
	}
	if !validCredential(user) {
		return errors.New("username must contain printable ASCII characters")
	}
	return runClient(ctx, ip.String(), strconv.FormatUint(portNumber, 10), user, input, output)
}

func validCredential(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if c < ' ' || c > '~' {
			return false
		}
	}
	return true
}

func runClient(ctx context.Context, host, port, user string, input io.Reader, output io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := make(chan string)
	readError := make(chan error, 1)
	// Reading separately lets an interrupt stop an idle prompt.
	go func() {
		scanner := bufio.NewScanner(input)
		defer func() {
			readError <- scanner.Err()
			close(lines)
		}()
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	readLine := func(prompt string) (string, error) {
		fmt.Fprint(output, prompt)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case line, ok := <-lines:
			if !ok {
				if err := <-readError; err != nil {
					return "", fmt.Errorf("reading input: %w", err)
				}
				return "", io.EOF
			}
			return line, nil
		}
	}
	password, err := readLine("Password (input visible): ")
	if err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("password required on stdin")
		}
		return err
	}
	if !validCredential(password) {
		return errors.New("password must contain printable ASCII characters")
	}
	session, err := client.NewSessionContext(ctx, user, password, host, port)
	if err != nil {
		return err
	}
	defer session.Close()
	stop := context.AfterFunc(ctx, func() { session.Close() })
	defer stop()
	fmt.Fprintln(output, "Logged in. Type HELP for commands.")
	for {
		line, err := readLine("ftp> ")
		if err != nil {
			if errors.Is(err, io.EOF) {
				return session.Quit()
			}
			return err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.EqualFold(line, "help") {
			fmt.Fprint(output, commandHelp)
			continue
		}
		// Only implemented client methods are dispatched, never raw commands.
		command := strings.ToUpper(strings.Fields(line)[0])
		switch command {
		case "TYPE", "MODE", "STRU", "QUIT", "STOR", "RETR":
		default:
			fmt.Fprintln(output, "Command unavailable; type HELP for supported commands.")
			continue
		}
		cmds, err := pi.Interpret(line + nvtascii.CRLF)
		if err != nil || len(cmds) != 1 {
			fmt.Fprintln(output, "Invalid command arguments; type HELP for usage.")
			continue
		}
		cmd := cmds[0]
		switch cmd.Token {
		case pi.TYPE:
			args := cmd.Args.(pi.TypeArgs)
			err = session.SetType(args.Code, args.Format, args.ByteSize)
		case pi.MODE:
			err = session.SetMode(cmd.Args.(pi.ModeArgs).Code)
		case pi.STRU:
			err = session.SetStru(cmd.Args.(pi.StructureArgs).Code)
		case pi.STOR:
			args := cmd.Args.(pi.StorArgs)
			err = session.Store(args.Path)
		case pi.RETR:
			args := cmd.Args.(pi.RetrArgs)
			err = session.Retrieve(args.Path)

		case pi.QUIT:
			return session.Quit()
		}
		if errors.Is(err, client.ErrCommandRejected) {
			fmt.Fprintln(output, "Command failed:", strings.TrimSpace(err.Error()))
			continue
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v", err)
		}
		fmt.Fprintln(output, "Command accepted.")
	}
}
