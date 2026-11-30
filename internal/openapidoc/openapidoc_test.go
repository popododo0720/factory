package openapidoc

import (
	"fmt"
	"testing"
)

// The document parses, and no key is without a value: in a flow mapping an
// unquoted comma ends the value, so `{ description: English, for logs. }`
// is a description "English" and a key "for logs." with none (review #68,
// rationale 4-9). Tools that read the document read it that way.
func TestEveryKeyHasAValue(t *testing.T) {
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				if c == nil {
					t.Errorf("%s: key %q has no value (an unquoted comma in a flow mapping? quote the text)", path, k)
				}
				walk(path+"."+k, c)
			}
		case []any:
			for i, c := range x {
				walk(fmt.Sprintf("%s[%d]", path, i), c)
			}
		}
	}
	walk("", Load(t))
}
