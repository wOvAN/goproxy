// Copyright 2019 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !linux && !freebsd && !netbsd && !openbsd && !dragonfly && !darwin && !windows

package main

import (
	"io/fs"
	"time"
)

// atime reports no access time on platforms without a platform implementation.
func atime(fs.FileInfo) (time.Time, bool) { return time.Time{}, false }
