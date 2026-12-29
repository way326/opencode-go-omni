package chatcompletions

import "testing"

func TestClaudeParallelToolFragmentsStayInTheirBlocks(t *testing.T) {
	evs := feedAll(t, NewStreamConverter("claude"),
		`data: {"id":"r","model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"A","arguments":"{"}},{"index":7,"id":"b","function":{"name":"B","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`,
		"data: [DONE]")
	assertCloseBeforeStart(t, evs)
	closed := map[float64]bool{}
	args := map[float64]string{}
	ids := map[float64]string{}
	for _, e := range evs {
		i, _ := e.Data["index"].(float64)
		if e.Name == "content_block_start" {
			ids[i] = e.Data["content_block"].(map[string]any)["id"].(string)
		}
		if e.Name == "content_block_delta" {
			args[i] += e.Data["delta"].(map[string]any)["partial_json"].(string)
		}
		if e.Name == "content_block_stop" {
			closed[i] = true
		}
		if e.Name == "content_block_delta" && closed[i] {
			t.Errorf("delta after stop, index %.0f", i)
		}
	}
	if ids[0] != "a" || ids[1] != "b" || args[0] != "{}" || args[1] != "{}" {
		t.Fatalf("ids=%v arguments=%v", ids, args)
	}
}

func TestClaudeDeferredToolIdentityAndArguments(t *testing.T) {
	sc := NewStreamConverter("claude")
	parts := []string{
		`data: {"id":"r","model":"m","choices":[{"delta":{"content":"before"}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":5,"function":{"arguments":"{\"a\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":20,"id":"b","function":{"name":"B","arguments":"{\"b\":\""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":20,"function":{"arguments":"字\"}"}}]}}]}`,
		`data: {"choices":[{"delta":{"content":"after","tool_calls":[{"index":5,"id":"a","function":{"name":"A","arguments":"1}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":4}}`,
	}
	evs := feedAll(t, sc, parts...)
	assertCloseBeforeStart(t, evs)
	var blocks []string
	var args = map[float64]string{}
	for _, e := range evs {
		switch e.Name {
		case "content_block_start":
			block := e.Data["content_block"].(map[string]any)
			if id, ok := block["id"].(string); ok {
				blocks = append(blocks, id)
			} else {
				blocks = append(blocks, "text")
			}
		case "content_block_delta":
			delta := e.Data["delta"].(map[string]any)
			if part, ok := delta["partial_json"].(string); ok {
				args[e.Data["index"].(float64)] += part
			}
		}
	}
	if len(blocks) != 4 || blocks[0] != "text" || blocks[1] != "a" || blocks[2] != "b" || blocks[3] != "text" || args[1] != `{"a":1}` || args[2] != `{"b":"字"}` {
		t.Fatalf("block order=%v arguments=%v", blocks, args)
	}
	if evs[len(evs)-1].Name != "message_stop" {
		t.Fatalf("missing message_stop: %v", evs)
	}
}

func TestClaudeMalformedToolDoesNotProduceSuccess(t *testing.T) {
	for _, tool := range []string{
		`{"index":0,"id":"a","function":{"name":"A","arguments":"{"}}`,
		`{"index":0,"function":{"arguments":"{}"}}`,
		`{"index":0,"id":"a","function":{"name":"A"}},{"index":2,"id":"a","function":{"name":"B"}}`,
	} {
		sc := NewStreamConverter("claude")
		wire := `data: {"id":"r","choices":[{"delta":{"tool_calls":[` + tool + `]},"finish_reason":"tool_calls"}]}` + "\n\n"
		if events, done, err := sc.Feed([]byte(wire)); done || err == nil || len(events) != 0 {
			t.Fatalf("invalid tool emitted success: events=%d done=%t error=%v", len(events), done, err)
		}
	}
}
