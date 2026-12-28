package messages

import "testing"

func TestConvertedMessagesRejectsTruncatedEOF(t *testing.T) {
	for _, format := range []string{"openai", "openai-response"} {
		t.Run(format, func(t *testing.T) {
			sc := NewStreamConverter(format)
			ev, done, e := sc.Feed([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"r\",\"model\":\"m\"}}\n\nevent: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\nevent: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"))
			if done || e != nil || len(ev) == 0 {
				t.Fatal("invalid fixture")
			}
			end, err := sc.Finish()
			if err == nil {
				t.Errorf("truncated EOF returned nil error; emitted=%d final=%d", len(ev), len(end))
			}
		})
	}
}

func TestChatCompletionAtEOF(t *testing.T) {
	start := "event: message_start\ndata: {\"message\":{\"id\":\"r\",\"model\":\"m\",\"usage\":{\"input_tokens\":3}}}\n\n"
	usage := "event: message_delta\ndata: {\"usage\":{\"output_tokens\":2}}"
	finish := "event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":2}}"
	stop := "event: message_stop\ndata: {}"
	for _, tc := range []struct {
		name, wire, reason string
		retry              bool
	}{
		{name: "empty", retry: true}, {name: "start only", wire: start},
		{name: "usage only", wire: start + usage}, {name: "half frame", wire: start + "event: message_delta\ndata: {"},
		{name: "finish at EOF", wire: start + finish, reason: "length"},
		{name: "stop at EOF", wire: start + usage + "\n\n" + stop, reason: "stop"},
		{name: "both", wire: start + finish + "\n\n" + stop + "\n\n", reason: "length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := NewStreamConverter("openai")
			events, _, feedErr := sc.Feed([]byte(tc.wire))
			if feedErr != nil {
				t.Fatal(feedErr)
			}
			final, err := sc.Finish()
			if tc.reason == "" {
				if err == nil || err.Retryable != tc.retry {
					t.Fatalf("EOF error=%v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			finishes := 0
			for _, frame := range dataFrames(t, append(events, final...)) {
				if reason, ok := choice0(t, frame)["finish_reason"].(string); ok && reason != "" {
					finishes++
					if reason != tc.reason {
						t.Fatalf("finish reason=%q want %q", reason, tc.reason)
					}
				}
			}
			if tc.reason != "" && finishes != 1 {
				t.Fatalf("finish events=%d", finishes)
			}
			if duplicate, repeat := sc.Finish(); len(duplicate) != 0 || repeat != err {
				t.Fatalf("repeat: %v %v", duplicate, repeat)
			}
		})
	}
}
