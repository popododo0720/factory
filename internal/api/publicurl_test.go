package api

import (
	"strings"
	"testing"
)

// The closed set of public URLs, as a table: what is in it and, for what is
// not, which rule keeps it out.
func TestCheckPublicURL(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	name253 := strings.Repeat(label63+".", 3) + strings.Repeat("a", 61)        // 3*64+61
	name254 := strings.Repeat(label63+".", 3) + "a." + strings.Repeat("a", 60) // labels all short
	for _, c := range []struct {
		url  string
		ok   bool
		rule string
	}{
		{"", true, "no link"},
		{"https://factory.example", true, "name"},
		{"https://factory.example/", true, "trailing /"},
		{"http://localhost:8080", true, "one label, port"},
		{"https://a-b.c1.example", true, "digits and - inside labels"},
		{"https://1a.example", true, "a label may start with a digit, not the last"},
		{"https://" + label63 + ".example", true, "63-character label"},
		{"https://" + name253, true, "253-character name"},
		{"http://10.0.0.5", true, "IPv4"},
		{"http://255.255.255.255:65535/", true, "IPv4, top port"},
		{"http://[::1]:8080", true, "IPv6"},
		{"http://[2001:db8::1]/", true, "IPv6"},
		{"https://f.example:1", true, "lowest port"},
		{"http://f.example:443/", true, "https's port with http"},
		{"https://f.example:80", true, "http's port with https"},
		{"https://f.example/sub/", true, "path"},
		{"https://f.example/a/B_c-d.e~f", true, "path characters"},

		{"f.example", false, "scheme"},
		{"//f.example", false, "scheme"},
		{"ftp://f.example", false, "scheme"},
		{"HTTPS://f.example", false, "scheme in lower case"},
		{"https:f.example", false, "scheme"},
		{"https://", false, "host"},
		{"https://:443", false, "host"},
		{"https://u:hunter2@f.example", false, "user"},
		{"https://u@f.example", false, "user"},
		{"https://F.example", false, "name in lower case"},
		{"https://f_x.example", false, "label characters"},
		{"https://-f.example", false, "label starts with -"},
		{"https://f-.example", false, "label ends with -"},
		{"https://f..example", false, "empty label"},
		{"https://f.example.", false, "empty last label"},
		{"https://" + label63 + "a.example", false, "64-character label"},
		{"https://" + name254, false, "254-character name"},
		{"https://xn--a.example", false, "-- as 3rd and 4th: no internationalized names"},
		{"https://xn--bcher-kva.example", false, "valid punycode too: not supported"},
		{"https://ab--c.example", false, "-- as 3rd and 4th"},
		{"https://bücher.example", false, "non-ASCII"},
		{"http://999.999.999.999/", false, "last label must start with a letter"},
		{"http://1.2.3", false, "last label must start with a letter"},
		{"http://0x7f.1", false, "last label must start with a letter"},
		{"http://01.2.3.4", false, "last label must start with a letter"},
		{"http://256.0.0.1", false, "last label must start with a letter"},
		{"https://f.123", false, "last label must start with a letter"},
		{"https://f.0xff", false, "last label must start with a letter"},
		{"http://1.2.3.4.", false, "empty last label"},
		{"http://::1", false, "IPv6 without brackets"},
		{"http://[::1%25eth0]", false, "IPv6 zone"},
		{"http://[1.2.3.4]", false, "not IPv6"},
		{"http://[::ffff:1.2.3.4]", false, "embedded IPv4"},
		{"http://[2001:DB8::1]", false, "IPv6 in lower case"},
		{"http://[2001:db8:0:0:0:0:0:1]", false, "IPv6 shortest form"},
		{"http://[::g]", false, "not IPv6"},
		{"https://f.example:", false, "empty port"},
		{"https://f.example:0", false, "port 0"},
		{"http://factory.example:80/sub/", false, "default port"},
		{"https://factory.example:443", false, "default port"},
		{"https://[::1]:443/", false, "default port"},
		{"https://f.example:65536", false, "port above 65535"},
		{"https://f.example:080", false, "port with a leading 0"},
		{"https://f.example:99999999999999999999", false, "port"},
		{"http://[::1]:70000", false, "port"},
		{"https://f.example/?a=b", false, "query"},
		{"https://f.example?", false, "query"},
		{"https://f.example/#x", false, "fragment"},
		{"https://f.example#", false, "fragment"},
		{"https://f.example/a b", false, "space"},
		{"https://f.example/a%20b/", false, "escape"},
		{"https://f.example/a%2Fb", false, "escape"},
		{"https://f.example/a^b", false, "path characters"},
		{"https://f.example/\x00", false, "control character"},
		{"https://f.example//", false, "path //"},
		{"https://f.example/sub//nested/", false, "path //"},
		{"https://f.example/a/../b/", false, "path .."},
		{"https://f.example/./a", false, "path ."},
		{"https://f.example/a/.", false, "path ."},
		{"https://f.example/a//", false, "path //"},
	} {
		err := CheckPublicURL(c.url)
		if (err == nil) != c.ok {
			t.Errorf("%q (%s): err %v, want ok %v", c.url, c.rule, err, c.ok)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: the error repeats the value: %v", c.url, err)
		}
	}
}

// Every value in the set gives a link PairingLink builds as written.
func TestPublicURLMakesThePlainLink(t *testing.T) {
	for _, u := range []string{"https://f.example", "https://f.example/", "http://[::1]:8080/sub/"} {
		if err := CheckPublicURL(u); err != nil {
			t.Fatal(err)
		}
		if got, want := PairingLink(u, "K7QD-2M9X"), strings.TrimSuffix(u, "/")+"/#pair=K7QD-2M9X"; got != want {
			t.Errorf("%q: link %q, want %q", u, got, want)
		}
	}
}
