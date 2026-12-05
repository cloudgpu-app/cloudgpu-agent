//go:build unix

package toolkit

import (
	"io/fs"
	"syscall"
)

// owner 返回文件的属主和属组；拿不到时返回 -1。
func owner(fi fs.FileInfo) (int64, int64) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int64(st.Uid), int64(st.Gid)
	}
	return -1, -1
}
