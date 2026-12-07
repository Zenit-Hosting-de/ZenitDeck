//go:build linux

package metrics

import "golang.org/x/sys/unix"

func systemStatfs(path string) (FSStat, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return FSStat{}, err
	}
	bs := uint64(st.Frsize)
	if bs == 0 {
		bs = uint64(st.Bsize)
	}
	return FSStat{
		TotalBytes:  st.Blocks * bs,
		FreeBytes:   st.Bfree * bs,
		InodesTotal: st.Files,
		InodesFree:  st.Ffree,
	}, nil
}
