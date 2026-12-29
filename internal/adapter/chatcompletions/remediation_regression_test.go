package chatcompletions

import (
	"encoding/json"
	"testing"

	"github.com/way326/opencode-go-omni/internal/adapter/shared"
)

func TestDeepSeekReplayWithLateReasoningOrModel(t *testing.T) {
	const call = `data: {"id":"r","model":"deepseek-v4.1-flash","choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"A","arguments":"{}"}}]}}]}`
	const reason = `data: {"id":"r","model":"deepseek-v4.1-flash","choices":[{"delta":{"reasoning_content":"test"}}]}`
	for name, seq := range map[string][]string{"early": {reason, call}, "late": {call, reason}, "lateModel": {`data: {"id":"r","choices":[{"delta":{"role":"assistant"}}]}`, reason, call}} {
		t.Run(name, func(t *testing.T) {
			evs := feedAll(t, NewStreamConverter("openai-response"), append(seq, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, "data: [DONE]")...)
			output := evs[len(evs)-1].Data["response"].(map[string]any)["output"].([]any)
			input := append(output, map[string]any{"type": "function_call_output", "call_id": "a", "output": "ok"})
			body, _ := json.Marshal(map[string]any{"input": input, "tools": []any{map[string]any{"type": "function", "name": "A"}}})
			b, e := BuildRequest("deepseek-v4.1-flash", "openai-response", body, nil)
			msgs := decodeOut(t, b, e)["messages"].([]any)
			if len(msgs) != 2 || msgs[0].(map[string]any)["reasoning_content"] != "test" {
				t.Errorf("items=%d messages=%d reasoning on call=%t", len(output), len(msgs), msgs[0].(map[string]any)["reasoning_content"] == "test")
			}
		})
	}
}
func TestReasoningItemIdenticalFieldsReplayOnce(t *testing.T) {
	body := `{"input":[{"type":"reasoning","id":"rs_cpa_chat_r","content":[{"type":"reasoning_text","text":"abc"}],"summary":[{"type":"summary_text","text":"abc"}]},{"type":"message","role":"assistant","content":"ok"}]}`
	b, e := BuildRequest("deepseek-v4.1-flash", "openai-response", []byte(body), nil)
	got := decodeOut(t, b, e)["messages"].([]any)[0].(map[string]any)["reasoning_content"].(string)
	if got != "abc" {
		t.Errorf("expected length 3, got %d", len(got))
	}
}

func TestReasoningDedupIsExactAndLocalToItem(t *testing.T) {
	for _, tc := range []struct{ name, content, summary, want string }{
		{"string vs parts", `"字\n字"`, `[{"text":"字\n"},{"text":"字"}]`, "字\n字"},
		{"content only", `"abc"`, `[]`, "abc"},
		{"summary only", `null`, `[{"text":"abc"}]`, "abc"},
		{"partial overlap", `"abc"`, `[{"text":"bcd"}]`, "abcbcd"},
		{"whitespace retained", `"abc "`, `[{"text":"abc"}]`, "abc abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var item shared.RespItem
			if err := json.Unmarshal([]byte(`{"type":"reasoning","id":"rs_cpa_chat_test","content":`+tc.content+`,"summary":`+tc.summary+`}`), &item); err != nil {
				t.Fatal(err)
			}
			if got := reasoningItemText(item); got != tc.want {
				t.Fatalf("text=%q want %q", got, tc.want)
			}
		})
	}
	item := map[string]any{"type": "reasoning", "id": "rs_cpa_chat_first", "content": "same", "summary": []any{map[string]any{"text": "same"}}}
	second := map[string]any{"type": "reasoning", "id": "rs_cpa_chat_second", "content": "same"}
	wire, _ := json.Marshal(map[string]any{"input": []any{item, second, map[string]any{"type": "message", "role": "assistant", "content": "ok"}}})
	body, err := BuildRequest("deepseek-v4.1-flash", "openai-response", wire, nil)
	if msgs := decodeOut(t, body, err)["messages"].([]any); msgs[0].(map[string]any)["reasoning_content"] != "samesame" {
		t.Fatalf("cross-item text was lost: %v", msgs)
	}
}

func TestResolvedModelHintForAbsentAndConflictingStreamModel(t *testing.T) {
	const upstream = "provider/DeepSeek-v4.1-flash"
	for _, tc := range []struct {
		name, model string
		want        bool
	}{
		{name: "model absent", want: true}, {name: "namespaced alias", model: "vendor/deepseek-v4.1-flash", want: true},
		{name: "explicit conflicting family", model: "other-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := NewStreamConverterForModel("openai-response", upstream, nil)
			raw, _ := json.Marshal(tc.model)
			events := feedAll(t, sc, `data: {"id":"r","model":`+string(raw)+`,"choices":[{"delta":{"reasoning_content":"fixture"},"finish_reason":"stop"}]}`, "data: [DONE]")
			count := 0
			for _, event := range events {
				if event.Name == "response.reasoning_summary_text.delta" {
					count++
				}
			}
			if (count == 1) != tc.want {
				t.Fatalf("reasoning deltas=%d want=%t", count, tc.want)
			}
		})
	}
}

func TestAmbiguousToolHistoryDoesNotGuessLateReasoningOwner(t *testing.T) {
	wire := []byte(`{"input":[
        {"type":"function_call","call_id":"a","name":"first","arguments":"{}"},
        {"type":"reasoning","id":"rs_cpa_chat_ambiguous","content":"unpaired fixture"},
        {"type":"function_call","call_id":"a","name":"second","arguments":"{}"},
        {"type":"function_call_output","call_id":"a","output":"result"}
    ]}`)
	body, err := BuildRequest("deepseek-v4.1-flash", "openai-response", wire, nil)
	msgs := decodeOut(t, body, err)["messages"].([]any)
	reasoning := 0
	for _, item := range msgs {
		msg := item.(map[string]any)
		if msg["reasoning_content"] == "unpaired fixture" {
			reasoning++
			if _, attached := msg["tool_calls"]; attached {
				t.Fatalf("paired reasoning with an ambiguous call: %v", msg)
			}
		}
	}
	if reasoning != 1 {
		t.Fatalf("independent reasoning messages=%d", reasoning)
	}
}
