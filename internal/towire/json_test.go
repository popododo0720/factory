package towire

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// JSON writes "<", ">" and "&" as they are, and nothing after the value.
// U+2028 and U+2029 are still escaped (encoding/json always does): six bytes
// for three, the most JSON grows over what it was given.
func TestJSON(t *testing.T) {
	b, err := JSON(map[string]string{"a": "<b> & \u2028"})
	if err != nil || string(b) != `{"a":"<b> & \u2028"}` {
		t.Errorf("%s %v", b, err)
	}
}

// Review #64 r2, rationale 4-6: the server's packages write JSON, stored or
// sent, only through JSON (or an encoder with SetEscapeHTML(false), which
// writeJSON is). json.Marshal escapes for HTML, and a record of "<" took six
// times its size.
func TestServerWritesJSONThroughJSON(t *testing.T) {
	use := regexp.MustCompile(`json\.(Marshal|MarshalIndent)\(|json\.NewEncoder\(`)
	for _, dir := range []string{"../api", "../store", "../gateway", "../control"} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		if len(files) == 0 {
			t.Fatalf("no Go files in %s", dir)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(src), "\n") {
				// An encoder is fine where the next line turns the escaping off.
				lines := strings.Split(string(src), "\n")
				if use.MatchString(line) && !(strings.Contains(line, "json.NewEncoder(") && i+1 < len(lines) && strings.Contains(lines[i+1], "SetEscapeHTML(false)")) {
					t.Errorf("%s:%d: %s: write JSON with towire.JSON, which does not escape <>& as six bytes each (rationale 4-6)", f, i+1, strings.TrimSpace(line))
				}
			}
		}
	}
}
