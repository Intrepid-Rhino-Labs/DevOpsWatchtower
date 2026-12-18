//go:build linux

package collect

import "syscall"

func statfs(path string) (FSStat, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return FSStat{}, err
	}
	// Block counts are in fragment-size units; f_bsize is only the preferred IO size.
	bs := uint64(st.Frsize)
	if bs == 0 {
		bs = uint64(st.Bsize)
	}
	return FSStat{
		Size: st.Blocks * bs, Free: st.Bfree * bs, Avail: st.Bavail * bs,
		Files: st.Files, FilesFree: st.Ffree,
	}, nil
}

// Supported says whether this build collects anything.
const Supported = true
