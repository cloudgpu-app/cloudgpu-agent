//go:build !unix

package toolkit

import "io/fs"

// owner 在非 unix 系统上拿不到属主（agent 只在 macOS / Linux 上运行，这里只为能编译）。
func owner(fs.FileInfo) (int64, int64) { return -1, -1 }
