package chatcompletions

import "testing"

func TestValidateTerminalTail(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		fail       bool
	}{
		{name: "empty"},
		{name: "whitespace", tail: "\r\n\n"},
		{name: "optional DONE", tail: "\ndata: [DONE]\r\n\r\n"},
		{name: "DONE without newline", tail: "data: [DONE]"},
		{name: "duplicate DONE", tail: "data: [DONE]\ndata: [DONE]\n", fail: true},
		{name: "late error", tail: "data: {\"error\":{}}\n\n", fail: true},
		{name: "partial second DONE", tail: "data: [DONE]\ndata: [DO", fail: true},
		{name: "terminated prefix", tail: "data: [DO\n", fail: true},
		{name: "invalid marker spacing", tail: "data: [DO ", fail: true},
		{name: "partial late JSON", tail: "data: {\"error\":", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := NewStreamConverter("openai-response")
			input := "data: {\"id\":\"tail\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: {\"id\":\"tail\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2}}\n\n" + tc.tail
			_, done, err := sc.Feed([]byte(input))
			if err != nil || !done {
				t.Fatalf("fixture did not reach terminal: done=%v error=%v", done, err)
			}
			if got := sc.ValidateTerminalTail(); (got != nil) != tc.fail {
				t.Fatalf("tail validation=%v wantFailure=%v", got, tc.fail)
			}
		})
	}
}

func TestTerminalTailAtEveryWireSplit(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		terminal := `data: {"id":"tail","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + eol + eol +
			`data: {"id":"tail","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}` + eol
		wire := terminal + eol + "data:\t [DONE]" + eol + eol
		for cut := range len(wire) + 1 {
			sc := NewStreamConverter("openai-response")
			done := false
			for _, part := range []string{wire[:cut], wire[cut:]} {
				_, finished, err := sc.Feed([]byte(part))
				if err != nil {
					t.Fatalf("eol %q cut %d: %v", eol, cut, err)
				}
				if finished {
					done = true
					if err := sc.ValidateTerminalTail(); err != nil {
						t.Fatalf("eol %q cut %d: %v", eol, cut, err)
					}
					break
				}
			}
			if !done {
				t.Fatalf("eol %q cut %d never reached terminal", eol, cut)
			}
		}
	}
}
