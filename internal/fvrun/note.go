//go:build linux && !mips && !mipsle && !mips64 && !mips64le

// note.go: the kept stream (-tail) and the transcript line (-note), the
// parts of fvrun that come after everything of CMD has ended (Shared
// fv-foreground sketch/fvrun.go: keep, show, writeNote). It is of the
// "rest" zone: what it may use is restUses.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
)

// lastBytes: at most this much of the last line goes into the transcript
// line, its end (fv's own lines are cut to 400 bytes too).
const lastBytes = 400

// oTmpfile: open(2)'s O_TMPFILE without its O_DIRECTORY (__O_TMPFILE, the
// same on every Linux this builds for; O_DIRECTORY is not, so it is
// syscall's). The syscall package does not name it for every GOARCH.
const oTmpfile = 0o20000000

// keep opens the file for the -tail stream in DIR/tmp with no name at all
// (O_TMPFILE, Linux 3.11): there is never anything on disk to be left,
// however fvrun ends (review #122 r1: a name made and then removed was left
// by a KILL between the two). A filesystem that cannot (EOPNOTSUPP) is a
// run CMD does not run in: 125. No pipe and no copying goroutine: nothing to
// drain, nothing that blocks while CMD runs.
func keep(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir+"/tmp", 0o700); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(dir+"/tmp", syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_DIRECTORY|oTmpfile, 0o600)
	if err != nil {
		return nil, fmt.Errorf("the kept stream's file in %s/tmp (O_TMPFILE): %v", dir, err)
	}
	return os.NewFile(uintptr(fd), "kept"), nil
}

// record: what fvrun does once everything of CMD has ended, with the code it
// exits with (main.go's run, right after end). The kept stream is shown,
// then the transcript line is written. The run's lock is still held (its
// descriptor is never closed): `fv down` cannot come between CMD's end and
// the line.
func record(o options, p *plan, code int) {
	last := ""
	if p.kept != nil {
		to := os.Stderr
		if o.tail == "stdout" {
			to = os.Stdout
		}
		last = show(p.kept, to)
	}
	if o.note != "" {
		writeNote(o.runDir, o.note, code, last)
	}
}

// show copies kept to fvrun's own stream, byte for byte, and returns its
// last line that is not empty, at most lastBytes of its end, without its
// "\n" or "\r\n". It goes back over the line ends at the end however many
// there are (review #95 r1: 5017 of them hid the line before them), CR LF
// ones too (review #126 r1: "last\r\n\r\n" gave a lone "\r"); a line of
// nothing but CRs is empty. Of the line it finds, only the CR of its CR LF
// goes: a CR with no LF after it, or one more before the CR LF, is the
// line's (review #127 r1: "last\r" and "last\r\r\n" lost theirs). A write
// that fails (the stream is closed) is dropped: SIGPIPE does not end fvrun
// (main), and the line is still written.
func show(kept, to *os.File) (lastLine string) {
	size, _ := kept.Seek(0, io.SeekEnd)
	n := size
	b := make([]byte, 4096)
	for n > 0 {
		k := min(n, int64(len(b)))
		kept.ReadAt(b[:k], n-k)
		if i := len(strings.TrimRight(string(b[:k]), "\r\n")); i > 0 {
			n += int64(i) - k
			break
		}
		n -= k
	}
	if n > 0 {
		// n is just after the line's last byte that is no CR or LF; the CRs
		// after it are the line's up to its LF, but for the one right before
		// it, and all of them when no LF comes.
		end := size
		for m := n; m < size; {
			k, _ := kept.ReadAt(b, m)
			i := 0
			for i < k && b[i] == '\r' {
				i++
			}
			if i < k { // b[i] is the line's LF
				end = max(n, m+int64(i)-1)
				break
			}
			if k == 0 {
				break
			}
			m += int64(k)
		}
		k := min(end, lastBytes)
		kept.ReadAt(b[:k], end-k)
		lastLine = string(b[:k])
		lastLine = lastLine[strings.LastIndexByte(lastLine, '\n')+1:]
	}
	kept.Seek(0, io.SeekStart)
	io.Copy(to, kept)
	return lastLine
}

// oneLine: a line break in the note or the last line is written as \n or
// \r, so a command is one line of the transcript whatever its arguments
// (review #122 r1: fv puts a command's arguments in its note, and a message
// may have lines; a CR LF output leaves a \r on the last line).
var oneLine = strings.NewReplacer("\n", `\n`, "\r", `\r`)

// writeNote appends "- STAMP NOTE -> exit CODE[: LAST LINE]" and a newline
// to DIR/evidence/transcript.md: the line fv's cmd_cli and cmd_adapter_test
// write on main, one line (oneLine). One write of the whole line, O_APPEND.
func writeNote(dir, note string, code int, lastLine string) {
	note = oneLine.Replace(note)
	if lastLine != "" {
		lastLine = ": " + oneLine.Replace(lastLine)
	}
	line := fmt.Sprintf("- %s %s -> exit %d%s\n", time.Now().UTC().Format("2006-01-02T15:04:05Z"), note, code, lastLine)
	err := os.MkdirAll(dir+"/evidence", 0o755)
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(dir+"/evidence/transcript.md", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_, err = f.WriteString(line)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "fvrun: the transcript line was not written: %v\n", err)
	}
}
