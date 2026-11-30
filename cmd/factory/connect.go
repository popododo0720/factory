package main

import (
	"bufio"
	"context"
	"fmt"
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
// connection, over the one there was. Without --code it reads one line from
// stdin. The token is never printed.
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
		if f, ok := e.stdin.(*os.File); ok {
			if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
				fmt.Fprint(e.stderr, "pairing code: ") // a terminal: someone types it
			}
		}
		line, err := bufio.NewReader(e.stdin).ReadString('\n')
		if *code = strings.TrimSpace(line); *code == "" {
			return fmt.Errorf("%w: no pairing code (%v)", errUsage, err)
		}
	}
	if *name == "" {
		*name = defaultName()
	}
	cl := &client{c: conn{Server: server}, http: e.http}
	var p api.Paired
	if err := cl.call(ctx, "POST", "/api/v1/pair", api.PairRequest{Code: *code, Name: *name}, &p); err != nil {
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
// prints it.
func devicePair(ctx context.Context, e env, cl *client, args []string) error {
	asJSON, err := noArgs("device pair", args)
	if err != nil {
		return err
	}
	var p api.Pairing
	if err := cl.call(ctx, "POST", "/api/v1/pairings", nil, &p); err != nil {
		return err
	}
	if asJSON {
		return printJSON(e.stdout, p)
	}
	fmt.Fprintf(e.stdout, "code:    %s\nexpires: %s\n", p.Code, stamp(p.ExpiresAt))
	if p.Link != "" {
		fmt.Fprintf(e.stdout, "link:    %s\n", p.Link)
	}
	return nil
}

// device ls [--json]: every device, revoked ones too, oldest first.
func deviceList(ctx context.Context, e env, cl *client, args []string) error {
	asJSON, err := noArgs("device ls", args)
	if err != nil {
		return err
	}
	var l api.DeviceList
	if err := cl.call(ctx, "GET", "/api/v1/devices", nil, &l); err != nil {
		return err
	}
	if asJSON {
		return printJSON(e.stdout, l)
	}
	w := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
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
	return w.Flush()
}

// device revoke <device id> [--json]: this device too; its saved
// connection then answers 3 until the next connect.
func deviceRevoke(ctx context.Context, e env, cl *client, args []string) error {
	fs, asJSON := flags("device revoke")
	pos, err := parse(fs, args)
	if err == nil {
		err = want(pos, 1)
	}
	if err != nil {
		return err
	}
	if pos[0] == "" {
		return fmt.Errorf("%w: an empty device id", errUsage)
	}
	if err := cl.call(ctx, "DELETE", "/api/v1/devices/"+url.PathEscape(pos[0]), nil, nil); err != nil {
		return err
	}
	if *asJSON {
		return nil
	}
	_, err = fmt.Fprintf(e.stdout, "revoked %s\n", pos[0])
	return err
}
