//go:build linux

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"

	"github.com/goalos/goalos/pkg/seccomp"
)

// rawFDReader 纯阻塞 syscall.Read 行读取器——不经过 os.File/bufio/netpoll/fcntl，可在 seccomp 锁定线程使用。
type rawFDReader struct {
	fd      int
	buf     []byte
	scratch []byte
}

func newRawFDReader(fd int) *rawFDReader {
	return &rawFDReader{fd: fd, buf: make([]byte, 0, 4096), scratch: make([]byte, 4096)}
}

func (r *rawFDReader) readLine(maxBytes int) ([]byte, error) {
	for {
		if idx := bytes.IndexByte(r.buf, '\n'); idx >= 0 {
			if idx > maxBytes {
				return nil, fmt.Errorf("line exceeds %d bytes", maxBytes)
			}
			line := append([]byte(nil), r.buf[:idx]...)
			line = bytes.TrimSuffix(line, []byte{'\r'})
			copy(r.buf, r.buf[idx+1:])
			r.buf = r.buf[:len(r.buf)-(idx+1)]
			return line, nil
		}
		if len(r.buf) > maxBytes {
			return nil, fmt.Errorf("line exceeds %d bytes before newline", maxBytes)
		}
		n, err := syscall.Read(r.fd, r.scratch)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			if len(r.buf) == 0 {
				return nil, io.EOF
			}
			// 半行后 EOF 绝不作为完整 JSON 处理；丢弃残半行，后续调用应稳定返回 io.EOF。
			r.buf = r.buf[:0]
			return nil, io.ErrUnexpectedEOF
		}
		r.buf = append(r.buf, r.scratch[:n]...)
	}
}

// rawWriteFull 纯阻塞 syscall.Write 完整写出循环——不经过 os.File/netpoll/fmt。
func rawWriteFull(fd int, b []byte) error {
	for len(b) > 0 {
		n, err := syscall.Write(fd, b)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// clearNonblockRaw 在 seccomp Apply 之前用原生 fcntl 清除 fd 的 O_NONBLOCK（Apply 后 fcntl 不在白名单）。
func clearNonblockRaw(fd int) error {
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(syscall.F_GETFL), 0)
	if errno != 0 {
		return fmt.Errorf("fcntl F_GETFL fd=%d: %v", fd, errno)
	}
	_, _, errno = syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(syscall.F_SETFL), uintptr(flags)&^uintptr(syscall.O_NONBLOCK))
	if errno != 0 {
		return fmt.Errorf("fcntl F_SETFL clear O_NONBLOCK fd=%d: %v", fd, errno)
	}
	return nil
}

// runFrontend Linux 前端：锁定单一 OS 线程 -> 引导（先拉起 worker、清 O_NONBLOCK、后 Apply）-> 纯阻塞 raw read/write。
func runFrontend() {
	runtime.LockOSThread() // 全程持锁不 Unlock；退出走 syscall.Exit（无 defer/无 netpoll 收尾）。
	r0 := newRawFDReader(0)

	// 启动即清 stdin/stdout O_NONBLOCK（Apply 前必须全部清完）。
	for _, fd := range []int{0, 1} {
		if err := clearNonblockRaw(fd); err != nil {
			_ = rawWriteFull(2, []byte("[plugin-shell] pre-apply clear stdin/stdout O_NONBLOCK failed\n"))
			syscall.Exit(1)
		}
	}

	tr := frontendTransport{
		readDaemonLine: r0.readLine,
		writeDaemon:    func(b []byte) error { return rawWriteFull(1, b) },
		exitProcess:    func(code int) { syscall.Exit(code) },
		applySeccomp:   func(p *seccomp.Profile) error { return seccomp.Apply(p) },
	}
	core := &frontendCore{tr: tr}

	first, err := r0.readLine(1024 * 1024)
	if err != nil {
		syscall.Exit(1)
	}
	bootstrapFrontend(core, first, func() (workerAttachments, error) {
		wcmd, wStdin, wStdout, serr := spawnWorkerProcess()
		if serr != nil {
			return workerAttachments{}, serr
		}
		inFile, ok1 := wStdin.(*os.File)
		outFile, ok2 := wStdout.(*os.File)
		if !ok1 || !ok2 {
			return workerAttachments{}, fmt.Errorf("worker pipe is not *os.File")
		}
		wInFd := int(inFile.Fd())
		wOutFd := int(outFile.Fd())
		// Apply 前清除全部管道 fd（daemon stdin/stdout + worker stdin/stdout）的 O_NONBLOCK。
		for _, fd := range []int{0, 1, wInFd, wOutFd} {
			if err := clearNonblockRaw(fd); err != nil {
				return workerAttachments{}, fmt.Errorf("clear O_NONBLOCK fd=%d: %w", fd, err)
			}
		}
		rw := newRawFDReader(wOutFd)
		return workerAttachments{
			writeWorker:    func(b []byte) error { return rawWriteFull(wInFd, b) },
			readWorkerLine: rw.readLine,
			closeWorker: func() {
				if err := syscall.Close(wInFd); err != nil && err != syscall.EBADF {
					_ = rawWriteFull(2, []byte("[plugin-shell] close worker pipe fd failed\n"))
				}
			},
			keepAlive: func() {
				runtime.KeepAlive(inFile)
				runtime.KeepAlive(outFile)
				runtime.KeepAlive(wcmd)
			},
		}, nil
	})
}
