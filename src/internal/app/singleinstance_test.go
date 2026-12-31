package app

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestInstanceServerCloseCancelsPendingConnect(t *testing.T) {
	name := fmt.Sprintf("%stest-%d-%d", instancePipePrefix, os.Getpid(), time.Now().UnixNano())
	srv, err := createInstancePipe(name)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Skipf("cannot create test named pipe without administrator access: %v", err)
		}
		t.Fatalf("createInstancePipe: %v", err)
	}
	go srv.serve()
	time.Sleep(50 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		srv.close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("instanceServer.close blocked with a pending ConnectNamedPipe")
	}
}
