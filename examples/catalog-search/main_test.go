package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		input  string
		output string
		code   int
	}{
		{name: "ready check", args: []string{"--check"}},
		{
			name:  "search titles in catalog order",
			input: `{"input":{"query":"빛"}}`,
			output: `{"items":[{"id":"catalog-101","title":"달빛 도서관","author":"Mina Park"},` +
				`{"id":"catalog-102","title":"별빛 지도","author":"Hana Lee"}],"total":2}` + "\n",
		},
		{
			name:  "trim query and match author regardless of case",
			input: `{"input":{"query":"  MINA PARK "}}`,
			output: `{"items":[{"id":"catalog-101","title":"달빛 도서관","author":"Mina Park"},` +
				`{"id":"catalog-103","title":"바람 정원","author":"Mina Park"}],"total":2}` + "\n",
		},
		{name: "no matches", input: `{"input":{"query":"없는 책"}}`, output: `{"items":[],"total":0}` + "\n"},
		{name: "missing envelope", input: `{"query":"빛"}`, code: invalidInputExitCode},
		{name: "blank query", input: `{"input":{"query":"  "}}`, code: invalidInputExitCode},
		{name: "non-string query", input: `{"input":{"query":42}}`, code: invalidInputExitCode},
		{name: "malformed JSON", input: `{"input":`, code: invalidInputExitCode},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			if code := run(tc.args, strings.NewReader(tc.input), &output); code != tc.code {
				t.Fatalf("exit code = %d, want %d", code, tc.code)
			}
			if got := output.String(); got != tc.output {
				t.Errorf("output = %q, want %q", got, tc.output)
			}
		})
	}
}
