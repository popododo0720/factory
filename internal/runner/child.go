//go:build unix

package runner

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/popododo0720/factory/proto/adapter"
)

// waitDelay bounds Wait after the adapter exits: a process outside its group
// that still holds stderr cannot keep it from being reaped.
const waitDelay = 2 * time.Second

// child is one start of the adapter process.
type child struct {
	cmd   *exec.Cmd
	lines chan line     // stdout, one line each; closed at EOF, after a broken line, or after kill
	gone  chan struct{} // closed once the process is reaped and its group killed
	in    chan []byte   // commands for stdin; closed to close stdin
	once  sync.Once
	exit  error // the process's exit, once gone is closed
}

// line is one stdout line and when the runner read it, or why stdout broke.
type line struct {
	raw []byte
	at  time.Time
	err error
}

// startChild starts the adapter with the runner's environment, with
// FACTORY_BLOB_DIR set to blobDir, and working directory. Its stdout is read line by line, at most adapter.MaxLineBytes
// each; stderr goes to the runner's log. Stdin is written by a goroutine of
// its own, so an adapter that does not read cannot block the runner.
func startChild(argv []string, workDir, blobDir, credFile string, stderr io.Writer) (*child, error) {
	if len(argv) == 0 {
		return nil, errors.New("no adapter command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	env := os.Environ()
	if blobDir != "" {
		env = append(env, adapter.EnvBlobDir+"="+blobDir) // the last of a name wins
	}
	if credFile != "" {
		env = append(env, adapter.EnvCredentialFile+"="+credFile)
	}
	cmd.Env = env
	cmd.Stderr = stderr
	cmd.WaitDelay = waitDelay
	setProcessGroup(cmd)
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = outW
	stdin, err := cmd.StdinPipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		outR.Close()
		outW.Close()
		return nil, err
	}
	outW.Close()
	c := &child{cmd: cmd, lines: make(chan line, 16), gone: make(chan struct{}), in: make(chan []byte, 16)}
	go c.read(outR)
	go func() {
		c.exit = cmd.Wait()
		killTree(cmd) // a harness process left holding stdout would keep it open
		close(c.gone)
	}()
	go func() {
		for b := range c.in {
			if _, err := stdin.Write(b); err != nil {
				break
			}
		}
		stdin.Close()
		for range c.in {
		}
	}()
	return c, nil
}

func (c *child) read(r *os.File) {
	defer close(c.lines)
	defer r.Close()
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		b, err := readLine(br)
		if err == io.EOF {
			return
		}
		if err != nil {
			c.lines <- line{err: err}
			return
		}
		c.lines <- line{raw: b, at: time.Now().UTC()}
	}
}

// readLine reads one line without its newline. A line longer than
// adapter.MaxLineBytes, or bytes at EOF without a newline, are errors.
func readLine(br *bufio.Reader) ([]byte, error) {
	var b []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(b)+len(chunk) > adapter.MaxLineBytes+1 {
			return nil, fmt.Errorf("a line longer than %d bytes", adapter.MaxLineBytes)
		}
		b = append(b, chunk...)
		switch {
		case err == nil:
			return b[:len(b)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF && len(b) > 0:
			return nil, errors.New("output ended without a newline")
		default:
			return nil, err
		}
	}
}

// send queues one command for stdin. The runner sends at most a turn and its
// abort before the turn ends, so the queue never fills; a stdin that broke is
// drained.
func (c *child) send(cmd adapter.Command) {
	b, _ := json.Marshal(cmd)
	c.in <- append(b, '\n')
}

// closeStdin asks the adapter to exit (SPEC §1). Nothing is sent after it.
func (c *child) closeStdin() { c.once.Do(func() { close(c.in) }) }

func (c *child) kill() { killTree(c.cmd) }

// reap closes stdin, gives the adapter d to exit, kills its group if it has
// not, and returns once the process is reaped. What it still prints is read
// into nothing. Every child the runner starts ends here or in discard.
func (c *child) reap(d time.Duration) {
	c.closeStdin()
	go func() {
		for range c.lines {
		}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-c.gone:
		return
	case <-t.C:
	}
	c.kill()
	<-c.gone
}

// discard kills the adapter now and returns once it is reaped.
func (c *child) discard() { c.reap(0) }
