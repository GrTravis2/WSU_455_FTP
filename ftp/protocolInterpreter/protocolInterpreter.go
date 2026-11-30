// WSU 455 Semester Project - FTP
// Functions related to interpreting
// FTP messages into FTP commands
package protocolinterpreter

import (
	"errors"
	"fmt"
	"log"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	nvtascii "wsu455ftp/telnet/nvt-ascii"
)

// FTP Command Enum Type
type FTPTokenType uint

/* COMMAND TOKENS */

const (
	USER FTPTokenType = iota // USER <username ::= string>
	PASS                     // PASS <password ::= string>
	QUIT                     // QUIT
	PORT                     // PORT <port ::= number>
	TYPE                     // TYPE <type-code ::= A <form-code> | E <form-code> | I | L <byte-size>>
	MODE                     // MODE <mode-code ::= S | B | C>
	STRU                     // STRU <structure-code ::= F | R | P>
	RETR                     // RETR <path-name ::= string>
	STOR                     //	STOR <path-name ::= string>
	NOOP                     // NOOP
	PASV                     // PASV
)

// Implement Stringer interface for enum pretty printing
func (t FTPTokenType) String() string {
	switch t {
	case USER:
		return "USER"
	case PASS:
		return "PASS"
	case QUIT:
		return "QUIT"
	case PORT:
		return "PORT"
	case TYPE:
		return "TYPE"
	case MODE:
		return "MODE"
	case STRU:
		return "STRU"
	case RETR:
		return "RETR"
	case STOR:
		return "STOR"
	case NOOP:
		return "NOOP"
	case PASV:
		return "PASV"
	default:
		log.Panicf("missing Stringer for token %v, please add it!", uint(t))
		return ""
	}
}

type FTPArgs fmt.Stringer

type FTPCommand struct {
	Token FTPTokenType
	Args  FTPArgs
}

// NOTE: this function just converts to string, does not handle
// formatting such as adding CRLF
func (cmd FTPCommand) String() string {
	switch cmd.Token {
	case QUIT, NOOP:
		return fmt.Sprintf("%s", cmd.Token.String())
	default:
		return fmt.Sprintf("%s %s", cmd.Token.String(), cmd.Args.String())
	}
}

/* Standard Type Args
NOTE: All args must satisfy stringer interface
so they may be easily converted into bytes for transmission
*/

type UserArgs struct{ Username string }

func (arg UserArgs) String() string {
	return arg.Username
}

type PassArgs struct{ Password string }

func (arg PassArgs) String() string {
	return arg.Password
}

type PortArgs struct {
	Ip   netip.Addr
	Port uint16
}

func (arg PortArgs) String() string {
	host_ip := strings.ReplaceAll(arg.Ip.String(), ".", ",")
	host_port := fmt.Sprintf("%d,%d", arg.Port>>8, arg.Port&0xff)
	return host_ip + "," + host_port
}

type RetrArgs struct{ Path string }

func (arg RetrArgs) String() string {
	return arg.Path
}

type StorArgs struct{ Path string }

func (arg StorArgs) String() string {
	return arg.Path
}

/* Code Args - They have finite set of chars */

type TypeCode byte

const (
	ASCII  TypeCode = 'A'
	EBCDIC TypeCode = 'E'
	IMAGE  TypeCode = 'I'
	LOCAL  TypeCode = 'L'
)

type TypeArgs struct {
	Code     TypeCode
	Format   FormatCode
	ByteSize uint8 // logical byte size, only relevant if Format is LOCAL
}

func (arg TypeArgs) String() string {
	var s string
	switch arg.Code {
	case ASCII, EBCDIC:
		s = string(arg.Code) + " " + string(arg.Format)
	case IMAGE:
		s = string(arg.Code)
	case LOCAL:
		s = fmt.Sprintf("%s %d", string(arg.Code), arg.ByteSize)
	}
	return s
}

type ModeCode byte

const (
	STREAM     ModeCode = 'S'
	BLOCK      ModeCode = 'B'
	COMPRESSED ModeCode = 'C'
)

type ModeArgs struct{ Code ModeCode }

func (arg ModeArgs) String() string {
	return string(arg.Code)
}

type FormatCode byte

const (
	NONPRINT FormatCode = 'N'
	TELNET   FormatCode = 'T'
	CARRIAGE FormatCode = 'C'
	NONE     FormatCode = '\x00' // IMAGE has not format type, use NULL
)

type StructureCode byte

const (
	FILE   StructureCode = 'F'
	RECORD StructureCode = 'R'
	PAGE   StructureCode = 'P'
)

type StructureArgs struct{ Code StructureCode }

func (arg StructureArgs) String() string {
	return string(arg.Code)
}

var CMDMAPPING = map[string]FTPCommand{
	"USER": {USER, UserArgs{}},
	"PASS": {PASS, PassArgs{}},
	"QUIT": {QUIT, nil},
	"PORT": {PORT, PortArgs{}},
	"TYPE": {TYPE, TypeArgs{}},
	"MODE": {MODE, ModeArgs{}},
	"STRU": {STRU, StructureArgs{}},
	"RETR": {RETR, RetrArgs{}},
	"STOR": {STOR, StorArgs{}},
	"NOOP": {NOOP, nil},
	"PASV": {PASV, nil},
}

// parse errors which the server can turn into FTP replies
var ErrInvalidCommand = errors.New("invalid or unrecognized FTP command")
var ErrInvalidArguments = errors.New("invalid FTP command arguments")

// parse an FTP control message into FTP Commands
func Interpret(msg string) ([]FTPCommand, error) {
	if !strings.HasSuffix(msg, "\r\n") {
		return []FTPCommand{}, fmt.Errorf("%w: FTP command string must end with CRLF", ErrInvalidCommand)
	}
	words := strings.Split(strings.TrimSuffix(msg, "\r\n"), "\r\n")
	cmds, err := parse(words)
	if err != nil {
		return []FTPCommand{}, err
	}

	return cmds, nil
}

// Convert a string slice into a slice of commands for server/client to action
func parse(words []string) ([]FTPCommand, error) {
	cmds := make([]FTPCommand, 0, 64) // FTPCommand buffer
	for _, word := range words {
		// split word into cmd type and args
		token, args, hasArgs := strings.Cut(word, " ")

		// match cmd type to command object
		t := strings.ToUpper(token)
		cmd, isCmd := CMDMAPPING[t]
		if !isCmd { // parse should always start w/ a command!
			return cmds,
				fmt.Errorf(
					"%w: expected an FTP command, found '%s'",
					ErrInvalidCommand,
					t,
				)
		}
		// if parsing a command with args
		var parsedCmd FTPCommand
		var err error
		if cmd.Args != nil { // if cmd has args
			if len(args) == 0 {
				return []FTPCommand{}, missingRequiredArgError(cmd.Token, args)
			}
			// then call parsing function to get parsed command obj
			parsedCmd, err = parseArgs(cmd.Token, args)
			if err != nil {
				return []FTPCommand{}, fmt.Errorf("unable to parse %v command args: %w", cmd.Token, err)
			}
		} else { // command w/ no args to parse
			if hasArgs {
				return []FTPCommand{}, fmt.Errorf("%w: command '%v' takes no arguments", ErrInvalidArguments, cmd.Token)
			}
			parsedCmd = FTPCommand{cmd.Token, nil}
		}
		cmds = append(cmds, parsedCmd)
	}

	return cmds, nil
}

func parseArgs(token FTPTokenType, args string) (FTPCommand, error) {
	var cmd FTPCommand
	var err error
	switch token {
	case USER:
		cmd, err = parseUser(args)
	case PASS:
		cmd, err = parsePass(args)
	case PORT:
		cmd, err = parsePort(args)
	case TYPE:
		cmd, err = parseType(args)
	case MODE:
		cmd, err = parseMode(args)
	case STRU:
		cmd, err = parseStru(args)
	case RETR:
		cmd, err = parseRetr(args)
	case STOR:
		cmd, err = parseStor(args)
	default:
		return FTPCommand{}, fmt.Errorf("unexpected command found '%d'", token)
	}
	if err != nil {
		return FTPCommand{}, fmt.Errorf("%w: %v", ErrInvalidArguments, err)
	}
	return cmd, nil
}

func parseUser(args string) (FTPCommand, error) {
	return FTPCommand{USER, UserArgs{args}}, nil
}

func parsePass(args string) (FTPCommand, error) {
	return FTPCommand{PASS, PassArgs{args}}, nil
}

func parsePort(args string) (FTPCommand, error) {
	fields := strings.Split(args, ",")
	if len(fields) != 6 {
		return FTPCommand{}, missingRequiredArgError(PORT, args)
	}
	addr := strings.Join(fields[:4], ".")
	ip, err := netip.ParseAddr(addr)
	if err != nil || !ip.Is4() {
		s := "unable to parse '%s' into IPv4"
		return FTPCommand{}, fmt.Errorf(s, addr)
	}
	var uints [2]uint8
	for i, s := range fields[4:] {
		num, err := strconv.ParseUint(s, 10, 8)
		if err != nil {
			fmtString := "unable to parse '%s' into uint8"
			return FTPCommand{}, fmt.Errorf(fmtString, s)
		}
		uints[i] = uint8(num)
	}
	port := (uint16(uints[0]) << 8) + uint16(uints[1])
	if port == 0 {
		return FTPCommand{}, fmt.Errorf("cannot have port number %d", port)
	}
	return FTPCommand{PORT, PortArgs{ip, port}}, nil
}

func parseType(args string) (FTPCommand, error) {
	chars := strings.Split(args, " ")

	var code TypeCode
	var format FormatCode
	var byteSize uint8 = 0
	switch strings.ToUpper(chars[0]) {
	case "A":
		code = ASCII
	case "E":
		code = EBCDIC
	case "I":
		code = IMAGE
	case "L":
		code = LOCAL
	default:
		return FTPCommand{}, fmt.Errorf("expected type code, found '%s'", chars[0])
	}
	switch code {
	case IMAGE:
		if len(chars) != 1 {
			formatString := "IMAGE type args not in correct format, expected just 'I', found '%v'"
			return FTPCommand{}, fmt.Errorf(formatString, chars)
		}
		format = NONE
		byteSize = 0
	case LOCAL:
		if len(chars) != 2 {
			formatString := "missing required byte size args for '%v' command"
			return FTPCommand{}, fmt.Errorf(formatString, LOCAL)
		}
		format = NONE
		size, err := strconv.ParseUint(chars[1], 10, 8)
		if err != nil {
			formatString := "unable to parse byte size '%v' into uint8"
			return FTPCommand{}, fmt.Errorf(formatString, chars[1])
		}
		if size == 0 {
			return FTPCommand{}, fmt.Errorf("cannot have byte size of %d", size)
		}
		byteSize = uint8(size)
	case ASCII, EBCDIC:
		if len(chars) == 1 { // no format code, default is NONPRINT
			format = NONPRINT
		} else {
			if len(chars) != 2 {
				formatString := "type args not in correct format, expected just '<type-code> <form-code>', found '%v'"
				return FTPCommand{}, fmt.Errorf(formatString, chars)
			}
			switch strings.ToUpper(chars[1]) {
			case "N":
				format = NONPRINT
			case "T":
				format = TELNET
			case "C":
				format = CARRIAGE
			default:
				return FTPCommand{}, fmt.Errorf("expected format code, found '%v'", code)
			}
		}
	}
	return FTPCommand{TYPE, TypeArgs{code, format, byteSize}}, nil
}

func parseMode(args string) (FTPCommand, error) {
	var code ModeCode
	switch strings.ToUpper(args) {
	case "S":
		code = STREAM
	case "B":
		code = BLOCK
	case "C":
		code = COMPRESSED
	default:
		return FTPCommand{}, fmt.Errorf("exected mode code, found '%s'", args)
	}
	return FTPCommand{MODE, ModeArgs{code}}, nil
}

func parseStru(args string) (FTPCommand, error) {
	var code StructureCode
	switch strings.ToUpper(args) {
	case "F":
		code = FILE
	case "R":
		code = RECORD
	case "P":
		code = PAGE
	default:
		return FTPCommand{}, fmt.Errorf("exected mode code, found '%s'", args)
	}
	return FTPCommand{STRU, StructureArgs{code}}, nil
}

func parseRetr(args string) (FTPCommand, error) {
	return FTPCommand{RETR, RetrArgs{args}}, nil
}

func parseStor(args string) (FTPCommand, error) {
	return FTPCommand{STOR, StorArgs{args}}, nil
}

func missingRequiredArgError(token FTPTokenType, args string) error {
	fmtString := "%w: command '%v' missing required arg, found args '%s'"
	return fmt.Errorf(fmtString, ErrInvalidArguments, token, args)
}

/* Helpers for creating FTPCommands, it will help keep things more concise for testing */

func MakeUserCmd(user string) FTPCommand { return FTPCommand{USER, UserArgs{user}} }
func MakePassCmd(pass string) FTPCommand { return FTPCommand{PASS, PassArgs{pass}} }
func MakeQuitCmd() FTPCommand            { return FTPCommand{QUIT, nil} }
func MakePortCmd(ip string, port uint16) FTPCommand {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		log.Panicf("unable to parse ip addr '%s' into IPv4", ip)
	}
	return FTPCommand{PORT, PortArgs{addr, port}}
}
func MakeTypeCmd(typeCode TypeCode, formatCode FormatCode, byteSize uint8) FTPCommand {
	return FTPCommand{TYPE, TypeArgs{typeCode, formatCode, byteSize}}
}
func MakeModeCmd(code ModeCode) FTPCommand      { return FTPCommand{MODE, ModeArgs{code}} }
func MakeStruCmd(code StructureCode) FTPCommand { return FTPCommand{STRU, StructureArgs{code}} }
func MakeRetrCmd(path string) FTPCommand        { return FTPCommand{RETR, RetrArgs{path}} }
func MakeStorCmd(path string) FTPCommand        { return FTPCommand{STOR, StorArgs{path}} }
func MakeNOOPCmd() FTPCommand                   { return FTPCommand{NOOP, nil} }
func MakePASVCmd() FTPCommand                   { return FTPCommand{PASV, nil} }

// FTP Replies
type FTPReply struct {
	Code uint32
	Msg  string
}

func (reply FTPReply) String() string {
	return fmt.Sprintf("%d %s%s", reply.Code, reply.Msg, nvtascii.CRLF)
}

// Parse a single FTP reply string into an FTPReply struct
func ParseFTPReply(msg string) (FTPReply, error) {
	rawCode, text, sepFound := strings.Cut(strings.TrimSpace(msg), " ")
	if !sepFound {
		return FTPReply{}, fmt.Errorf("FTP Reply does not match expected format: %s", msg)
	}
	var reply FTPReply
	var parsedCode uint64

	parsedCode, err := strconv.ParseUint(rawCode, 10, 32)
	if err != nil {
		return FTPReply{}, fmt.Errorf("Error parsing reply code: %v", err)
	}
	reply.Code = uint32(parsedCode) // parseUint checks for uint32
	reply.Msg = text

	return reply, nil
}

// helper for creating FTP replies
func MakeFTPReply(code uint32, msg string) FTPReply {
	return FTPReply{Code: code, Msg: msg}
}

// Special case for Passive mode reply which gives data conn info
func MakeFTPPasvReply(arg PortArgs) FTPReply {
	return FTPReply{227, fmt.Sprintf("Entering Passive Mode (%s)", arg.String())}
}

// Special PASV reply contains port args to be used in establishing data connection
func ParseFTPPasvReply(reply FTPReply) (PortArgs, error) {
	if reply.Code != 227 {
		return PortArgs{}, fmt.Errorf("PASV reply must have code 227, found %d", reply.Code)
	}
	re := regexp.MustCompile(`\((.*)\)`) // capture all contents in the parens
	match := re.FindStringSubmatch(reply.Msg)
	if match == nil {
		return PortArgs{}, fmt.Errorf("PASV reply must have PORT args wrapped in parentheses, found %s", reply.Msg)
	}

	arg, err := parsePort(match[1])
	if err != nil {
		return PortArgs{}, err
	}
	portArg, _ := arg.Args.(PortArgs)

	return portArg, nil
}
