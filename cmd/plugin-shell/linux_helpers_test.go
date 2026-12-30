//go:build linux

package main

import (
	"fmt"
	"io"
	"syscall"
	"testing"
)

// TestParseUIDMapRangeLength — layer: unit, lane: routine。
func TestParseUIDMapRangeLength(t *testing.T) {
	v, err := parseUIDMapRangeLength("      1000       1000          1\n")
	if err != nil || v != 1 {
		t.Fatalf("uid_map 解析失败: v=%d err=%v", v, err)
	}
	v2, err := parseUIDMapRangeLength("0 0 4294967295\n")
	if err != nil || v2 != 4294967295 {
		t.Fatalf("宿主全范围 uid_map 解析失败: v=%d err=%v", v2, err)
	}
	if _, err := parseUIDMapRangeLength("bad line\n"); err == nil {
		t.Fatal("畸形 uid_map 未报错")
	}
}

// TestSandboxAttestation_LinuxNonBwrapRefused — layer: contract, lane: routine。
func TestSandboxAttestation_LinuxNonBwrapRefused(t *testing.T) {
	t.Setenv("GOALOS_PLUGIN_SANDBOX", "")
	_, ok, _ := sandboxAttestation()
	if ok {
		t.Fatal("无 bwrap 沙箱标记时不应通过沙箱自证（裸跑防线）")
	}
}

// TestRawFDReaderAndClearNonblock_PipeIO — layer: unit, lane: routine（匿名 Unix 管道，零外部进程/零管理员）。
func TestRawFDReaderAndClearNonblock_PipeIO(t *testing.T) {
	p := []int{0, 0}
	if err := syscall.Pipe(p); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(p[0])
	defer syscall.Close(p[1])

	if err := clearNonblockRaw(p[0]); err != nil {
		t.Fatalf("clearNonblockRaw read fd: %v", err)
	}
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(p[0]), uintptr(syscall.F_GETFL), 0)
	if errno != 0 || flags&syscall.O_NONBLOCK != 0 {
		t.Fatalf("O_NONBLOCK 未清除: flags=0x%x errno=%v", flags, errno)
	}

	payload := "line-one\nline two  spaced\npartial"
	if n, err := syscall.Write(p[1], []byte(payload)); err != nil || n != len(payload) {
		t.Fatalf("写管道失败: n=%d err=%v", n, err)
	}
	if err := syscall.Close(p[1]); err != nil {
		t.Fatal(err)
	}
	r := newRawFDReader(p[0])
	l1, err := r.readLine(1024)
	if err != nil || string(l1) != "line-one" {
		t.Fatalf("第一行读取失败: %q err=%v", l1, err)
	}
	l2, err := r.readLine(1024)
	if err != nil || string(l2) != "line two  spaced" {
		t.Fatalf("第二行读取失败（双空格保留）: %q err=%v", l2, err)
	}
	// 半行后 EOF 必须返回 ErrUnexpectedEOF，绝不返回可执行半行。
	if _, err := r.readLine(1024); err != io.ErrUnexpectedEOF {
		t.Fatalf("半行 EOF 应返回 ErrUnexpectedEOF: %v", err)
	}
	if _, err := r.readLine(1024); err != io.EOF {
		t.Fatalf("空缓冲 EOF 应返回 io.EOF: %v", err)
	}

	// rawWriteFull 全量写循环验证。
	p2 := []int{0, 0}
	if err := syscall.Pipe(p2); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(p2[0])
	defer syscall.Close(p2[1])
	msg := []byte(fmt.Sprintf("payload-%d", 12345))
	if err := rawWriteFull(p2[1], msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	nr, err := syscall.Read(p2[0], got)
	if err != nil || nr != len(msg) || string(got) != string(msg) {
		t.Fatalf("rawWriteFull 读回不符: %q err=%v", got[:nr], err)
	}
}
