//go:build unix

package runner

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/popododo0720/factory/internal/runnerwire"
)

// spool is the disk state of one pod run: the records the server has not
// acked, and what the run knows about its turns. One writer (the turn loop);
// the link reads and reports acks. Everything a method returns from is on
// disk: file fsync, and directory fsync where a name was added or removed.
//
//	SpoolDir/
//	    .factory-spool  the runner owns SpoolDir (ownRoot)
//	SpoolDir/<pod run>/
//	    spool         names the pod run: this is a spool (makeSpool, isSpool)
//	    lock          flock, held for the life of the process
//	    turns.log     JSON lines, appended:
//	                    {"turn":"tu_1"}              received
//	                    {"turn":"tu_1","stop":true}  told to stop
//	                    {"turn":"tu_1","end":57}     its turn_end is record 57
//	    rec/<seq>     one record: the runnerwire.FromRunner message as sent,
//	                  then, when its line names blobs, a newline and their
//	                  names, space-separated: what the link uploads first.
//	                  seq as 20 digits. Written as tmp/<seq>, then renamed.
//	    tmp/          emptied at open
//	    blob/<sha256> a blob a record names, not uploaded yet: kept in tmp/
//	                  (KeepBlob) and moved here by the Append of its record.
//	                  The link uploads the ones its record lists before it
//	                  sends the record and deletes them after: "the file is
//	                  there" is the whole upload state, also across a
//	                  restart. A crash between the move and the record
//	                  leaves a blob no record names; it is never sent
//
// A spool made before blob/ (ensureBlobDir) sends its records as they were
// spooled: a blob_file reference in one not sent yet goes unrewritten. Give
// a runner that is upgraded past blobs a new pod run when its spool still
// has records to send.
//
// Two rules carry the design:
//
//   - turns.log before the thing it describes. "received" is on disk before
//     the adapter gets the turn; "end":N is on disk before rec/N. A crash
//     between leaves a turn that Unended reports, and finishing it uses the
//     seq already noted, so a turn never gets two turn_end records.
//   - the newest record file is never deleted, acked or not. So the highest
//     seq this run ever used is always on disk, with no counter file, and an
//     "end":N whose record is missing can only be N = last+1.
//
// turns.log is never cut: a "turn T" can arrive again after T ended and was
// acked. One short line per event.
type spool struct {
	mu          sync.Mutex
	podRun      string
	root, dir   string // SpoolDir, SpoolDir/<pod run>
	lock, turns *os.File
	marks       map[string]*turnMark
	order       []string
	first, last int64         // seqs on disk; 0, 0 for none
	grew        chan struct{} // closed at the next record
	pending     string        // a turn whose noted end (last+1) has no record yet
}

// turnMark is what turns.log says about one turn.
type turnMark struct {
	Turn string `json:"turn"`
	Stop bool   `json:"stop,omitempty"`
	End  int64  `json:"end,omitempty"` // 0: none noted
}

// The marks of ownership. SpoolDir is the runner's alone: it holds rootMark,
// or is empty or missing when the first runner opens it. Each spool holds
// runMark, whose content names its pod run. Nothing without them is
// written to, emptied or deleted, and no symlink is followed at or below
// SpoolDir.
const (
	rootMark = ".factory-spool"
	runMark  = "spool"
)

func runMarkText(podRun string) []byte {
	return []byte("factory-runner spool of pod run " + podRun + "\n")
}

// openSpool creates or opens dir/<podRun>/ and takes its lock; a lock held by
// another process is an error (two runners on one spool). A last line of
// turns.log without its newline is cut off. It never deletes anything
// outside dir/<podRun>/. Spools of other pod runs stay: a runner cannot
// know that their run has ended (another agent may share SpoolDir, and the
// server limits runs per agent), so it leaves them, and never sends them.
func openSpool(dir, podRun string, logger *log.Logger) (*spool, error) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	dir = filepath.Clean(dir) // "link/" would let Lstat follow the link
	if err := ownRoot(dir); err != nil {
		return nil, err
	}
	d := filepath.Join(dir, podRun)
	if _, err := os.Lstat(d); errors.Is(err, os.ErrNotExist) {
		err = makeSpool(dir, podRun)
		if err != nil {
			return nil, fmt.Errorf("spool %s: %w", d, err)
		}
	} else if err != nil {
		return nil, err
	}
	if !isSpool(d, podRun) {
		return nil, fmt.Errorf("spool %s is not a runner's spool (no %s for this pod run, or a symlink); delete or move it", d, runMark)
	}
	lock, err := takeLock(d)
	if err != nil {
		return nil, err
	}
	made, err := ensureBlobDir(d)
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("spool %s: %w", d, err)
	}
	s := &spool{podRun: podRun, root: dir, dir: d, lock: lock, marks: map[string]*turnMark{}, grew: make(chan struct{})}
	if err := s.load(); err != nil {
		s.close()
		return nil, fmt.Errorf("spool %s: %w", d, err)
	}
	if made && s.last > 0 {
		logger.Printf("spool %s was made before blob uploads: its records are sent as they were spooled, blob_file references unrewritten", d)
	}
	return s, nil
}

// ownRoot makes sure dir is the runner's: a directory, not a symlink,
// holding rootMark. A missing or empty one gets the mark; anything else is
// refused.
func ownRoot(dir string) error {
	if err := mkdirSynced(dir); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("SpoolDir %s is not a directory (symlinks are not followed): %v", dir, err)
	}
	mark := filepath.Join(dir, rootMark)
	// marked: the mark is there. Another runner may make it at any moment
	// (two pod runs on a new SpoolDir), so ask again before refusing.
	marked := func() (bool, error) {
		fi, err := os.Lstat(mark)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err == nil && !fi.Mode().IsRegular() {
			err = fmt.Errorf("SpoolDir %s: %s is not a file", dir, rootMark)
		}
		return err == nil, err
	}
	refused := fmt.Errorf("SpoolDir %s holds files and no %s: it is not the runner's; give the runner a directory of its own", dir, rootMark)
	if ok, err := marked(); ok || err != nil {
		return err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(ents) > 0 {
		if ok, err := marked(); ok || err != nil {
			return err
		}
		return refused
	}
	f, err := os.OpenFile(mark, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, os.ErrExist) { // another runner was first
		if ok, err := marked(); ok || err != nil {
			return err
		}
		return refused
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString("factory-runner: the spools of pod runs\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return syncDir(dir)
}

// mkdirSynced makes p and any missing parent, and syncs each parent that got
// a new name.
func mkdirSynced(p string) error {
	if _, err := os.Lstat(p); err == nil {
		return nil
	}
	parent := filepath.Dir(p)
	if parent != p {
		if err := mkdirSynced(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return syncDir(parent)
}

// makeSpool makes dir/<podRun>/ whole or not at all: built under a name no
// id has, synced, then renamed into place.
func makeSpool(dir, podRun string) error {
	tmp, err := os.MkdirTemp(dir, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp) // gone after the rename
	for _, sub := range []string{"rec", "tmp", "blob"} {
		if err := os.Mkdir(filepath.Join(tmp, sub), 0o700); err != nil {
			return err
		}
	}
	for name, b := range map[string][]byte{runMark: runMarkText(podRun), "lock": nil, "turns.log": nil} {
		if err := writeSynced(filepath.Join(tmp, name), b); err != nil {
			return err
		}
	}
	if err := syncDir(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, podRun)); err != nil {
		return err
	}
	return syncDir(dir)
}

// ensureBlobDir makes d/blob in a spool made before blobs (made), and
// refuses one that is not a directory (a symlink is not followed). d is
// synced either way: a runner that stopped between the Mkdir and the sync
// left a blob/ that is there but not yet durable.
func ensureBlobDir(d string) (made bool, err error) {
	p := filepath.Join(d, "blob")
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.Mkdir(p, 0o700); err != nil {
			return false, err
		}
		made = true
	case err != nil:
		return false, err
	case !fi.IsDir():
		return false, errors.New("blob is not a directory")
	}
	return made, syncDir(d)
}

// takeLock flocks d/lock, which must exist and not be a symlink.
func takeLock(d string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(d, "lock"), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("spool %s is in use by another runner: %w", d, err)
	}
	return f, nil
}

// isSpool: d is a directory, not a symlink, made by makeSpool for podRun.
func isSpool(d, podRun string) bool {
	if fi, err := os.Lstat(d); err != nil || !fi.IsDir() {
		return false
	}
	for name, dir := range map[string]bool{runMark: false, "lock": false, "turns.log": false, "rec": true, "tmp": true} {
		fi, err := os.Lstat(filepath.Join(d, name))
		if err != nil || fi.IsDir() != dir || (!dir && !fi.Mode().IsRegular()) {
			return false
		}
	}
	b, err := os.ReadFile(filepath.Join(d, runMark))
	return err == nil && bytes.Equal(b, runMarkText(podRun))
}

// recRange counts the record files in dir and returns their seq range.
// Anything in rec/ but regular files named as a seq is an error: a symlink
// is not followed, so no record is read from outside the spool.
func recRange(dir string) (n int, first, last int64, err error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, e := range ents {
		seq, perr := strconv.ParseInt(e.Name(), 10, 64)
		if perr != nil || seq < 1 || e.Name() != recName(seq) || !e.Type().IsRegular() {
			return 0, 0, 0, fmt.Errorf("rec/%s is not a record file", e.Name())
		}
		if n == 0 || seq < first {
			first = seq
		}
		last = max(last, seq)
		n++
	}
	return n, first, last, nil
}

func (s *spool) load() error {
	tmp := filepath.Join(s.dir, "tmp")
	ents, err := os.ReadDir(tmp)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if err := os.Remove(filepath.Join(tmp, e.Name())); err != nil {
			return err
		}
	}
	n, first, last, err := recRange(filepath.Join(s.dir, "rec"))
	if err != nil {
		return err
	}
	if n > 0 && int64(n) != last-first+1 {
		return fmt.Errorf("rec/ has %d records for seq %d..%d", n, first, last)
	}
	s.first, s.last = first, last

	s.turns, err = os.OpenFile(filepath.Join(s.dir, "turns.log"), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	r := bufio.NewReader(s.turns)
	var off int64
	for {
		b, err := r.ReadBytes('\n')
		if err == io.EOF {
			if len(b) > 0 { // a write that did not finish; nothing acted on it
				if err := s.turns.Truncate(off); err != nil {
					return err
				}
			}
			break
		}
		if err != nil {
			return err
		}
		var m turnMark
		if err := json.Unmarshal(b, &m); err != nil || m.Turn == "" {
			return fmt.Errorf("turns.log at byte %d: not a turn mark", off)
		}
		s.merge(m)
		off += int64(len(b))
	}
	for _, m := range s.marks {
		if m.End > s.last {
			if m.End != s.last+1 || s.pending != "" {
				return fmt.Errorf("turns.log notes end %d for %s, the records end at %d", m.End, m.Turn, s.last)
			}
			s.pending = m.Turn
		}
	}
	_, err = s.turns.Seek(off, io.SeekStart)
	return err
}

func (s *spool) merge(m turnMark) {
	cur := s.marks[m.Turn]
	if cur == nil {
		cur = &turnMark{Turn: m.Turn}
		s.marks[m.Turn] = cur
		s.order = append(s.order, m.Turn)
	}
	cur.Stop = cur.Stop || m.Stop
	if m.End != 0 {
		cur.End = m.End
	}
}

// note appends one turn mark and syncs it. On failure the file is cut back,
// so a half-written line never stands in front of the next one.
func (s *spool) note(m turnMark) error {
	b, _ := json.Marshal(m)
	off, _ := s.turns.Seek(0, io.SeekCurrent)
	_, err := s.turns.Write(append(b, '\n'))
	if err == nil {
		err = s.turns.Sync()
	}
	if err != nil {
		s.turns.Truncate(off)
		s.turns.Seek(off, io.SeekStart)
		return fmt.Errorf("spool: %w", err)
	}
	s.merge(m)
	if m.End > s.last {
		s.pending = m.Turn
	}
	return nil
}

// Bounds returns the lowest and highest seq on disk, 0 and 0 for none.
func (s *spool) Bounds() (first, last int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.first, s.last
}

// Received and Stop append to turns.log. Saying the same thing twice is fine.
// Stop of a turn not received yet is one mark that says both, so no crash can
// leave it received without the stop.
func (s *spool) Received(turn string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.note(turnMark{Turn: turn})
}

func (s *spool) Stop(turn string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.note(turnMark{Turn: turn, Stop: true})
}

// Turn reports a turn of this pod run; ok is false for one never received.
func (s *spool) Turn(turn string) (m turnMark, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.marks[turn]; p != nil {
		return *p, true
	}
	return turnMark{}, false
}

// Unended lists the turns a restart has to finish: received with no end
// noted, or an end noted whose record is not on disk (End > last). That one
// (there can be only one, at last+1) comes first: finish it before any other
// record takes its seq.
func (s *spool) Unended() []turnMark {
	s.mu.Lock()
	defer s.mu.Unlock()
	var noted, open []turnMark
	for _, t := range s.order {
		switch m := s.marks[t]; {
		case m.End > s.last:
			noted = append(noted, *m)
		case m.End == 0:
			open = append(open, *m)
		}
	}
	return append(noted, open...)
}

// Append stores one line as the next record, after it has moved the blobs
// the line names into blob/ (rename, fsync of blob/). line is the adapter's
// bytes without the newline, its references rewritten.
func (s *spool) Append(at time.Time, line []byte, blobs ...keptBlob) (seq int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != "" {
		return 0, fmt.Errorf("spool: the turn_end of %s must be written first", s.pending)
	}
	if len(blobs) > 0 {
		dir := filepath.Join(s.dir, "blob")
		for _, b := range blobs {
			if err := os.Rename(b.tmp, filepath.Join(dir, b.name)); err != nil {
				return 0, fmt.Errorf("spool: %w", err)
			}
		}
		if err := syncDir(dir); err != nil {
			return 0, fmt.Errorf("spool: %w", err)
		}
	}
	var names []string
	for _, b := range blobs {
		if !slices.Contains(names, b.name) {
			names = append(names, b.name)
		}
	}
	seq = s.last + 1
	return seq, s.put(seq, at, line, names...)
}

// End stores turn's turn_end: the "end" line in turns.log, then the record.
// If turns.log already has an end for turn, it writes the record with that
// seq when it is missing and does nothing otherwise.
func (s *spool) End(turn string, at time.Time, line []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.marks[turn]; m != nil && m.End != 0 {
		if m.End <= s.last {
			return nil
		}
		return s.put(m.End, at, line) // = last+1: nothing is written between the note and the record
	}
	if s.pending != "" {
		return fmt.Errorf("spool: the turn_end of %s must be written first", s.pending)
	}
	seq := s.last + 1
	if err := s.note(turnMark{Turn: turn, End: seq}); err != nil {
		return err
	}
	return s.put(seq, at, line)
}

// put writes record seq, which must be last+1, with the names of the blobs
// it needs uploaded first: tmp/<seq>, fsync, rename into rec/, fsync rec/.
func (s *spool) put(seq int64, at time.Time, line []byte, blobs ...string) error {
	if seq != s.last+1 {
		return fmt.Errorf("spool: record %d after %d", seq, s.last)
	}
	msg, err := encode(runnerwire.FromRunner{PodRun: s.podRun, Seq: seq, At: at, Event: line})
	if err != nil {
		return fmt.Errorf("spool: record %d: %w", seq, err)
	}
	if len(blobs) > 0 { // the message is one JSON line: no newline in it
		msg = append(append(msg, '\n'), strings.Join(blobs, " ")...)
	}
	name := recName(seq)
	tmp := filepath.Join(s.dir, "tmp", name)
	err = writeSynced(tmp, msg)
	if err == nil {
		err = os.Rename(tmp, filepath.Join(s.dir, "rec", name))
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("spool: %w", err)
	}
	if err := syncDir(filepath.Join(s.dir, "rec")); err != nil {
		return fmt.Errorf("spool: %w", err)
	}
	if s.first == 0 {
		s.first = seq
	}
	s.last = seq
	s.pending = ""
	close(s.grew)
	s.grew = make(chan struct{})
	return nil
}

func recName(seq int64) string { return fmt.Sprintf("%020d", seq) }

func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// syncDir fsyncs directory d. A var for the tests.
var syncDir = func(d string) error {
	f, err := os.Open(d)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// errBlobTooBig: KeepBlob read more than max bytes.
var errBlobTooBig = errors.New("spool: the blob is too big")

// keptBlob is a copy KeepBlob made in tmp/, for the Append of the record
// that names it. One that is not appended is deleted by Discard, or at the
// next open with the rest of tmp/.
type keptBlob struct {
	tmp  string // tmp/blob-*
	name string // the sha256 of the bytes
	n    int64
}

// KeepBlob copies r, at most max bytes, into a file in tmp/ while it hashes
// it, and fsyncs that file. The copy is the runner's: what the adapter does
// to its own file afterwards changes nothing. Append moves it into
// blob/<sha256>, replacing one already there with the same bytes.
func (s *spool) KeepBlob(r io.Reader, max int64) (keptBlob, error) {
	f, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "blob-*")
	if err != nil {
		return keptBlob{}, fmt.Errorf("spool: %w", err)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, max+1))
	if err == nil && n > max {
		err = errBlobTooBig
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return keptBlob{}, err
	}
	return keptBlob{tmp: f.Name(), name: hex.EncodeToString(h.Sum(nil)), n: n}, nil
}

// Discard deletes the copies of a line that was not appended. Those of one
// that was are gone from tmp/ already.
func (s *spool) Discard(blobs []keptBlob) {
	for _, b := range blobs {
		os.Remove(b.tmp)
	}
}

// OpenBlob opens blob name for its upload, not following a symlink. An
// error wrapping os.ErrNotExist: it is not in blob/ (uploaded already).
func (s *spool) OpenBlob(name string) (*os.File, error) {
	return os.OpenFile(filepath.Join(s.dir, "blob", name), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}

// Uploaded deletes blob name: the server has it. No fsync: a delete lost in
// a crash only means one more upload of bytes the server already has.
func (s *spool) Uploaded(name string) error {
	if err := os.Remove(filepath.Join(s.dir, "blob", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("spool: %w", err)
	}
	return nil
}

func isSHA256(name string) bool {
	b, err := hex.DecodeString(name)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == name
}

// Message returns the wire message of record seq and the blobs it needs
// uploaded first. ok is false when the spool has no such record (not yet,
// or not any more).
func (s *spool) Message(seq int64) (msg []byte, blobs []string, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first == 0 || seq < s.first || seq > s.last {
		return nil, nil, false, nil
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "rec", recName(seq)), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, false, fmt.Errorf("spool: %w", err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, nil, false, fmt.Errorf("spool: record %d is not a regular file", seq)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, false, fmt.Errorf("spool: %w", err)
	}
	msg, list, _ := bytes.Cut(b, []byte("\n"))
	if len(list) > 0 {
		blobs = strings.Split(string(list), " ")
		for _, name := range blobs {
			if !isSHA256(name) {
				return nil, nil, false, fmt.Errorf("spool: record %d: its blob list is not sha256 names", seq)
			}
		}
	}
	return msg, blobs, true, nil
}

// Acked deletes the records up to seq, except the newest.
func (s *spool) Acked(seq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	for s.first != 0 && s.first <= min(seq, s.last-1) {
		if err := os.Remove(filepath.Join(s.dir, "rec", recName(s.first))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("spool: %w", err)
		}
		s.first++
		removed = true
	}
	if removed {
		if err := syncDir(filepath.Join(s.dir, "rec")); err != nil {
			return fmt.Errorf("spool: %w", err)
		}
	}
	return nil
}

// Wait returns a channel that is closed at the next Append or End.
func (s *spool) Wait() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grew
}

func (s *spool) close() {
	if s.turns != nil {
		s.turns.Close()
	}
	s.lock.Close() // releases the flock
}

// encode writes a message as the gateway reads it, with the line's "<", ">"
// and "&" as the adapter wrote them (json.Marshal would escape them).
func encode(m runnerwire.FromRunner) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
