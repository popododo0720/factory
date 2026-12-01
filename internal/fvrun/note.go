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
	"time"
)

// lastBytes: at most this much of the last line goes into the transcript
// line, its end (fv's own lines are cut to 400 bytes too).
const lastBytes = 400

// keep makes the file for the -tail stream in DIR/tmp and removes its name
// at once: nothing is left on disk however fvrun ends. No pipe and no
// copying goroutine: nothing to drain, nothing that blocks while CMD runs.
func keep(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir+"/tmp", 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir+"/tmp", "fg.")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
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

// show copies kept to fvrun's own stream and returns its last line that is
// not empty, at most lastBytes of its end, without its "\n". It goes back
// over the newlines at the end however many there are (review #95 r1: 5017
// of them hid the line before them). A write that fails (the stream is
// closed) is dropped: SIGPIPE does not end fvrun (main), and the line is
// still written.
func show(kept, to *os.File) (lastLine string) {
	n, _ := kept.Seek(0, io.SeekEnd)
	b := make([]byte, 4096)
	for n > 0 {
		k := min(n, int64(len(b)))
		kept.ReadAt(b[:k], n-k)
		if i := len(strings.TrimRight(string(b[:k]), "\n")); i > 0 {
			n += int64(i) - k
			break
		}
		n -= k
	}
	if n > 0 {
		k := min(n, lastBytes)
		kept.ReadAt(b[:k], n-k)
		lastLine = string(b[:k])
		lastLine = lastLine[strings.LastIndexByte(lastLine, '\n')+1:]
	}
	kept.Seek(0, io.SeekStart)
	io.Copy(to, kept)
	return lastLine
}

// writeNote appends "- STAMP NOTE -> exit CODE[: LAST LINE]" and a newline
// to DIR/evidence/transcript.md: the line fv's cmd_cli and cmd_adapter_test
// write on main. One write of the whole line, O_APPEND.
func writeNote(dir, note string, code int, lastLine string) {
	if lastLine != "" {
		lastLine = ": " + lastLine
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
