package openai

import (
	"encoding/json"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/providers"
)

// Tools given in place are an additional_tools item; tools taken away are left out of the
// call's choice, web search kept where it is on.
func TestToolsInPlace(t *testing.T) {
	item := (&Provider{}).ToolsChange("gpt-6.2-sol", []providers.ToolSpec{{Name: "chime", Description: "Chimes.", Schema: map[string]any{"type": "object"}}})
	raw, _ := json.Marshal(item)
	if string(raw) != `{"role":"developer","tools":[{"description":"Chimes.","name":"chime","parameters":{"type":"object"},"type":"function"}],"type":"additional_tools"}` {
		t.Fatalf("additional_tools item: %s", raw)
	}
	raw, _ = json.Marshal(allowedTools([]string{"wait"}, true, false, false))
	if string(raw) != `{"mode":"auto","tools":[{"name":"wait","type":"function"},{"type":"web_search"}],"type":"allowed_tools"}` {
		t.Fatalf("allowed tools: %s", raw)
	}
	raw, _ = json.Marshal(allowedTools(nil, false, false, true))
	if string(raw) != `{"mode":"auto","tools":[{"type":"clock"}],"type":"allowed_tools"}` {
		t.Fatalf("missing hosted clock: %s", raw)
	}
	if allowedTools(nil, false, false, false) != "none" {
		t.Fatal("no tools allowed is a choice of none")
	}
}
