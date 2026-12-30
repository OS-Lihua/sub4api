//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func jsonUEscapeForProbe(hex string) string { return `\` + "u" + hex }

func TestJSONMayEscapePlainASCII(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"plain", `{"input":[{"type":"message","content":"hello"}]}`, false},
		{"control char escape", `{"text":"` + jsonUEscapeForProbe("001b") + `[31mred"}`, false},
		{"html escapes", `{"text":"` + jsonUEscapeForProbe("003c") + `div` + jsonUEscapeForProbe("003e") + jsonUEscapeForProbe("0026") + `"}`, false},
		{"non-ascii escape", `{"text":"caf` + jsonUEscapeForProbe("00e9") + `"}`, false},
		{"cjk escape", `{"text":"` + jsonUEscapeForProbe("4e2d") + `"}`, false},
		{"truncated escape", `{"text":"` + jsonUEscapeForProbe("006"), false},
		{"lowercase ascii letter", `{"type":"` + jsonUEscapeForProbe("0066") + `unction_call_output"}`, true},
		{"uppercase ascii letter", `{"name":"` + jsonUEscapeForProbe("0041") + `gent"}`, true},
		{"ascii digit", `{"name":"part_` + jsonUEscapeForProbe("0031") + `"}`, true},
		{"underscore", `{"name":"browser` + jsonUEscapeForProbe("005f") + `tabs"}`, true},
		{"hyphen", `{"name":"foo` + jsonUEscapeForProbe("002d") + `bar"}`, true},
		{"after html escape", `{"a":"` + jsonUEscapeForProbe("003c") + `","b":"` + jsonUEscapeForProbe("0061") + `gent"}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, JSONMayEscapePlainASCII([]byte(tc.body)))
		})
	}
}

func TestResponsesInputHasAgentFunctionCallOutput(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"unknown name", `{"input":[{"type":"function_call_output","namespace":"agent","name":"browser_tabs","output":"tabs"}]}`, true},
		{"blank call id", `{"input":[{"type":"function_call_output","namespace":"agent","name":"browser_tabs","call_id":" ","output":"tabs"}]}`, true},
		{"no namespace", `{"input":[{"type":"function_call_output","name":"read_file","output":"body"}]}`, false},
		{"other namespace", `{"input":[{"type":"function_call_output","namespace":"codex_app","name":"read_file","output":"body"}]}`, false},
		{"real call id", `{"input":[{"type":"function_call_output","namespace":"agent","name":"browser_tabs","call_id":"call_real","output":"tabs"}]}`, false},
		{"escaped type", `{"input":[{"` + jsonUEscapeForProbe("0074") + `ype":"function_call_output","namespace":"agent","name":"browser_tabs"}]}`, true},
		{"escaped namespace", `{"input":[{"type":"function_call_output","namespace":"` + jsonUEscapeForProbe("0061") + `gent","name":"browser_tabs"}]}`, true},
		{"type not output", `{"input":[{"type":"function_call","namespace":"agent","name":"browser_tabs"}]}`, false},
		{"non-object item", `{"input":["function_call_output agent browser_tabs"]}`, false},
		{"input not array", `{"input":{"type":"function_call_output","namespace":"agent","name":"browser_tabs"}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ResponsesInputHasAgentFunctionCallOutput([]byte(tc.body)))
		})
	}
}

func TestResponsesInputHasFunctionCallOutputNamed(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		prefixes []string
		want     bool
	}{
		{"exact match", `{"input":[{"type":"function_call_output","name":"automation_update"}]}`, []string{"automation_update"}, true},
		{"prefix match", `{"input":[{"type":"function_call_output","name":"codex_apps_selected_page_part_1_of_2"}]}`, []string{"codex_apps_selected_page_part_"}, true},
		{"escaped name", `{"input":[{"type":"function_call_output","name":"` + jsonUEscapeForProbe("0061") + `utomation_update"}]}`, []string{"automation_update"}, true},
		{"tool declaration only", `{"tools":[{"type":"function","name":"automation_update"}],"input":[{"type":"function_call_output","call_id":"c1","output":"ok"}]}`, []string{"automation_update"}, false},
		{"different type", `{"input":[{"type":"function_call","name":"automation_update"}]}`, []string{"automation_update"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ResponsesInputHasFunctionCallOutputNamed([]byte(tc.body), tc.prefixes...))
		})
	}
}
