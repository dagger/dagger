package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/net/http2"
	"golang.org/x/sys/windows"
)

type listener struct{ Address, Port uint32 }

// A single connection carries the command's permitted services and console.
// Cua can reach this listener from its offline container via the guest agent.
func connectHost(ctx context.Context, listeners []listener) (*http2.ClientConn, error) {
	l, err := net.Listen("tcp4", "127.0.0.1:44983")
	if err != nil {
		return nil, err
	}
	defer l.Close()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(30 * time.Second))
	conn, err := l.Accept()
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { conn.Close() })
	var ping [4]byte
	if _, err := io.ReadFull(conn, ping[:]); err != nil || string(ping[:]) != "PING" {
		return nil, errors.New("VM relay handshake failed")
	}
	if _, err := io.WriteString(conn, "DGVM"); err != nil {
		return nil, err
	}
	client, err := (&http2.Transport{}).NewClientConn(conn)
	if err != nil {
		return nil, err
	}
	if err := client.Ping(ctx); err != nil {
		return nil, err
	}
	for i, service := range listeners {
		addr := fmt.Sprintf("127.77.0.%d:%d", service.Address, service.Port)
		if service.Address == 0 {
			addr = "127.0.0.1:0"
		}
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			return nil, err
		}
		if service.Address == 0 {
			if err := os.Setenv("DAGGER_SESSION_PORT", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)); err != nil {
				ln.Close()
				return nil, err
			}
		}
		context.AfterFunc(ctx, func() { ln.Close() })
		go func() {
			for {
				local, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer local.Close()
					req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://engine/"+strconv.Itoa(i), io.NopCloser(local))
					if err != nil {
						return
					}
					resp, err := client.RoundTrip(req)
					if err != nil {
						return
					}
					defer resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						_, _ = io.Copy(local, resp.Body)
					}
				}()
			}
		}()
	}
	return client, nil
}

// Use the current account and a Windows pseudoconsole. The elevated guest
// agent never runs an interactive shell on behalf of a standard user.
func terminal(ctx context.Context, client *http2.ClientConn, args []string) error {
	in, keyboard, err := os.Pipe()
	if err != nil {
		return err
	}
	defer in.Close()
	defer keyboard.Close()
	screen, out, err := os.Pipe()
	if err != nil {
		return err
	}
	defer screen.Close()
	defer out.Close()
	var console windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: 120, Y: 30}, windows.Handle(in.Fd()), windows.Handle(out.Fd()), 0, &console); err != nil {
		return err
	}
	defer func() {
		if console != 0 {
			windows.ClosePseudoConsole(console)
		}
	}()
	in.Close()
	out.Close()
	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return err
	}
	defer attrs.Delete()
	// UpdateProcThreadAttribute takes the HPCON value itself for this attribute.
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&console)), unsafe.Sizeof(console)); err != nil {
		return err
	}
	var info windows.StartupInfoEx
	info.Cb = uint32(unsafe.Sizeof(info))
	info.ProcThreadAttributeList = attrs.List()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	application, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	line, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{exe, "console"}, args...)))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://engine/terminal", screen)
	if err != nil {
		return err
	}
	resp, err := client.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("terminal unavailable")
	}
	stopResizing := watchSize(ctx, client, console)
	defer stopResizing()
	var proc windows.ProcessInformation
	if err := windows.CreateProcess(application, line, nil, nil, false, windows.EXTENDED_STARTUPINFO_PRESENT, nil, nil, &info.StartupInfo, &proc); err != nil {
		return err
	}
	windows.CloseHandle(proc.Thread)
	defer windows.CloseHandle(proc.Process)
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(keyboard, resp.Body)
		keyboard.Close()
		drained <- err
	}()
	stop := context.AfterFunc(ctx, func() { _ = windows.TerminateProcess(proc.Process, 1) })
	defer stop()
	if _, err := windows.WaitForSingleObject(proc.Process, windows.INFINITE); err != nil {
		return err
	}
	stopResizing()
	// ConHost paints asynchronously. Closing the console on the process
	// exit signal can discard the final screen update for a short command.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(150 * time.Millisecond):
	}
	windows.ClosePseudoConsole(console)
	console = 0
	// The engine acknowledges the last console bytes by closing the response.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-drained:
		if err != nil {
			return err
		}
	case <-time.After(10 * time.Second):
		return errors.New("terminal output was not acknowledged")
	}
	var code uint32
	if err := windows.GetExitCodeProcess(proc.Process, &code); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("terminal exited with code %d", code)
	}
	return nil
}

// Stop the resize reader before releasing the console handle.
func watchSize(ctx context.Context, client *http2.ClientConn, console windows.Handle) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://engine/resize", nil)
		if err != nil {
			return
		}
		resp, err := client.RoundTrip(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		dec := json.NewDecoder(resp.Body)
		var size [2]int16
		for dec.Decode(&size) == nil {
			if size[0] > 0 && size[1] > 0 {
				_ = windows.ResizePseudoConsole(console, windows.Coord{X: size[0], Y: size[1]})
			}
		}
	}()
	return func() { cancel(); <-done }
}

// Start-Process redirects the supervisor's standard handles to files. Reopen
// the pseudoconsole inside the attached process before running the user command.
func runConsole(args []string) error {
	if len(args) == 0 {
		return errors.New("missing terminal command")
	}
	in, err := os.OpenFile(`CONIN$`, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(`CONOUT$`, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, out
	return cmd.Run()
}
