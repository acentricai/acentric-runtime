package daemon

import "golang.org/x/sys/unix"

// bootMillis is when this machine started, in milliseconds since the epoch.
func bootMillis() int64 {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return 0
	}
	return tv.Sec*1000 + int64(tv.Usec)/1000
}
