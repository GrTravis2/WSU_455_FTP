# WSU_455_FTP
FTP Implementation for WSU Networks and Security Course

# Helpful Links
- [File Transfer Protocol (FTP) Spec - RFC 959](https://www.rfc-editor.org/info/rfc959/)
- [Telnet Protocol Spec - RFC 854](https://www.rfc-editor.org/info/rfc854/)

# Helpful Commands

> NOTE: commands assume you are calling from project root
## Building The project
```bash
go build -o ftp-cli . # Windows: go build -o ftp-cli.exe .
./ftp-cli --help # Windows: ./ftp-cli.exe --help
```

## Running the server and client

Use Go 1.25.5 or newer. Start the server, then the client in another terminal:

```bash
go run . server --host 127.0.0.1 --port 2121
go run . client --host 127.0.0.1 --port 2121
```

The built executable accepts the same arguments, for example
`./ftp-cli server --host 127.0.0.1 --port 2121` (Windows: `./ftp-cli.exe`).
Both modes default to host `127.0.0.1` and the existing FTP control port `21`.
Use an IPv4 address and a port from 1 to 65535. Port 2121 is convenient for a
local demo without privileged port access.

The client defaults to username `user`; use `--user <name>` to change it.
It prompts for the password on stdin rather than accepting a password flag.
The current mock server account is `user` with password `password`.
Password input is visible in the terminal; the CLI does not log credentials.

After login, enter one command per line (case insensitive):

```text
HELP
TYPE A
TYPE I
MODE S
STRU F
QUIT
```

`HELP` lists accepted argument forms. Invalid input and server rejections leave
the prompt open. Connection errors end the session. `QUIT` or end of input sends
QUIT and closes the connection; Ctrl+C closes the client connection or stops
the server and its active sessions. Use `server --help` or `client --help` for
startup options.

The server currently replies with 502 to settings commands until its settings
handlers are available. `PORT`, `RETR`, `STOR`, and `NOOP` are unavailable in
the CLI.

## Project Testing

```bash
go test ./... # discovers and runs all tests from root down
```

## Wireshark example run: 
docs/examples/loopback-interoperability/example-run.md
