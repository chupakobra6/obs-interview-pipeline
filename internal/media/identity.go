package media

import (
	"fmt"
	"os"
	"syscall"
)

type FileIdentity struct {
	Device             uint64 `json:"device"`
	Inode              uint64 `json:"inode"`
	SizeBytes          int64  `json:"size_bytes"`
	ModifiedAtUnixNano int64  `json:"modified_at_unix_nano"`
}

func IdentifyFile(info os.FileInfo) (FileIdentity, error) {
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return FileIdentity{}, fmt.Errorf("source identity requires a non-empty regular file")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileIdentity{}, fmt.Errorf("source identity is unavailable")
	}
	return FileIdentity{
		Device: uint64(stat.Dev), Inode: uint64(stat.Ino), SizeBytes: info.Size(),
		ModifiedAtUnixNano: info.ModTime().UnixNano(),
	}, nil
}

func InspectFileIdentity(path string) (FileIdentity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return FileIdentity{}, fmt.Errorf("stat source identity: %w", err)
	}
	return IdentifyFile(info)
}
