//go:build linux

package adapter_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"unsafe"

	"github.com/popododo0720/factory/proto/adapter"
)

// Review #136 r1: Stop closed while the first adapter process ends its last
// turn. No second adapter starts, and the run returns (it started one, and
// its cleanup of the first process then panicked on the second's nil).
func TestStopBeforeTheSecondProcess(t *testing.T) {
	t.Parallel()
	bin, fd := watched(t)
	stop := make(chan struct{})
	var once sync.Once
	opt := testOptions(t)
	opt.Stop = stop
	opt.Log = stopAt{testLog{t}, func(line string) {
		if strings.HasPrefix(line, "< ") && strings.Contains(line, `"turn_end"`) && strings.Contains(line, `"turn-3.`) {
			once.Do(func() { close(stop) })
		}
	}}
	vs := adapter.Conformance([]string{bin}, opt)
	select {
	case <-stop:
	default:
		t.Fatalf("no turn-3 turn_end came: the test did not stop the run (violations: %v)", vs)
	}
	if n := opens(t, fd); n != 1 {
		t.Errorf("%d adapter processes started, want 1", n)
	}
}

// Review #136 r2: Stop closed while the second process's start is being
// prepared (its pipes made): it does not start. Not parallel: the hook is
// the package's.
func TestStopWhileTheSecondStartIsPrepared(t *testing.T) {
	bin, fd := watched(t)
	stop := make(chan struct{})
	prepared := 0
	defer adapter.SetStartHook(func(s <-chan struct{}) {
		if s != stop {
			return
		}
		if prepared++; prepared == 2 {
			close(stop)
		}
	})()
	opt := testOptions(t)
	opt.Stop = stop
	vs := adapter.Conformance([]string{bin}, opt)
	if prepared != 2 {
		t.Fatalf("%d starts were prepared, want 2: the test did not stop the run (violations: %v)", prepared, vs)
	}
	if n := opens(t, fd); n != 1 {
		t.Errorf("%d adapter processes started, want 1", n)
	}
}

// watched is a private copy of the fake adapter, and an inotify descriptor
// that counts the kernel's opens of it for exec: a start the run kills at
// once still counts. cp makes the copy: this process never execs a file it
// opened to write, which another goroutine's fork may hold open for a while
// ("text file busy", holder design 10).
func watched(t *testing.T) (string, int) {
	bin := filepath.Join(t.TempDir(), "fakeadapter")
	if out, err := exec.Command("cp", fakeBin, bin).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v\n%s", err, out)
	}
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	// The closes keep two opens apart: inotify merges equal events in a row.
	if _, err := syscall.InotifyAddWatch(fd, bin, syscall.IN_OPEN|syscall.IN_CLOSE_NOWRITE); err != nil {
		t.Fatal(err)
	}
	return bin, fd
}

// opens counts the IN_OPEN events queued on the inotify fd.
func opens(t *testing.T, fd int) int {
	var buf [64 * (syscall.SizeofInotifyEvent + syscall.NAME_MAX + 1)]byte
	n := 0
	for {
		k, err := syscall.Read(fd, buf[:])
		if err == syscall.EAGAIN {
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		for off := 0; off < k; {
			e := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
			if e.Mask&syscall.IN_OPEN != 0 {
				n++
			}
			off += syscall.SizeofInotifyEvent + int(e.Len)
		}
	}
}

// stopAt is a transcript writer that also hands each line to see.
type stopAt struct {
	testLog
	see func(string)
}

func (s stopAt) Write(p []byte) (int, error) {
	s.see(string(p))
	return s.testLog.Write(p)
}
