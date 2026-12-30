package sandbox

import "errors"

// ErrNotImplemented 是零生产引用骨架后端的统一 fail-closed 错误（R-1468/R-1473）。
var ErrNotImplemented = errors.New("sandbox: not implemented (skeleton stage)")
