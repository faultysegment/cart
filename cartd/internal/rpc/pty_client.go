package rpc

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/creack/pty"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"golang.org/x/sys/unix"
)

// TerminalSize queries f's terminal dimensions, returning (24, 80) when unavailable.
func TerminalSize(f *os.File) (rows, cols uint32) {
	if f != nil {
		if r, c, err := pty.Getsize(f); err == nil && r > 0 && c > 0 {
			return uint32(r), uint32(c)
		}
	}
	return 24, 80
}

// MakeRawTerminal switches fd into POSIX raw terminal mode and returns an idempotent restore function.
// If fd is not a TTY, it returns a no-op restore function and isTTY=false.
func MakeRawTerminal(fd int) (restore func(), isTTY bool) {
	oldState, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return func() {}, false
	}
	raw := *oldState
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &raw); err != nil {
		return func() {}, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unix.IoctlSetTermios(fd, unix.TCSETS, oldState)
		})
	}, true
}

// AttachPTYInteractive attaches stdin/stdout to a cartd PTY session over gRPC AttachPTY,
// managing raw TTY mode, SIGWINCH resize frames, and clean non-leaking stdin cancellation on return.
func AttachPTYInteractive(
	ctx context.Context,
	client cartv1.CartServiceClient,
	sessionID string,
	stdin *os.File,
	stdout io.Writer,
) (int, error) {
	stream, err := client.AttachPTY(ctx)
	if err != nil {
		return 1, fmt.Errorf("attach PTY: %w", err)
	}

	restore := func() {}
	isTTY := false
	if stdin != nil {
		restore, isTTY = MakeRawTerminal(int(stdin.Fd()))
	}
	defer restore()

	var sendMu sync.Mutex
	sendFrame := func(f *cartv1.PTYFrame) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(f)
	}

	initFrame := &cartv1.PTYFrame{SessionId: sessionID}
	if isTTY {
		rows, cols := TerminalSize(stdin)
		initFrame.Resize = &cartv1.PTYResize{Rows: rows, Cols: cols}
	}
	if err := sendFrame(initFrame); err != nil {
		return 1, fmt.Errorf("send attach header: %w", err)
	}

	stopCh := make(chan struct{})
	var bgWG sync.WaitGroup

	if isTTY {
		winchCh := make(chan os.Signal, 2)
		signal.Notify(winchCh, syscall.SIGWINCH)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			defer signal.Stop(winchCh)
			for {
				select {
				case <-winchCh:
					rows, cols := TerminalSize(stdin)
					_ = sendFrame(&cartv1.PTYFrame{
						SessionId: sessionID,
						Resize:    &cartv1.PTYResize{Rows: rows, Cols: cols},
					})
				case <-stopCh:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	var wakeR, wakeW *os.File
	if stdin != nil {
		var pErr error
		wakeR, wakeW, pErr = os.Pipe()
		if pErr == nil {
			bgWG.Add(1)
			go func() {
				defer bgWG.Done()
				buf := make([]byte, 1024)
				pfds := []unix.PollFd{
					{Fd: int32(stdin.Fd()), Events: unix.POLLIN},
					{Fd: int32(wakeR.Fd()), Events: unix.POLLIN},
				}
				for {
					pfds[0].Revents = 0
					pfds[1].Revents = 0
					_, perr := unix.Poll(pfds, -1)
					if perr == unix.EINTR {
						continue
					}
					if perr != nil || pfds[1].Revents != 0 {
						return
					}
					if pfds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
						n, rerr := stdin.Read(buf)
						if n > 0 {
							if serr := sendFrame(&cartv1.PTYFrame{
								SessionId: sessionID,
								Data:      append([]byte(nil), buf[:n]...),
							}); serr != nil {
								return
							}
						}
						if rerr != nil {
							return
						}
					}
				}
			}()
		}
	}

	cleanupBG := func() {
		close(stopCh)
		if wakeW != nil {
			_ = wakeW.Close()
		}
		bgWG.Wait()
		if wakeR != nil {
			_ = wakeR.Close()
		}
		_ = stream.CloseSend()
	}
	defer cleanupBG()

	for {
		frame, rerr := stream.Recv()
		if rerr == io.EOF {
			return 0, nil
		}
		if rerr != nil {
			return 1, fmt.Errorf("pty stream error: %w", rerr)
		}
		if len(frame.GetData()) > 0 && stdout != nil {
			_, _ = stdout.Write(frame.GetData())
		}
		if frame.GetExited() {
			return int(frame.GetExitCode()), nil
		}
	}
}
