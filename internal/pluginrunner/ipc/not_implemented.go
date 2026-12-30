package ipc

import "errors"

// ErrNotImplemented 是尚未落地传输后端的统一 fail-closed 错误。
var ErrNotImplemented = errors.New("ipc: not implemented (skeleton stage)")
