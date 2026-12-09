package anthropic

import "testing"

func TestCompactionSummary(t *testing.T) {
	text, ok := CompactionSummary([]map[string]any{{"type": "thinking"}, {"type": "compaction", "content": "S", "signature": "x"}})
	if !ok || text != "S" {
		t.Fatal("a compaction block's content is its summary")
	}
	if _, ok := CompactionSummary([]map[string]any{{"type": "compaction", "content": nil}}); ok {
		t.Fatal("a block with no summary has none")
	}
}
