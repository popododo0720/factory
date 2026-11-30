package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/popododo0720/factory/proto/api"
)

// Reading a turn's stream (GET /api/v1/turns/{id}/stream, proto/api
// "Records and streams").
// Variables so tests can shorten them.
var (
	// streamIdle: a stream that sends nothing, not even its keepalive
	// (every 15 s), for this long is dropped and dialled again.
	streamIdle = 60 * time.Second
	// The waits between dials: 1 s, doubled up to 15 s, with no limit on
	// tries (a server that is down is waited for, as a runner waits).
	// Back to 1 s after a dial that brought a record.
	streamFirstWait = time.Second
	streamMaxWait   = 15 * time.Second
)

// maxSSELine: the longest line of the stream: one record's data.
const maxSSELine = api.MaxRecordBytes + 1<<20

// errBadStream: the stream sent something that is not the API's (a record
// that is not whole, of another turn, or out of order). Dialling again
// would get it again: it ends the read. It is errNoAnswer too.
var errBadStream = fmt.Errorf("%w (not the API's stream)", errNoAnswer)

// stream reads the records of turn, from its first, and calls each for
// every one, in id order, once. Every record is of agent (or, when it is
// "", of the first record's agent): else errBadStream (review #75 r1). It returns the state of the turn_state done
// record once the stream that carried it ends. A stream that ends or
// breaks before is dialled again with Last-Event-ID (the waits above, each
// told on progress); so is an answer that is not factoryd's (a proxy while
// the server restarts) and unavailable. It ends on any other ErrorResponse
// (a revoked device is 3, an unknown turn 1), on errBadStream, on each's
// error, or with ctx.
func (cl *client) stream(ctx context.Context, turn, agent string, progress io.Writer, each func(api.Record) error) (api.TurnState, error) {
	path := "/api/v1/turns/" + url.PathEscape(turn) + "/stream"
	var last int64 // the last record given to each
	var done *api.TurnState
	wait := streamFirstWait
	for {
		from := last
		err := cl.streamOnce(ctx, path, turn, &last, func(r api.Record) error {
			if agent == "" {
				agent = r.Agent
			}
			if r.Agent != agent {
				return fmt.Errorf("%w: record %d is of agent %q, the turn's is %q", errBadStream, r.ID, r.Agent, agent)
			}
			if r.Type == api.RecordTurnState {
				st, ok := turnState(r)
				switch {
				case r.Source != "server": // only the server writes the state; not given, not passed (review #75 r2, r3)
					return fmt.Errorf("%w: record %d: a turn_state from %q", errBadStream, r.ID, r.Source)
				case !ok:
					return fmt.Errorf("%w: record %d: a turn_state that is not whole", errBadStream, r.ID)
				case done != nil:
					return fmt.Errorf("%w: record %d: a turn_state after the turn was done", errBadStream, r.ID)
				case st.Type == api.TurnDone:
					done = &st
				}
			}
			return each(r)
		})
		switch {
		case ctx.Err() != nil:
			return api.TurnState{}, ctx.Err()
		case err != nil && !redial(err):
			return api.TurnState{}, err
		case done != nil:
			return *done, nil // the stream that had it ended or broke: the turn is over
		case last > from:
			wait = streamFirstWait
		}
		why := "it ended before the turn did"
		if err != nil {
			why = err.Error()
		}
		fmt.Fprintf(progress, "factory: the stream of %s: %s; again in %s\n", turn, why, wait)
		select {
		case <-ctx.Done():
			return api.TurnState{}, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, streamMaxWait)
	}
}

// redial: err is the connection's, not the content's: dialling again may
// read on.
func redial(err error) bool {
	var ae *apiError
	switch {
	case errors.Is(err, errBadStream):
		return false
	case errors.As(err, &ae):
		return ae.Body.Code == api.ErrUnavailable
	}
	return errors.Is(err, errNoAnswer)
}

// streamOnce is one dial: it reads events until the stream ends (nil) or
// breaks, giving each record after *last to each and moving *last.
func (cl *client) streamOnce(ctx context.Context, path, turn string, last *int64, each func(api.Record) error) error {
	if err := cl.loaded(); err != nil {
		return err
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(streamIdle, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(cctx, "GET", cl.c.Server+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if cl.c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cl.c.Token)
	}
	if *last > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(*last, 10))
	}
	hc := *cl.http
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%w: GET %s: %v", errNoAnswer, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return fmt.Errorf("%w: GET %s: %v", errNoAnswer, path, err)
		}
		if resp.StatusCode == http.StatusOK {
			return fmt.Errorf("%w: GET %s: 200 that is not an event stream", errNoAnswer, path)
		}
		return refused(resp, raw, "GET", path)
	}
	br := bufio.NewReaderSize(resp.Body, 64<<10)
	var event, id string
	var data bytes.Buffer
	for {
		line, err := sseLine(br)
		switch {
		case err == io.EOF:
			return nil
		case errors.Is(err, errBadStream):
			return err
		case err != nil:
			return fmt.Errorf("%w: GET %s: %v", errNoAnswer, path, err)
		}
		idle.Reset(streamIdle)
		field, value, _ := strings.Cut(string(line), ":")
		value = strings.TrimPrefix(value, " ")
		switch {
		case len(line) == 0: // the event ends
			if event == "record" {
				if err := record(data.Bytes(), id, turn, last, each); err != nil {
					return err
				}
			}
			event, id = "", ""
			data.Reset()
		case field == "": // a comment: the keepalive
		case field == "event":
			event = value
		case field == "id":
			id = value
		case field == "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			if data.Len() > maxSSELine {
				return fmt.Errorf("%w: an event over %d bytes", errBadStream, maxSSELine)
			}
		}
	}
}

// record takes one record event: whole, of turn, after *last, its event id
// its own.
func record(data []byte, id, turn string, last *int64, each func(api.Record) error) error {
	var r api.Record
	switch {
	case !readAnswer(data, &r) || !turnRecord(r):
		return fmt.Errorf("%w: a record that is not whole, after %d", errBadStream, *last)
	case r.Turn != turn:
		return fmt.Errorf("%w: record %d is of turn %q", errBadStream, r.ID, r.Turn)
	case r.ID <= *last:
		return fmt.Errorf("%w: record %d after %d", errBadStream, r.ID, *last)
	case id != strconv.FormatInt(r.ID, 10):
		return fmt.Errorf("%w: record %d sent as event %q", errBadStream, r.ID, id)
	}
	if err := each(r); err != nil {
		return err
	}
	*last = r.ID
	return nil
}

// sseLine is the next line, without its end (\n, \r\n or \r: SSE takes
// each); io.EOF at the end of the stream.
func sseLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		b, err := br.ReadByte()
		switch {
		case err == io.EOF && len(line) > 0:
			return nil, io.ErrUnexpectedEOF
		case err != nil:
			return nil, err
		case b == '\n':
			return line, nil
		case b == '\r':
			if next, err := br.Peek(1); err == nil && next[0] == '\n' {
				br.ReadByte()
			}
			return line, nil
		}
		if line = append(line, b); len(line) > maxSSELine {
			return nil, fmt.Errorf("%w: a line over %d bytes", errBadStream, maxSSELine) // review #75 r1
		}
	}
}

// turnRecord: a whole record (validRecord) of a turn of an agent.
func turnRecord(r api.Record) bool {
	return validRecord(r) && isID(r.Agent) && r.Turn != ""
}

// turnState reads a turn_state record's state: whole, as readTurn takes
// it.
func turnState(r api.Record) (api.TurnState, bool) {
	var p api.TurnStatePayload
	var keys struct{ State map[string]json.RawMessage }
	if !readAnswer(r.Payload, &p) || json.Unmarshal(r.Payload, &keys) != nil {
		return api.TurnState{}, false
	}
	return p.State, validState(p.State) && stateKeys(p.State.Type, keys.State)
}
