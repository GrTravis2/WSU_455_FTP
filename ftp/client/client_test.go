package client

import (
	"fmt"
	"net"
	"os"
	"testing"
	"time"
	"wsu455ftp/ftp/constants"
	"wsu455ftp/ftp/server"
)

const DUMMY_IP string = "127.0.0.1"
const DUMMPY_PORT string = "4567"

func startServer(t *testing.T, serverIP string, serverPort string) {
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
		err = client.Retrieve(tc.fileName)
		if err != nil {
			t.Fatalf("%s case: Retrieve failed: %v", tc.caseName, err)
		}
	}
	err = client.Quit()
	if err != nil {
		t.Fatalf("error quitting control session: %v", err)
	}
}
