package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Single-instance lock and activation channel. The first GUI/tray process
// creates a named pipe locked to administrators and LocalSystem with
// FILE_FLAG_FIRST_PIPE_INSTANCE; later launches of the same Windows session
// connect to it, grant foreground activation to the primary process and send
// a small JSON command. No window title/class lookup or polling is used, so
// the primary is found even when hidden in the tray, minimized, showing the
// pairing dialog, still starting up, or when an Explorer window has the same
// name.
const (
	instancePipePrefix = `\\.\pipe\YehOpenCodeVoice-GUI-`
	instancePipeSDDL   = `D:P(A;;GA;;;SY)(A;;GA;;;BA)`
)

type instanceCommand struct {
	Cmd  string   `json:"cmd"`
	Args []string `json:"args,omitempty"`
}

type instanceServer struct {
	pipe windows.Handle
	name string
	done chan struct{}

	mu      sync.Mutex
	handler func(instanceCommand)
	pending []instanceCommand
	closed  bool
}

func instancePipeName() string {
	sid := uint32(0)
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sid); err != nil {
		sid = 0
	}
	return fmt.Sprintf("%s%d", instancePipePrefix, sid)
}

func createInstancePipe(name string) (*instanceServer, error) {
	sd, err := windows.SecurityDescriptorFromString(instancePipeSDDL)
	if err != nil {
		return nil, err
	}
	sa := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateNamedPipe(
		namep,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		windows.PIPE_UNLIMITED_INSTANCES,
		4096, 4096, 0, &sa)
	if err != nil {
		return nil, err
	}
	return &instanceServer{pipe: h, name: name, done: make(chan struct{})}, nil
}

// acquireSingleInstance returns (server, true) when this process is the
// primary instance. Otherwise it forwards a command to the running primary
// and returns (nil, false). If the primary exits while forwarding is being
// retried, the loop attempts to become the primary.
func acquireSingleInstance(startHidden bool) (*instanceServer, bool) {
	name := instancePipeName()
	args := append([]string(nil), os.Args[1:]...)
	cmd := instanceCommand{Cmd: "show", Args: args}
	if startHidden {
		cmd.Cmd = "tray"
	}

	deadline := time.Now().Add(6 * time.Second)
	for {
		srv, err := createInstancePipe(name)
		if err == nil {
			go srv.serve()
			return srv, true
		}
		if ferr := forwardToPrimary(name, cmd); ferr == nil {
			return nil, false
		}
		if time.Now().After(deadline) {
			return nil, false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *instanceServer) serve() {
	defer close(s.done)
	for {
		s.mu.Lock()
		pipe := s.pipe
		closed := s.closed
		s.mu.Unlock()
		if closed || pipe == 0 {
			return
		}
		err := windows.ConnectNamedPipe(pipe, nil)
		if err != nil {
			// ERROR_PIPE_CONNECTED means the client connected before
			// ConnectNamedPipe was called. ERROR_NO_DATA / PIPELISTENING can
			// happen when a previous client disconnected quickly.
			if errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
				// connected
			} else if errors.Is(err, windows.ERROR_NO_DATA) ||
				errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
				errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
				_ = windows.DisconnectNamedPipe(pipe)
				continue
			} else {
				return
			}
		}
		cmd, ok := readInstanceCommand(pipe)
		if ok {
			s.dispatch(cmd)
			_ = writePipeBytes(pipe, []byte("{\"ok\":true}\n"))
		}
		_ = windows.FlushFileBuffers(pipe)
		_ = windows.DisconnectNamedPipe(pipe)
	}
}

func (s *instanceServer) dispatch(cmd instanceCommand) {
	s.mu.Lock()
	handler := s.handler
	if handler == nil {
		if len(s.pending) < 16 {
			s.pending = append(s.pending, cmd)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	handler(cmd)
}

func (s *instanceServer) onCommand(handler func(instanceCommand)) {
	s.mu.Lock()
	s.handler = handler
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	if handler != nil {
		for _, cmd := range pending {
			handler(cmd)
		}
	}
}

func (s *instanceServer) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	pipe := s.pipe
	s.pipe = 0
	done := s.done
	s.mu.Unlock()

	if pipe == 0 {
		return
	}

	// CloseHandle on a synchronous named pipe blocks in the kernel while
	// another thread is waiting in ConnectNamedPipe (or ReadFile/WriteFile)
	// on the same handle. Cancel the pending I/O and wait briefly for the
	// serve goroutine to leave before closing the handle. If it still does
	// not finish, skip CloseHandle: this only runs during process shutdown,
	// and Windows releases the handle when the process exits.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_ = windows.CancelIoEx(pipe, nil)
		if done == nil {
			_ = windows.CloseHandle(pipe)
			return
		}
		select {
		case <-done:
			_ = windows.CloseHandle(pipe)
			return
		default:
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func forwardToPrimary(name string, cmd instanceCommand) error {
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	var h windows.Handle
	deadline := time.Now().Add(3 * time.Second)
	for {
		h, err = windows.CreateFile(namep, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer windows.CloseHandle(h)

	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(h, &pid); err == nil && pid != 0 {
		allowSetForegroundWindow(pid)
	}
	data, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := writePipeBytes(h, data); err != nil {
		return err
	}
	buf := make([]byte, 128)
	var n uint32
	if err := windows.ReadFile(h, buf, &n, nil); err != nil {
		return err
	}
	if n == 0 || !bytes.Contains(buf[:n], []byte(`"ok":true`)) {
		return errors.New("primary instance did not acknowledge the command")
	}
	return nil
}

func readInstanceCommand(h windows.Handle) (instanceCommand, bool) {
	var buf []byte
	tmp := make([]byte, 512)
	for len(buf) < 8192 {
		var n uint32
		err := windows.ReadFile(h, tmp, &n, nil)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if idx := bytes.IndexByte(buf, '\n'); idx >= 0 {
				buf = buf[:idx]
				break
			}
		}
		if err != nil {
			if errors.Is(err, windows.ERROR_MORE_DATA) && n > 0 {
				continue
			}
			if len(buf) == 0 {
				return instanceCommand{}, false
			}
			break
		}
		if n == 0 {
			break
		}
	}
	buf = bytes.TrimSpace(buf)
	if len(buf) == 0 {
		return instanceCommand{}, false
	}
	var cmd instanceCommand
	if err := json.Unmarshal(buf, &cmd); err != nil {
		return instanceCommand{}, false
	}
	return cmd, true
}

func writePipeBytes(h windows.Handle, data []byte) error {
	for len(data) > 0 {
		var n uint32
		err := windows.WriteFile(h, data, &n, nil)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			if errors.Is(err, windows.ERROR_MORE_DATA) && n > 0 {
				continue
			}
			return err
		}
		if n == 0 {
			return errors.New("short pipe write")
		}
	}
	return nil
}
