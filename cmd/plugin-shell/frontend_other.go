//go:build !linux

package main

import (
	"bufio"
	"io"
	"os"
	"runtime"
	"sync"

	"github.com/goalos/goalos/pkg/seccomp"
)

func writeFullIO(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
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

// runFrontend 非 Linux 前端（Windows WinAC / darwin seatbelt 内）：
// 与 Linux 共用 bootstrapFrontend（worker 先于 Apply 拉起、Apply 失败 fail-closed 退出）与 frontendCore 状态机。
func runFrontend() {
	br := bufio.NewReaderSize(os.Stdin, 32*1024)
	tr := frontendTransport{
		readDaemonLine: func(maxBytes int) ([]byte, error) { return readStreamLine(br, maxBytes) },
		writeDaemon:    func(b []byte) error { return writeFullIO(os.Stdout, b) },
		exitProcess:    func(code int) { os.Exit(code) },
		applySeccomp:   func(p *seccomp.Profile) error { return seccomp.Apply(p) },
	}
	core := &frontendCore{tr: tr}

	first, err := core.tr.readDaemonLine(1024 * 1024)
	if err != nil {
		os.Exit(1)
	}
	bootstrapFrontend(core, first, func() (workerAttachments, error) {
		wcmd, wIn, wOut, serr := spawnWorkerProcess()
		if serr != nil {
			return workerAttachments{}, serr
		}
		wbr := bufio.NewReaderSize(wOut, 32*1024)
		var closeOnce sync.Once
		return workerAttachments{
			writeWorker:    func(b []byte) error { return writeFullIO(wIn, b) },
			readWorkerLine: func(maxBytes int) ([]byte, error) { return readStreamLine(wbr, maxBytes) },
			closeWorker: func() {
				closeOnce.Do(func() {
					if cerr := wIn.Close(); cerr != nil {
						_, _ = os.Stderr.WriteString("[plugin-shell] worker stdin close warning: " + cerr.Error() + "\n")
					}
				})
			},
			keepAlive: func() {
				runtime.KeepAlive(wcmd)
				runtime.KeepAlive(wIn)
				runtime.KeepAlive(wOut)
			},
		}, nil
	})
}
