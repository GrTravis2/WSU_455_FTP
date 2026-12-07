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
	"net"
	"net/netip"
	"os"
	"os/signal"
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
	}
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
	// send server greeting here to kick off control session (clients are expecting it)
	if err := common.SendReply(session.controlConn, constants.ServiceReadyReply); err != nil {
		fmt.Fprintf(os.Stderr, "Unable to send greeting: %v", err)
		return
	}
	// new session always starts with USER then PASS commands
	reader := bufio.NewReader(session.controlConn)
	authenticated := session.authenticateUser(session.controlConn, reader)
	if !authenticated {
		// sessions terminating dont handle errs, send and return
		common.SendReply(session.controlConn, constants.NotLoggedInReply)
		return
	}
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
			reply, err := session.RouteHandler(&c)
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
	msg, err := reader.ReadString('\n')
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
	userArgs, _ := cmds[0].Args.(pi.UserArgs)
	user := userArgs.Username
	_, found := session.MockDB[user]
	if !found { // user not recognized
		return false
	}
	if err := common.SendReply(conn, constants.UsernameOkReply); err != nil {
		return false
	}
	msg, err = reader.ReadString('\n')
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
		// User changes revoke file access until reauthentication is implemented.
		args, _ := cmd.Args.(pi.UserArgs)
		reply, err = session.UserHandler(&args)
	case pi.PASS:
		session.closeFileAccess()
		reply = pi.MakeFTPReply(530, "Login failed. PASS command must follow a USER command")
		err = nil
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
	// TODO: Reject privileged destination ports to reduce FTP bounce risk.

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
	if session.dataConnListener == nil {
		return constants.DataConnectionFailToOpenReply,
			constants.ErrDataConnectionNotEstablished
	}
	listenerWithDeadline, _ := session.dataConnListener.(*net.TCPListener)
	if err := listenerWithDeadline.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return pi.FTPReply{}, fmt.Errorf("unable to set listener deadline: %v", err)
	}
	dataConn, err := listenerWithDeadline.Accept()
	if err != nil {
		return constants.DataConnectionFailToOpenReply,
			constants.ErrDataConnectionNotEstablished
	}
	var done chan bool = make(chan bool, 1) // chan that holds one bool to signal job done
	go session.dataSessionHandler(
		dataConn,
		session.dataChan,
		done,
		pi.RETR,
		args.Path,
		session.Type,
		session.Mode,
		session.Structure,
		retrieveHelper,
	)
	// remove reference to dataListener, data session must close and new PASV
	// command must be recv'd to create new data session
	session.dataConnListener.Close()
	session.dataConnListener = nil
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
	if session.dataConnListener == nil {
		return constants.DataConnectionFailToOpenReply,
			constants.ErrDataConnectionNotEstablished
	}
	listenerWithDeadline, _ := session.dataConnListener.(*net.TCPListener)
	if err := listenerWithDeadline.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return pi.FTPReply{}, fmt.Errorf("unable to set listener deadline: %v", err)
	}
	dataConn, err := listenerWithDeadline.Accept()
	if err != nil {
		session.dataConnListener.Close()
		session.dataConnListener = nil
		return constants.DataConnectionFailToOpenReply,
			constants.ErrDataConnectionNotEstablished
	}
	var done chan bool = make(chan bool, 1) // chan that holds one bool to signal job done
	go session.dataSessionHandler(
		dataConn,
		session.dataChan,
		done,
		pi.STOR,
		args.Path,
		session.Type,
		session.Mode,
		session.Structure,
		storeHelper,
	)
	// remove reference to dataListener, data session must close and new PASV
	// command must be recv'd to create new data session
	session.dataConnListener.Close()
	session.dataConnListener = nil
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
	defer dataConn.Close()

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
	err = dataHandlerFn(dataConn, file, fileType, fileMode, fileStructure)
	if closeErr := file.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("%w: %w", constants.ErrDataServerIssue, closeErr))
	}
	if err != nil { // error occurred handling file
		reply, err := mapFileOpsErrorToFTPReply(err)
		if err != nil { // this error has no registered supply
			reply = pi.MakeFTPReply(999, fmt.Sprintf("Unrecognized error: %v", err))
		}
		dataChan <- transferJob{fileOp, path, reply}
		return
	}
	dataChan <- transferJob{fileOp, path, constants.FileTransferSuccessfulReply} // success
	doneChan <- true
}

func retrieveHelper(
	conn net.Conn,
	file *os.File,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
) error {
	info, err := file.Stat()
	// without file info the helper can't continue
	if err != nil {
		return constants.ErrDataServerIssue
	}
	// a directory is not a retrievable file
	if info.IsDir() {
		return constants.ErrFileNotFound
	}

	buf := make([]byte, 32*1024) // holds each chunk read from the file
	out := make([]byte, 0, 2*len(buf)+2)
	pendingCR := false // a CR is held until the next byte resolves it (ASCII only)
	// Record files use local lines; \r, \n, and \\ escape payload bytes.
	record := fileStructure == pi.RECORD
	escaped, pendingEOR := false, false
	recordMarker := common.RecordEOF

	for {
		// Read can return data AND an error together, so handle the bytes first
		n, readErr := file.Read(buf)
		chunk := buf[:n]

		if fileType == pi.ASCII {
			out = out[:0] // reuse the output buffer, starting empty
			for _, b := range chunk {
				if record {
					recordMarker = common.RecordEOR | common.RecordEOF
					if pendingEOR {
						out = append(out, common.RecordEscape, common.RecordEOR)
						pendingEOR = false
					}
				}
				// Resolve a CR as either a line ending or a payload byte.
				if pendingCR {
					pendingCR = false
					if b == '\n' {
						if record {
							pendingEOR = true
						} else {
							out = append(out, '\r', '\n')
						}
						continue
					}
					out = append(out, '\r')
					if !record {
						out = append(out, 0)
					}
				}
				if record {
					if escaped {
						escaped = false
						switch b {
						case 'r':
							b = '\r'
						case 'n':
							b = '\n'
						case '\\':
						default:
							return fmt.Errorf("%w: %w", constants.ErrDataServerIssue, common.ErrInvalidRecord)
						}
						out = common.AppendRecordByte(out, b)
						continue
					}
					if b == '\\' {
						escaped = true
						continue
					}
				}
				switch b {
				case '\r':
					pendingCR = true
				case '\n':
					if record {
						pendingEOR = true
					} else {
						out = append(out, '\r', '\n')
					}
				default:
					if record {
						out = common.AppendRecordByte(out, b)
					} else {
						out = append(out, b)
					}
				}
			}
			if readErr == io.EOF && record {
				if escaped {
					return fmt.Errorf("%w: %w", constants.ErrDataServerIssue, io.ErrUnexpectedEOF)
				}
				if pendingCR {
					out = common.AppendRecordByte(out, '\r')
				}
				out = append(out, common.RecordEscape, recordMarker)
			} else if readErr == io.EOF && pendingCR {
				out = append(out, '\r', 0)
				pendingCR = false
			}
			chunk = out // send the converted bytes instead of the raw ones
		}

		if len(chunk) > 0 {
			// renew the write deadline before every write, so only a peer that
			// stops reading times out, not a long transfer
			if derr := conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); derr != nil {
				return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, derr)
			}
			// a write failure or timeout is a network problem
			if n, writeErr := conn.Write(chunk); writeErr != nil || n != len(chunk) {
				if writeErr == nil {
					writeErr = io.ErrShortWrite
				}
				return fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, writeErr)
			}
		}

		// io.EOF means the whole file was sent
		if readErr == io.EOF {
			break
		}
		// any other read error is a disk problem, not a network problem
		if readErr != nil {
			return fmt.Errorf("%w: %w", constants.ErrDataServerIssue, readErr)
		}
	}

	return nil
}

func storeHelper(
	conn net.Conn,
	file *os.File,
	fileType pi.TypeCode,
	fileMode pi.ModeCode,
	fileStructure pi.StructureCode,
) error {
	buf := make([]byte, 32*1024)       // holds each chunk read from the connection
	out := make([]byte, 0, len(buf)+1) // holds the converted chunk (ASCII only)
	pendingCR := false                 // true when the last byte seen was a CR that
	// may be half of a CRLF pair (ASCII only)
	var transferErr error
	var decoder common.RecordDecoder
	record := fileStructure == pi.RECORD
	recordEOF := false

	for {
		// renew the read deadline before every read, so only an uploader
		// that stops sending times out, not a long upload
		if derr := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); derr != nil && !errors.Is(derr, io.ErrClosedPipe) {
			transferErr = fmt.Errorf("%w, %w", constants.ErrDataConnectionClosed, derr)
			break
		}
		// Read can return data AND an error in the same call, so the bytes
		// are handled first and the error is checked after
		n, readErr := conn.Read(buf)
		chunk := buf[:n] // only the bytes actually read

		if fileType == pi.ASCII {
			out = out[:0] // reuse the output buffer, starting empty
			for _, b := range chunk {
				if record {
					data, marker, err := decoder.DecodeByte(b)
					if err != nil {
						transferErr = fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, err)
						break
					}
					if !data {
						if marker&common.RecordEOR != 0 {
							out = append(out, '\n')
						}
						if marker&common.RecordEOF != 0 {
							recordEOF = true
							break
						}
						continue
					}
					switch b {
					case '\r':
						out = append(out, '\\', 'r')
					case '\n':
						out = append(out, '\\', 'n')
					case '\\':
						out = append(out, '\\', '\\')
					default:
						out = append(out, b)
					}
					continue
				}
				// Resolve a CR that may pair with this byte as CRLF or CR NUL.
				if pendingCR {
					pendingCR = false
					switch b {
					case '\n':
						out = append(out, '\n')
						continue
					case 0:
						out = append(out, '\r')
						continue
					default:
						out = append(out, '\r')
					}
				}
				// hold a CR back until the next byte shows what it belongs to
				// (the next byte may be in the next chunk)
				if b == '\r' {
					pendingCR = true
					continue
				}
				out = append(out, b)
			}
			chunk = out // write the converted bytes instead of the raw ones
		}
		if transferErr != nil {
			break
		}
		// write whatever this pass produced; a write failure is a disk
		// problem, not a network problem
		if len(chunk) > 0 {
			if _, writeErr := file.Write(chunk); writeErr != nil {
				transferErr = fmt.Errorf("%w, %w", constants.ErrDataServerIssue, writeErr)
				break
			}
		}

		if recordEOF {
			break
		}
		// io.EOF means the sender closed the connection: in stream mode
		// that is how the end of the file is signalled, so the upload is done
		if readErr == io.EOF {
			if record {
				transferErr = fmt.Errorf("%w: %w", constants.ErrDataConnectionClosed, io.ErrUnexpectedEOF)
			}
			break
		}
		// any other read error (reset, timeout) is a network failure
		if readErr != nil {
			transferErr = fmt.Errorf("%w, %w", constants.ErrDataConnectionClosed, readErr)
			break
		}

	}
	// the stream ended while a CR was still being held back, so it was never
	// followed by an LF; write it out instead of dropping it
	if transferErr == nil && pendingCR {
		if _, writeErr := file.Write([]byte{'\r'}); writeErr != nil {
			transferErr = fmt.Errorf("%w, %w", constants.ErrDataServerIssue, writeErr)
		}
	}

	return transferErr
}

// this is an extra comment so I can have the pull request set up
