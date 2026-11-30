package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/popododo0720/factory/proto/api"
)

// stamp is how the CLI prints a time: UTC, RFC 3339, milliseconds.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

// connect <url> [--code C] [--name N] [--allow-http] [--json]
//
// Trades the code for a device token (POST /pair, no token) and saves the
// connection, over the one there was, only once the answer is a whole
// device and a token. Without --code it reads one line from stdin. The
// token is never printed.
func connect(ctx context.Context, e env, _ *client, args []string) error {
	fs, asJSON := flags("connect")
	code := fs.String("code", "", "the pairing code (default: read a line from stdin)")
	name := fs.String("name", "", "this device's name (default: <host name> cli)")
	allowHTTP := fs.Bool("allow-http", false, "take a plain http address of another machine")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	server, err := checkServerURL(pos[0], *allowHTTP)
	if err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *code == "" {
		if *code, err = readCode(e); err != nil {
			return err
		}
	}
	if *name == "" {
		*name = defaultName()
	}
	cl := &client{c: conn{Server: server}, http: e.http}
	var p api.Paired
	err = cl.call(ctx, "POST", "/api/v1/pair", api.PairRequest{Code: *code, Name: *name}, http.StatusCreated, &p,
		func() bool { return validPaired(p) })
	if mayHaveHappened(err) {
		// Not safe to repeat: the server may have used the code and made a
		// device whose token nobody got.
		return fmt.Errorf("%w\n%s", err, pairUnknown)
	}
	if err != nil {
		return err
	}
	if err := saveConn(e, conn{Server: server, Token: p.Token, Device: p.Device.ID, Name: p.Device.Name}); err != nil {
		return fmt.Errorf("paired as %s, but the connection was not saved (%v): revoke %s from another device and connect again", p.Device.ID, err, p.Device.ID)
	}
	if *asJSON {
		return printJSON(e.stdout, p.Device)
	}
	_, err = fmt.Fprintf(e.stdout, "connected to %s as %s (%s)\n", server, p.Device.ID, p.Device.Name)
	return err
}

// pairUnknown is what connect adds when it cannot tell whether the pairing
// happened.
const pairUnknown = `factory: the code may be used up, and the server may now have a device whose token nobody holds.
factory: connect again with a new code (factory device pair on a paired device, or factoryd pair on the server);
factory: then factory device ls shows every device: revoke by its id one you do not use.`

// readCode reads one line from stdin, asking for it when stdin is a
// terminal.
func readCode(e env) (string, error) {
	if f, ok := e.stdin.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprint(e.stderr, "pairing code: ") // a terminal: someone types it
		}
	}
	line, err := bufio.NewReader(e.stdin).ReadString('\n')
	if code := strings.TrimSpace(line); code != "" {
		return code, nil
	}
	if err == nil || err == io.EOF {
		return "", fmt.Errorf("%w: no pairing code", errUsage)
	}
	return "", fmt.Errorf("%w: no pairing code (%v)", errUsage, err)
}

// defaultName: "<host name> cli", within the API's 64 characters.
func defaultName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "cli"
	}
	if r := []rune(h); len(r) > 60 {
		h = string(r[:60])
	}
	return h + " cli"
}

func noArgs(name string, args []string) (bool, error) {
	fs, asJSON := flags(name)
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 0)
	}
	return *asJSON, err
}

// device pair [--json]: a code for the next device, as `factoryd pair`
// prints it. Run again (after a 4 too), it makes another code; one whose
// answer was lost stays good until it expires.
func devicePair(ctx context.Context, e env, cl *client, args []string) error {
	asJSON, err := noArgs("device pair", args)
	if err != nil {
		return err
	}
	var p api.Pairing
	if err := cl.call(ctx, "POST", "/api/v1/pairings", nil, http.StatusCreated, &p,
		func() bool { return validPairing(p) }); err != nil {
		return err
	}
	if asJSON {
		return printJSON(e.stdout, p)
	}
	out := fmt.Sprintf("code:    %s\nexpires: %s\n", p.Code, stamp(p.ExpiresAt))
	if p.Link != "" {
		out += fmt.Sprintf("link:    %s\n", p.Link)
	}
	_, err = io.WriteString(e.stdout, out)
	return err
}

// device ls [--json]: every device, revoked ones too, oldest first.
func deviceList(ctx context.Context, e env, cl *client, args []string) error {
	asJSON, err := noArgs("device ls", args)
	if err != nil {
		return err
	}
	var l api.DeviceList
	if err := cl.call(ctx, "GET", "/api/v1/devices", nil, http.StatusOK, &l, func() bool { return validDeviceList(l) }); err != nil {
		return err
	}
	if asJSON {
		return printJSON(e.stdout, l)
	}
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tCREATED\tLAST SEEN\tSTATE")
	for _, d := range l.Devices {
		state := ""
		switch {
		case d.RevokedAt != nil:
			state = "revoked " + stamp(*d.RevokedAt)
		case d.ID == cl.c.Device:
			state = "this device"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", d.ID, d.Name, stamp(d.CreatedAt), stamp(d.LastSeen), state)
	}
	w.Flush()
	_, err = io.WriteString(e.stdout, b.String())
	return err
}

// device revoke <device id> [--json]: this device too; its saved
// connection then answers 3 until the next connect.
func deviceRevoke(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("device revoke")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err == nil && pos[0] == "" {
		err = fmt.Errorf("%w: an empty device id", errUsage)
	}
	if err != nil {
		return err
	}
	if err := cl.call(ctx, "DELETE", "/api/v1/devices/"+url.PathEscape(pos[0]), nil, http.StatusNoContent, nil, nil); err != nil {
		return err
	}
	if *asJSON {
		return nil
	}
	_, err = fmt.Fprintf(e.stdout, "revoked %s\n", pos[0])
	return err
}

// mayHaveHappened: err leaves a write's fate unknown: no answer from a
// server that was reached, or an interrupt once the request had begun to
// go out (review #73 r1, r2). What a command says then is the same either
// way.
func mayHaveHappened(err error) bool {
	var u unsent
	return (exitCode(err) == exitNoAnswer && !errors.Is(err, errUnreached)) || (errors.Is(err, context.Canceled) && !errors.As(err, &u))
}
