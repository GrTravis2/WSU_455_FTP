// WSU 455 Semester Project - FTP
// FTP Server functionality
package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
	"wsu455ftp/ftp/common"
	"wsu455ftp/ftp/constants"
	pi "wsu455ftp/ftp/protocolInterpreter"
)

// Session state used to apply commands
type controlSession struct {
	controlConn      net.Conn
	dataConnListener net.Listener
	acceptedEndpoint netip.AddrPort
	Path             string
	Type             pi.TypeCode
	Mode             pi.ModeCode
	Structure        pi.StructureCode
	Done             bool
	MockDB           map[string]userAccount
	dataChan         chan transferJob
	account          *userAccount
	root             *os.Root
	ctx              context.Context
	user             string
}

type userAccount struct {
	Password    string
	RootDir     string
	CanUpload   bool
	CanDownload bool
}

type transferJob struct {
	fileOp   pi.FTPTokenType
	filePath string
	reply    pi.FTPReply
}

func makeDefaultControlSession(
	controlConn net.Conn,
) controlSession {
	return controlSession{
		controlConn:      controlConn,
		dataConnListener: nil,
		Path:             "",
		Type:             pi.ASCII,
		Mode:             pi.STREAM,
		Structure:        pi.FILE,
		Done:             false,
		MockDB: map[string]userAccount{constants.DEFAULT_USER: {
			Password: constants.DEFAULT_PASS, RootDir: constants.DEFAULT_ROOT_DIR, CanUpload: true, CanDownload: true,
		}},
		dataChan: make(chan transferJob, 32),
		ctx:      context.Background(),
	}
}

func slogInfoControlSession(msg string, conn net.Conn, cmd string, reply string) {
	sessionServerSide := conn.LocalAddr().String()
	sessionClientSide := conn.RemoteAddr().String()
	slog.Info(msg, "client-session-local", sessionServerSide, "client-session-remote", sessionClientSide, "cmd", cmd, "reply", reply)
}

func slogInfoDataSession(msg string, conn net.Conn, filePath string, fileOp pi.FTPTokenType, duration time.Duration, fileSize int64) {
	sessionServerSide := conn.LocalAddr().String()
	sessionClientSide := conn.RemoteAddr().String()
	time.Now()
	slog.Info(
		msg,
		"data-session-local", sessionServerSide,
		"data-session-remote", sessionClientSide,
		"file-path", filePath,
		"file-operation", fileOp.String(),
		"transaction-duration-ms", fmt.Sprintf("%.3f", float64(duration)/float64(time.Millisecond)), // fmt in sec down to ms
		"file-size", fileSize,
	)
}

// FTP Server Entry Point
func Run(
	ctx context.Context,
	serverIP string,
	serverPort string,
) error {
	if err := os.MkdirAll(constants.DEFAULT_ROOT_DIR, 0o700); err != nil {
		return fmt.Errorf("Unable to initialize FTP directory: %w", err)
	}
	// register passed context to end on interrupt
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()
	var serverAcceptingWg sync.WaitGroup // for tracking that server is done accepting new conns
	var cleanupWg sync.WaitGroup         // for tracking that there are no active sessions left

	err := os.Mkdir("logs", 0o700)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("Failed to create logging directory: %v", err)
	}
	logFile, err := os.Create(filepath.Join("logs", fmt.Sprintf("%s-server-run.log", time.Now().Format("01-02_15-04-05"))))
	if err != nil {
		return fmt.Errorf("Failed to create logging file: %v", err)
	}
	defer logFile.Close()
	logger := slog.New(slog.NewJSONHandler(logFile, nil))
	previousLogger := slog.Default()
	slog.SetDefault(logger) // log with global slog.Info so we can share logger across all client sessions
	defer slog.SetDefault(previousLogger)
	// create the FTP server lisenting on ip:port
	server, err := net.Listen("tcp4", serverIP+":"+serverPort)
	if err != nil {
		return fmt.Errorf("Unable to start control server: %v", err)
	}

	// spin off a thread to listen and handle control sessions
	serverAcceptingWg.Add(1)                       //
	active_sessions := make(map[net.Conn]struct{}) // track active sessino objects
	var mutex sync.Mutex                           // lock for modifying sessions map
	go func() {
		defer serverAcceptingWg.Done()

		// serve forever until parent context ends
		for {
			// listen and wait for a client to connect
			conn, err := server.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) { // server closed, exit goroutine
					return
				} else { // actual err
					fmt.Fprintf(os.Stderr, "Connection failed: %v", err)
				}
			} else {
				// spin off a control session thread
				default_session := makeDefaultControlSession(conn)
				default_session.ctx = ctx
				mutex.Lock()
				active_sessions[conn] = struct{}{} // add reference to active sessions
				cleanupWg.Add(1)
				mutex.Unlock()
				go controlSessionHandler(&default_session, &cleanupWg, &mutex, active_sessions)
			}
		}
	}()

	// spin off a thread to shutdown when parent context ends
	cleanupWg.Add(1) //
	func() {
		defer cleanupWg.Done()
		<-ctx.Done() // block until ctx is ended then run shutdown logic

		// close the server and then close all active connections
		if err := server.Close(); err != nil && err != net.ErrClosed {
			fmt.Fprintf(os.Stderr, "error listening and serving: %s\n", err)
		}
		serverAcceptingWg.Wait() // wait until server is no longer accepting conns
		mutex.Lock()             // cleanup active conns
		for conn := range active_sessions {
			conn.Close()
		}
		mutex.Unlock()
	}()
	cleanupWg.Wait() // wait here until shutdown thread complete
	return nil
}

/*
Handle an error related to FTP interpret, returning a bool which
represents if the error should terminate the session if true
*/
func handleInterpretError(err error, conn net.Conn) bool {
	var reply pi.FTPReply
	switch {
	case errors.Is(err, pi.ErrInvalidCommand):
		reply = pi.MakeFTPReply(500, "Syntax error, command unrecognized")
	case errors.Is(err, pi.ErrInvalidArguments):
		reply = constants.InvalidArgumentsReply
	default:
		fmt.Fprintf(os.Stderr, "Unable to interpret command: %v", err)
		return true
	}
	if sendErr := common.SendReply(conn, reply); sendErr != nil {
		fmt.Fprintf(os.Stderr, "Unable to send error reply: %v", err)
		return true
	}
	return false
}

func controlSessionHandler(
	session *controlSession,
	wg *sync.WaitGroup,
	mutex *sync.Mutex,
	active_sessions map[net.Conn]struct{},
) {
	defer wg.Done()
	defer session.closeFileAccess()
	defer func() {
		session.controlConn.Close()
		if session.dataConnListener != nil {
			session.dataConnListener.Close()
		}
		mutex.Lock()
		delete(active_sessions, session.controlConn)
		mutex.Unlock()
	}()
	slogInfoControlSession("client connected", session.controlConn, "", "")
	// send server greeting here to kick off control session (clients are expecting it)
	slogInfoControlSession("service ready", session.controlConn, "", constants.ServiceReadyReply.String())
	if err := common.SendReply(session.controlConn, constants.ServiceReadyReply); err != nil {
		fmt.Fprintf(os.Stderr, "Unable to send greeting: %v", err)
		return
	}
	// new session always starts with USER then PASS commands
	reader := bufio.NewReader(session.controlConn)
	authenticated := session.authenticateUser(session.controlConn, reader)
	if !authenticated {
		// sessions terminating dont handle errs, send and return
		slogInfoControlSession("auth failed", session.controlConn, "", constants.NotLoggedInReply.String())
		if !session.Done {
			common.SendReply(session.controlConn, constants.NotLoggedInReply)
		}
		return
	}
	slogInfoControlSession("auth successful", session.controlConn, "", constants.UserLoggedInReply.String())
	if err := common.SendReply(session.controlConn, constants.UserLoggedInReply); err != nil {
		return
	}

	// read until EOF found or connection fails
	for {
		msg, err := reader.ReadString('\n')

		// if err is EOF or connection fails, just end
		if err != nil {
			if err == io.EOF { // EOF found, connection is complete
				fmt.Print("Transmission complete.")
			} else {
				fmt.Fprintf(os.Stderr, "Transmission failed: %v", err)
			}
			return
		}
		cmds, err := pi.Interpret(msg)
		if err != nil {
			exit := handleInterpretError(err, session.controlConn)
			if exit {
				return
			}
			continue
		}

		// for each parsed command, action it and then send reply back
		for _, c := range cmds {
			slogInfoControlSession("incoming cmd", session.controlConn, c.String(), "")
			reply, err := session.RouteHandler(&c)
			slogInfoControlSession("sending reply", session.controlConn, "", reply.String())
			if err != nil { // handle err during cmd handling
				if reply != (pi.FTPReply{}) { // if there is a reply attached send it
					common.SendReply(session.controlConn, reply)
				}
				fmt.Fprintf(os.Stderr, "Failed to handle command %v: %v", c.Token, err)
				return
			}
			if err := common.SendReply(session.controlConn, reply); err != nil {
				fmt.Fprintf(os.Stderr, "Unable to send reply: %v", err)
				return
			}
			if session.Done {
				return
			}
		}
	}
}

// Authenticate a client with a valid USER and PASS command, return true if
// login successful, false otherwise.
func (session *controlSession) authenticateUser(conn net.Conn, reader *bufio.Reader) bool {
	readCommand := func() (string, error) {
		for {
			msg, err := reader.ReadString('\n')
			if err != nil {
				return msg, err
			}
			cmds, err := pi.Interpret(msg)
			if err != nil || len(cmds) != 1 || (cmds[0].Token != pi.NOOP && cmds[0].Token != pi.QUIT) {
				return msg, nil
			}
			reply, err := session.RouteHandler(&cmds[0])
			if err != nil {
				return "", err
			}
			if err := common.SendReply(conn, reply); err != nil {
				session.Done = true
				return "", err
			}
			if session.Done {
				return "", io.EOF
			}
		}
	}
	msg, err := readCommand()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading client command: %v", err)
		return false
	}
	// first cmd must be a USER cmd with user in mockDB
	cmds, err := pi.Interpret(msg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error parsing client command: %v", err)
		return false
	}
	if len(cmds) > 1 || cmds[0].Token != pi.USER {
		fmt.Fprintf(os.Stderr, "client should start with a single USER command: %v", err)
		return false
	}
	slogInfoControlSession("command received", session.controlConn, cmds[0].String(), "")
	userArgs, _ := cmds[0].Args.(pi.UserArgs)
	user := userArgs.Username
	_, found := session.MockDB[user]
	if !found { // user not recognized
		return false
	}
	slogInfoControlSession("username accepted", session.controlConn, "", constants.UsernameOkReply.String())
	if err := common.SendReply(conn, constants.UsernameOkReply); err != nil {
		return false
	}
	msg, err = readCommand()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading client command: %v", err)
		return false
	}
	// second cmd must be a PASS cmd with correct password from mockDB
	cmds, err = pi.Interpret(msg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error parsing client command: %v", err)
		return false
	}
	if len(cmds) > 1 || cmds[0].Token != pi.PASS {
		fmt.Fprintf(os.Stderr, "client must follow a USER command with a single PASS command: %v", err)
		return false
	}
	slogInfoControlSession("command received", session.controlConn, cmds[0].String(), "")
	passArgs, _ := cmds[0].Args.(pi.PassArgs)
	reply, err := session.PassHandler(user, &passArgs)
	return err == nil && reply.Code == constants.UserLoggedInReply.Code
}

// Command Handlers

// Call handler for each specific FTP Command
func (session *controlSession) RouteHandler(cmd *pi.FTPCommand) (pi.FTPReply, error) {
	var reply pi.FTPReply
	var err error = nil
	switch cmd.Token {
	case pi.USER:
		args, _ := cmd.Args.(pi.UserArgs)
		reply, err = session.UserHandler(&args)
	case pi.PASS:
		args, _ := cmd.Args.(pi.PassArgs)
		if session.user == "" {
			session.closeFileAccess()
			reply = pi.MakeFTPReply(530, "Login failed. PASS command must follow a USER command")
		} else {
			reply, err = session.PassHandler(session.user, &args)
		}
	case pi.QUIT:
		reply, err = session.QuitHandler()
	case pi.PORT:
		args, _ := cmd.Args.(pi.PortArgs)
		reply, err = session.PortHandler(&args)
	case pi.TYPE:
		args, _ := cmd.Args.(pi.TypeArgs)
		reply, err = session.TypeHandler(&args)
	case pi.MODE:
		args, _ := cmd.Args.(pi.ModeArgs)
		reply, err = session.ModeHandler(&args)
	case pi.STRU:
		args, _ := cmd.Args.(pi.StructureArgs)
		reply, err = session.StructureHandler(&args)
	case pi.RETR:
		args, _ := cmd.Args.(pi.RetrArgs)
		reply, err = session.RetrieveHandler(&args)
	case pi.STOR:
		args, _ := cmd.Args.(pi.StorArgs)
		reply, err = session.StoreHandler(&args)
	case pi.NOOP:
		reply, err = session.NOOPHandler()
	case pi.PASV:
		reply, err = session.PASVHandler()
	default:
		reply = pi.MakeFTPReply(502, "Command not implemented")
	}

	// handlers which are still stubs must not send a 000 reply
	if err == nil && reply.Code == 0 {
		reply = pi.MakeFTPReply(502, "Command not implemented")
	}
	return reply, err
}

// handle USER command
func (session *controlSession) UserHandler(args *pi.UserArgs) (pi.FTPReply, error) {
	session.closeFileAccess()
	_, found := session.MockDB[args.Username]
	if !found {
		return constants.NotLoggedInReply, nil
	}
	session.user = args.Username
	return constants.UsernameOkReply, nil
}

// handle PASS command
func (session *controlSession) PassHandler(user string, args *pi.PassArgs) (pi.FTPReply, error) {
	session.closeFileAccess()
	account, found := session.MockDB[user]
	if !found || account.Password != args.Password {
		return constants.NotLoggedInReply, nil
	}
	root, err := os.OpenRoot(account.RootDir)
	if err != nil {
		return constants.NotLoggedInReply, nil
	}
	session.account = &account
	session.root = root
	return constants.UserLoggedInReply, nil
}

func (session *controlSession) closeFileAccess() {
	if session.root != nil {
		session.root.Close()
		session.root = nil
	}
	session.account = nil
	session.user = ""
}

func (session *controlSession) fileAccessReply(upload bool) pi.FTPReply {
	if session.account == nil || session.root == nil || session.Done {
		return constants.NotLoggedInReply
	}
	if upload && !session.account.CanUpload || !upload && !session.account.CanDownload {
		return constants.FileUnavailableReply
	}
	return pi.FTPReply{}
}

// openFile checks permissions before STOR can truncate. The caller closes the file.
func (session *controlSession) openFile(path string, upload bool) (*os.File, error) {
	if reply := session.fileAccessReply(upload); reply.Code != 0 {
		return nil, fs.ErrPermission
	}
	if upload {
		return session.root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	}
	return session.root.Open(path)
}

// handle QUIT command
func (session *controlSession) QuitHandler() (pi.FTPReply, error) {
	session.Done = true
	return constants.QuitConnectionReply, nil
}

// handle PORT command
func (session *controlSession) PortHandler(args *pi.PortArgs) (pi.FTPReply, error) {
	// Read the control peer so PORT cannot direct the server to another host.
	remoteAddr := session.controlConn.RemoteAddr()
	tcpAddr, ok := remoteAddr.(*net.TCPAddr)
	if !ok {
		return pi.FTPReply{}, fmt.Errorf("control connection has a non-TCP remote address: %v", remoteAddr)
	}
	// Only allow the client to request a data connection back to its own IP.
	if tcpAddr.IP.String() != args.Ip.String() {
		return constants.InvalidArgumentsReply, nil
	}

	if args.Port < 1024 {
		return constants.InvalidArgumentsReply, nil
	}

	// Switching to active mode makes any existing passive listener unnecessary.
	if session.dataConnListener != nil {
		if err := session.dataConnListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return pi.FTPReply{}, fmt.Errorf("closing passive data listener: %w", err)
		}
		session.dataConnListener = nil
	}
	// Save the target for RETR/STOR; the actual dial happens when a transfer starts.
	session.acceptedEndpoint = netip.AddrPortFrom(args.Ip, args.Port)
	// Acknowledge PORT now; this command only records the future data endpoint.
	return constants.CommandOkReply, nil
}

// handle Type command
func (session *controlSession) TypeHandler(args *pi.TypeArgs) (pi.FTPReply, error) {
	if args.Code != pi.IMAGE && (args.Code != pi.ASCII || args.Format != pi.NONPRINT) {
		return constants.ParameterNotImplementedReply, nil
	}
	if session.Structure == pi.RECORD && args.Code != pi.ASCII {
		return constants.ParameterNotImplementedReply, nil
	}
	session.Type = args.Code
	return constants.CommandOkReply, nil
}

// handle Mode command
func (session *controlSession) ModeHandler(args *pi.ModeArgs) (pi.FTPReply, error) {
	if args.Code != pi.STREAM {
		return constants.ParameterNotImplementedReply, nil
	}
	session.Mode = args.Code
	return constants.CommandOkReply, nil
}

// handle Structure command
func (session *controlSession) StructureHandler(args *pi.StructureArgs) (pi.FTPReply, error) {
	if args.Code != pi.FILE && args.Code != pi.RECORD {
		return constants.ParameterNotImplementedReply, nil
	}
	if args.Code == pi.RECORD && (session.Type != pi.ASCII || session.Mode != pi.STREAM) {
		return constants.ParameterNotImplementedReply, nil
	}
	session.Structure = args.Code
	return constants.CommandOkReply, nil
}

// handle Retrieve command
func (session *controlSession) RetrieveHandler(args *pi.RetrArgs) (pi.FTPReply, error) {
	if reply := session.fileAccessReply(false); reply.Code != 0 {
		if session.dataConnListener != nil {
			session.dataConnListener.Close()
			session.dataConnListener = nil
		}
		return reply, nil
	}

	var dataConn net.Conn
	var err error
	// switch case for active and passive port
	switch {
	case session.acceptedEndpoint.IsValid():
		// active uses the saved address once, then clears it so each port is single use
		endpoint := session.acceptedEndpoint
		session.acceptedEndpoint = netip.AddrPort{}
		addr := net.JoinHostPort(endpoint.Addr().String(), fmt.Sprintf("%d", endpoint.Port()))
		dataConn, err = net.DialTimeout("tcp4", addr, 5*time.Second)

	case session.dataConnListener != nil:
		listenerWithDeadline, _ := session.dataConnListener.(*net.TCPListener)
		stopListener := context.AfterFunc(session.ctx, func() { listenerWithDeadline.Close() })
		defer stopListener()
		if err := listenerWithDeadline.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			session.dataConnListener.Close()
			session.dataConnListener = nil
			return constants.DataConnectionFailToOpenReply, nil
		}
		dataConn, err = listenerWithDeadline.Accept()

	default:
		return constants.DataConnectionFailToOpenReply, nil
	}
	// if session.dataConnListener == nil {
	// 	return constants.DataConnectionFailToOpenReply,
	// 		constants.ErrDataConnectionNotEstablished
	// }
	if err != nil {
		if session.dataConnListener != nil {
			session.dataConnListener.Close()
			session.dataConnListener = nil
		}
		return constants.DataConnectionFailToOpenReply, nil
	}
	var done chan bool = make(chan bool, 1) // chan that holds one bool to signal job done
	defer func() { <-done }()
	go session.dataSessionHandler(
		dataConn,
		session.dataChan,
		done,
		pi.RETR,
		args.Path,
		session.Type,
		session.Mode,
		session.Structure,
		common.RetrieveHelper,
	)
	// remove reference to dataListener, data session must close and new PASV
	// command must be recv'd to create new data session
	if session.dataConnListener != nil {
		session.dataConnListener.Close()
		session.dataConnListener = nil
	}
	// block until a job status returns
	jobStatus := <-session.dataChan
	// failure to start data connection
	if jobStatus.reply.Code != constants.FileStatusOkReply.Code {
		return jobStatus.reply, nil // we act on errors below, just deal with replies for now
	}
	common.SendReply(session.controlConn, jobStatus.reply) // send intermediate reply, transfer is in progress
	// a second reply will either be a success or a failure for some r
	jobStatus = <-session.dataChan
	return jobStatus.reply, nil
}

// handle Store command
func (session *controlSession) StoreHandler(args *pi.StorArgs) (pi.FTPReply, error) {
	if reply := session.fileAccessReply(true); reply.Code != 0 {
		if session.dataConnListener != nil {
			session.dataConnListener.Close()
			session.dataConnListener = nil
		}
		return reply, nil
	}
	var dataConn net.Conn
	var err error
	// switch case for active and passive port
	switch {
	case session.acceptedEndpoint.IsValid():
		// active uses the saved address once, then clears it so each port is single use
		endpoint := session.acceptedEndpoint
		session.acceptedEndpoint = netip.AddrPort{}
		addr := net.JoinHostPort(endpoint.Addr().String(), fmt.Sprintf("%d", endpoint.Port()))
		dataConn, err = net.DialTimeout("tcp4", addr, 5*time.Second)

	case session.dataConnListener != nil:
		listenerWithDeadline, _ := session.dataConnListener.(*net.TCPListener)
		stopListener := context.AfterFunc(session.ctx, func() { listenerWithDeadline.Close() })
		defer stopListener()
		if err := listenerWithDeadline.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			session.dataConnListener.Close()
			session.dataConnListener = nil
			return constants.DataConnectionFailToOpenReply, nil
		}
		dataConn, err = listenerWithDeadline.Accept()

	default:
		return constants.DataConnectionFailToOpenReply, nil
	}
	if err != nil {
		if session.dataConnListener != nil {
			session.dataConnListener.Close()
			session.dataConnListener = nil
		}
		return constants.DataConnectionFailToOpenReply, nil
	}
	var done chan bool = make(chan bool, 1) // chan that holds one bool to signal job done
	defer func() { <-done }()
	go session.dataSessionHandler(
		dataConn,
		session.dataChan,
		done,
		pi.STOR,
		args.Path,
		session.Type,
		session.Mode,
		session.Structure,
		common.StoreHelper,
	)
	// remove reference to dataListener, data session must close and new PASV
	// command must be recv'd to create new data session
	if session.dataConnListener != nil {
		session.dataConnListener.Close()
		session.dataConnListener = nil
	}
	// block until a job status returns
	jobStatus := <-session.dataChan
	// failure to start data connection
	if jobStatus.reply.Code != constants.FileStatusOkReply.Code {
		return jobStatus.reply, nil // we act on errors below, just deal with replies for now
	}
	common.SendReply(session.controlConn, jobStatus.reply) // send intermediate reply, transfer is in progress
	// a second reply will either be a success or a failure for some r
	jobStatus = <-session.dataChan
	return jobStatus.reply, nil
}

// handle NOOP command
func (session *controlSession) NOOPHandler() (pi.FTPReply, error) {
	return constants.CommandOkReply, nil
}

// handle PASV command
func (session *controlSession) PASVHandler() (pi.FTPReply, error) {
	// PASV replaces any address saved by an earlier PORT
	session.acceptedEndpoint = netip.AddrPort{}
	// create new TCP connection on eph ports
	// NOTE: 0 port lets OS choose a free one
	if session.dataConnListener == nil {
		serverIP := netip.MustParseAddrPort(session.controlConn.LocalAddr().String())
		listener, err := net.Listen("tcp4", serverIP.Addr().String()+":0")
		if err != nil {
			return pi.FTPReply{}, fmt.Errorf("unable to create data connection listener: %v", err)
		}
		session.dataConnListener = listener
	}

	// create a reply and fwd to client before waiting for them to connect
	addr := netip.MustParseAddrPort(session.dataConnListener.Addr().String())
	reply := pi.MakeFTPPasvReply(pi.PortArgs{Ip: addr.Addr(), Port: addr.Port()})

	return reply, nil
}

// File Operation Helper Functions

func mapFileOpsErrorToFTPReply(err error) (pi.FTPReply, error) {
	var reply pi.FTPReply
	var pathErr *fs.PathError
	switch {
	case errors.Is(err, constants.ErrFailedDataConnection):
		reply = constants.DataConnectionFailToOpenReply
	case errors.Is(err, constants.ErrDataConnectionClosed):
		reply = constants.DataConnectionAbortedReply
	case errors.Is(err, constants.ErrDataServerIssue),
		errors.Is(err, errors.ErrUnsupported):
		reply = constants.DataConnectionServerErrorReply
	case errors.Is(err, constants.ErrFileNotFound), errors.Is(err, fs.ErrNotExist),
		errors.Is(err, fs.ErrPermission), errors.Is(err, fs.ErrInvalid),
		errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ENOTDIR),
		errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.ENAMETOOLONG), errors.Is(err, syscall.ELOOP):
		reply = constants.FileUnavailableReply
	case errors.Is(err, constants.ErrPathIsADirectory):
		reply = constants.NotAFileReply
	case errors.As(err, &pathErr):
		reply = constants.DataConnectionServerErrorReply
		// Go 1.25.5's Root containment and empty-path errors have no exported sentinel.
		// Windows codes: invalid name, filename too long, and invalid directory.
		if pathErr.Err.Error() == "path escapes from parent" || pathErr.Err.Error() == "empty path" ||
			(runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(123)) ||
				errors.Is(err, syscall.Errno(206)) || errors.Is(err, syscall.Errno(267)))) {
			reply = constants.FileUnavailableReply
		}
	default:
		return pi.FTPReply{}, fmt.Errorf("dataSessionHandler returned an unregistered error, please add it: %v", err)
	}
	return reply, nil
}

// Create a new thread for handling a data transaction (store/retr)
func (session *controlSession) dataSessionHandler(
	dataConn net.Conn,
	dataChan chan transferJob,
	doneChan chan bool,
	fileOp pi.FTPTokenType,
	path string,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
	dataHandlerFn func(net.Conn, *os.File, pi.TypeCode, pi.ModeCode, pi.StructureCode) error,
) {
	defer func() { doneChan <- true }()
	defer dataConn.Close()
	stop := context.AfterFunc(session.ctx, func() { dataConn.Close() })
	defer stop()

	if (fileType != pi.ASCII && fileType != pi.IMAGE) || fileMode != pi.STREAM ||
		(fileStructure != pi.FILE && (fileStructure != pi.RECORD || fileType != pi.ASCII)) {
		dataChan <- transferJob{fileOp, path, constants.ParameterNotImplementedReply}
		return
	}
	file, err := session.openFile(path, fileOp == pi.STOR)
	if err != nil {
		reply, mapErr := mapFileOpsErrorToFTPReply(err)
		if mapErr != nil {
			reply = constants.DataConnectionServerErrorReply
		}
		dataChan <- transferJob{fileOp, path, reply}
		return
	}
	// setup looks good, send intermediate reply before doing the actual transfer
	dataChan <- transferJob{fileOp, path, constants.FileStatusOkReply}
	// run the file transfer helper function passed
	slogInfoDataSession("file transfer start", dataConn, path, fileOp, 0*time.Millisecond, 0)
	before := time.Now().UTC()
	err = dataHandlerFn(dataConn, file, fileType, fileMode, fileStructure)
	after := time.Now().UTC()
	if err != nil { // error occurred handling file
		reply, err := mapFileOpsErrorToFTPReply(err)
		if err != nil { // this error has no registered supply
			reply = pi.MakeFTPReply(999, fmt.Sprintf("Unrecognized error: %v", err))
		}
		dataChan <- transferJob{fileOp, path, reply}
		return
	}
	info, _ := file.Stat()
	if closeErr := file.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("%w: %w", constants.ErrDataServerIssue, closeErr))
	}
	slogInfoDataSession("file transfer complete", dataConn, path, fileOp, after.Sub(before), info.Size())
	dataChan <- transferJob{fileOp, path, constants.FileTransferSuccessfulReply} // success
	doneChan <- true
}
