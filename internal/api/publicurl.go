package api

import (
	"errors"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// CheckPublicURL says whether s may start a pairing link: "" (no link), or a
// URL in a small closed set that every WHATWG URL parser (browsers, Node, the
// apps) reads as written:
//
//	scheme  http or https
//	host    an IPv4 address (four numbers 0-255), an IPv6 literal in its
//	        canonical form (lower case, shortest, no zone, no embedded
//	        IPv4), or a name: labels of lower-case letters, digits and '-', 1-63 each,
//	        not starting or ending with '-', no "--" as 3rd and 4th character
//	        (so no "xn--": internationalized names are not supported), 253
//	        at most in all, the last label starting with a letter
//	port    none, or 1-65535 but not the scheme's default (80 for http, 443
//	        for https): a parser drops that one
//	path    none, or '/'-separated segments of letters, digits and "-._~",
//	        in canonical form: no "//", "." or ".." segment
//	        (one trailing '/' is fine)
//	nothing else: no user, query, fragment, escape or space
//
// The set is ours, not a copy of the WHATWG parser: it only has to be a part
// of what such a parser reads unchanged. factoryd refuses to start with any
// other value. The error never repeats s: a user part may hold a password.
func CheckPublicURL(s string) error {
	if s == "" {
		return nil
	}
	scheme, rest, ok := strings.Cut(s, "://")
	if !ok || scheme != "http" && scheme != "https" {
		return errors.New("want http:// or https://")
	}
	hostport, p, _ := strings.Cut(rest, "/")
	u, err := url.Parse(scheme + "://" + hostport)
	if err != nil || u.Host != hostport { // a user part is not in u.Host
		return errors.New("host: want a name, an IPv4 address or an [IPv6] address, with no user")
	}
	if err := checkHost(u.Hostname(), strings.HasPrefix(hostport, "[")); err != nil {
		return err
	}
	if _, port, hasPort := strings.Cut(strings.TrimPrefix(hostport, "["+u.Hostname()+"]"), ":"); hasPort {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return errors.New("port: want 1-65535")
		}
		if scheme == "http" && port == "80" || scheme == "https" && port == "443" {
			return errors.New("port: leave out the scheme's default port")
		}
	}
	return checkPath(p)
}

func checkHost(h string, bracketed bool) error {
	if bracketed {
		if a, err := netip.ParseAddr(h); err != nil || a.Is4In6() || a.String() != h {
			return errors.New("host: not an IPv6 address in canonical form (lower case, shortest, no zone)")
		}
		return nil
	}
	if a, err := netip.ParseAddr(h); err == nil && a.Is4() {
		return nil
	}
	if len(h) > 253 {
		return errors.New("host: a name of more than 253 characters")
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if len(l) < 1 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' || strings.Trim(l, hostChars) != "" {
			return errors.New("host: each label is 1-63 lower-case letters, digits or '-', not starting or ending with '-'")
		}
		if len(l) >= 4 && l[2:4] == "--" {
			return errors.New(`host: no label with "--" as 3rd and 4th character (internationalized names are not supported)`)
		}
	}
	if last := labels[len(labels)-1]; last[0] < 'a' || last[0] > 'z' {
		return errors.New("host: the last label starts with a letter (or the host is four numbers 0-255)")
	}
	return nil
}

// checkPath: p is the path without its leading '/'.
func checkPath(p string) error {
	if p == "" {
		return nil
	}
	if strings.Trim(p, hostChars+"ABCDEFGHIJKLMNOPQRSTUVWXYZ._~/") != "" {
		return errors.New(`path: only letters, digits, "-._~" and '/'`)
	}
	full := "/" + p
	if c := path.Clean(full); full != c && full != c+"/" || c == "/" {
		return errors.New(`path: not in canonical form ("//", "." or "..")`)
	}
	return nil
}

const hostChars = "abcdefghijklmnopqrstuvwxyz0123456789-"
