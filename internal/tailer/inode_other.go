//go:build !unix

package tailer

import "os"

func fileInode(_ os.FileInfo) uint64 {
	return 0
}
