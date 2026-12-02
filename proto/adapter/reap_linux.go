package adapter

import (
	"syscall"
	"unsafe"
)

const pPID = 1 // waitid's idtype for one pid

// leaderExited waits until the process pid has exited and is not yet
// reaped (waitid, WNOWAIT): as a zombie it still holds its number, so its
// group can be signalled safely. false if that cannot be waited for.
func leaderExited(pid int) bool {
	var info [128]byte // siginfo_t; not read
	for {
		_, _, en := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if en != syscall.EINTR {
			return en == 0
		}
	}
}
