package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"strings"
)

// conn is a connection to one server: where it is and the token to call it
// with. The token is a device token (from connect) or a pod token (from the
// pod's environment); the CLI does not tell them apart.
type conn struct {
	Server string `json:"server"` // "https://factory.example.com", no trailing slash
	Token  string `json:"token"`
	Device string `json:"device,omitempty"` // "dv_…"; empty for a pod token
	Name   string `json:"name,omitempty"`   // the device name given at connect
}

// configPath: $FACTORY_CONFIG, else <user config dir>/factory/config.json
// (Linux ~/.config, macOS ~/Library/Application Support, Windows %AppData%).
func configPath(e env) (string, error) {
	if p := e.getenv("FACTORY_CONFIG"); p != "" {
		return p, nil
	}
	d, err := e.configDir()
	if err != nil {
		return "", fmt.Errorf("no config directory (%v): set FACTORY_CONFIG", err)
	}
	return joinRaw(d, "factory", "config.json"), nil
}

// loadConn finds the connection, in this order:
//
//  1. FACTORY_SERVER_URL and FACTORY_TOKEN, both set: that pair (what the
//     runner gives an agent's pod, proto/adapter/SPEC.md §2). Only one of
//     them set is an error, not a fall through to the file: the CLI would
//     call as someone the caller did not mean;
//  2. the file at configPath, one JSON object, a conn.
//
// Either way the server is checkServerURL's, as connect takes it (http to
// another machine allowed: connect --allow-http may have saved it): no
// user, query or fragment. A server written so is not called: its address
// may hold a secret, and what the CLI prints of it would not be where it
// calls (review #74 r3, #75 r3).
//
// None is errNotConnected. A file that does not read as a conn is an error
// that names the path, never its content.
func loadConn(e env) (conn, error) {
	server, token := e.getenv("FACTORY_SERVER_URL"), e.getenv("FACTORY_TOKEN")
	switch {
	case server != "" && token != "":
		s, err := checkServerURL(server, true)
		if err != nil {
			return conn{}, fmt.Errorf("FACTORY_SERVER_URL: %v", err)
		}
		return conn{Server: s, Token: token}, nil
	case server != "":
		return conn{}, errors.New("FACTORY_SERVER_URL is set and FACTORY_TOKEN is not: set both (a pod's connection) or neither (the saved one)")
	case token != "":
		return conn{}, errors.New("FACTORY_TOKEN is set and FACTORY_SERVER_URL is not: set both (a pod's connection) or neither (the saved one)")
	}
	p, err := configPath(e)
	if err != nil {
		return conn{}, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return conn{}, fmt.Errorf("%w: no connection saved at %s; run factory connect", errNotConnected, p)
	}
	if err != nil {
		return conn{}, err
	}
	var c conn
	if json.Unmarshal(b, &c) != nil || c.Server == "" || c.Token == "" {
		return conn{}, fmt.Errorf("%s is not a factory connection; run factory connect again", p)
	}
	s, err := checkServerURL(c.Server, true)
	if err != nil {
		return conn{}, fmt.Errorf("%s: %v; fix its server (factory connect makes a new token and leaves this device behind)", p, err)
	}
	c.Server = s
	return c, nil
}

// testHookBeforeRename, set only by tests, runs after the new file is
// written and before it replaces the old one; an error stops the save there.
var testHookBeforeRename func() error

// saveConn writes the file loadConn reads: the directory 0700 when it makes
// it, the file 0600, written beside it and renamed over it, so a crash
// leaves the old file or the new one. It replaces a connection that was
// there.
func saveConn(e env, c conn) error {
	p, err := configPath(e)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := parentOf(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".config-*.json") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone once renamed
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && testHookBeforeRename != nil {
		err = testHookBeforeRename()
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

// joinRaw joins path elements with the separator and nothing else: no
// cleaning, so ".." stays for the OS to resolve after the symlinks before it
// (filepath.Join would fold it first).
func joinRaw(elem ...string) string {
	out := elem[0]
	for _, e := range elem[1:] {
		if out != "" && !os.IsPathSeparator(out[len(out)-1]) {
			out += string(os.PathSeparator)
		}
		out += e
	}
	return out
}

// parentOf is the directory p is in as the OS finds it: p up to its last
// separator, as written. Not filepath.Dir, which cleans the path first and
// so takes "link/../x" for "x", where the OS goes up from link's target
// (TestSaveConnUnderASymlink).
func parentOf(p string) string {
	i := strings.LastIndexFunc(p, func(r rune) bool { return os.IsPathSeparator(uint8(r)) && r < 0x80 })
	switch {
	case i < 0:
		return "."
	case i == 0:
		return p[:1]
	}
	return p[:i]
}

// checkServerURL: http or https, a host, no user, query or fragment; the
// path is kept (a server behind a prefix). Plain http is taken only for a
// loopback host, or with allowHTTP: the token travels in every request.
// The error never repeats the URL: it may hold a password.
func checkServerURL(raw string, allowHTTP bool) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return "", errors.New("the server address is not http(s)://host[:port][/path]")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("the server address has a user, a query or a fragment")
	}
	if u.Scheme == "http" && !allowHTTP && !loopback(u.Hostname()) {
		return "", errors.New("plain http to another machine sends the token unencrypted: use https, or --allow-http")
	}
	// u.String, not Host pasted in: Host is decoded, and an IPv6 zone
	// ("[::1%25lo]") would not parse again (review #75 r4).
	return strings.TrimRight(u.String(), "/"), nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
