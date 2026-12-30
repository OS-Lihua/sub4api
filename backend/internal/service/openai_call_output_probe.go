package service

import (
	"bytes"
	"strings"

	"github.com/tidwall/gjson"
)

var jsonUnicodeEscapePrefix = []byte(`\u`)

// JSONMayEscapePlainASCII reports whether raw contains a \uXXXX escape that
// decodes to an ASCII identifier character ([0-9A-Za-z_-]). Standard JSON
// encoders emit \u escapes for control characters (< 0x20), HTML-safe runes
// (<, >, &), and non-ASCII characters (>= 0x80), none of which can spell a
// plain ASCII JSON keyword or tool name. When this returns false, literal
// substring gates on ASCII keywords cannot miss an escaped occurrence.
func JSONMayEscapePlainASCII(raw []byte) bool {
	offset := 0
	for {
		idx := bytes.Index(raw[offset:], jsonUnicodeEscapePrefix)
		if idx < 0 {
			return false
		}
		start := offset + idx
		if start+6 > len(raw) {
			return false
		}
		h0, h1, h2, h3 := raw[start+2], raw[start+3], raw[start+4], raw[start+5]
		if h0 == '0' && h1 == '0' {
			hi, okHi := decodeHexNibble(h2)
			lo, okLo := decodeHexNibble(h3)
			if okHi && okLo {
				ch := (hi << 4) | lo
				if isPlainASCIIJSONIdentChar(ch) {
					return true
				}
			}
		}
		offset = start + 2
	}
}

func decodeHexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func isPlainASCIIJSONIdentChar(b byte) bool {
	return (b >= '0' && b <= '9') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		b == '_' ||
		b == '-'
}

// ResponsesInputHasAgentFunctionCallOutput reports whether the top-level input
// array holds a function_call_output item in the "agent" namespace without a
// call_id. Codex injects external agent context this way, including context
// tools this gateway does not know by name. Keys and string values are compared
// after JSON unescaping, through a zero-copy view of body. When a member is
// duplicated, the first occurrence is read; callers that decode the body treat
// duplicate members separately.
func ResponsesInputHasAgentFunctionCallOutput(body []byte) bool {
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return false
	}
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() || item.Get("type").String() != "function_call_output" || item.Get("namespace").String() != "agent" {
			return true
		}
		if strings.TrimSpace(item.Get("call_id").String()) != "" {
			return true
		}
		found = true
		return false
	})
	return found
}

// ResponsesInputHasFunctionCallOutputNamed reports whether the top-level input
// array holds an object item whose type is "function_call_output" and whose
// name starts with one of namePrefixes. Keys and string values are compared
// after JSON unescaping, through a zero-copy view of body. When a member is
// duplicated, the first occurrence is read; callers that decode the body
// treat duplicate members separately.
func ResponsesInputHasFunctionCallOutputNamed(body []byte, namePrefixes ...string) bool {
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return false
	}
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() || item.Get("type").String() != "function_call_output" {
			return true
		}
		name := item.Get("name").String()
		for _, prefix := range namePrefixes {
			if strings.HasPrefix(name, prefix) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}
