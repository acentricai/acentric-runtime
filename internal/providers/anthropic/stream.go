package anthropic

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/providers/httpcall"
)

// assemble makes the events of a stream into the one message a call gives, as if it had come
// as JSON.
//
// `message_start` carries the message with nothing in it. Each block then has a
// `content_block_start`, its deltas, and a `content_block_stop`; some blocks come whole.
// `message_delta` carries why it stopped and the usage, counted so far, and `message_stop`
// ends it. An `error` event is the failure the call would have had over HTTP.
func assemble(text []byte) (map[string]any, error) {
	events, err := httpcall.Events(text, label)
	if err != nil {
		return nil, err
	}
	var message map[string]any
	ended := false
	blocks := map[int]map[string]any{}
	// What a tool is called with, as it came, put together when its block stops.
	inputs := map[int]*strings.Builder{}
	// Text/thinking/signature deltas accumulated in O(N) instead of O(N^2) string concat.
	textBuilders := map[int]map[string]*strings.Builder{}
	for _, event := range events {
		raw, hasIndex := event["index"].(float64)
		index := int(raw)
		switch event["type"] {
		case "message_start":
			if m := httpcall.Object(event["message"]); m != nil {
				message = clone(m)
				message["content"] = []any{}
			}
		case "content_block_start":
			if block := httpcall.Object(event["content_block"]); hasIndex && block != nil {
				blocks[index] = clone(block)
			}
		case "content_block_delta":
			block := blocks[index]
			delta := httpcall.Object(event["delta"])
			if !hasIndex || block == nil || delta == nil {
				break
			}
			switch delta["type"] {
			case "input_json_delta":
				if inputs[index] == nil {
					inputs[index] = &strings.Builder{}
				}
				inputs[index].WriteString(httpcall.String(delta["partial_json"]))
			case "citations_delta":
				citations, _ := block["citations"].([]any)
				if citation, ok := delta["citation"]; ok {
					citations = append(citations, citation)
				}
				block["citations"] = citations
			default:
				// Text, thinking, a signature, and kinds not known yet: text adds to the field
				// of its name, and anything else takes its place.
				for field, value := range delta {
					if field == "type" {
						continue
					}
					if piece, isText := value.(string); isText {
						if fb := textBuilders[index]; fb != nil && fb[field] != nil {
							fb[field].WriteString(piece)
							continue
						}
						if before, wasText := block[field].(string); wasText {
							fb := textBuilders[index]
							if fb == nil {
								fb = map[string]*strings.Builder{}
								textBuilders[index] = fb
							}
							sb := &strings.Builder{}
							sb.WriteString(before)
							sb.WriteString(piece)
							fb[field] = sb
							continue
						}
					}
					if fb := textBuilders[index]; fb != nil {
						delete(fb, field)
					}
					block[field] = value
				}
			}
		case "content_block_stop":
			block, input := blocks[index], inputs[index]
			if hasIndex && block != nil && input != nil && input.Len() > 0 {
				var parsed any
				// Cut off before it was whole, by the limit on an answer or by a refusal: why it
				// stopped says so, and no call of it is made.
				if json.Unmarshal([]byte(input.String()), &parsed) == nil {
					block["input"] = parsed
				}
			}
		case "message_delta":
			if message == nil {
				break
			}
			for field, value := range httpcall.Object(event["delta"]) {
				message[field] = value
			}
			for field, value := range event {
				if field != "type" && field != "delta" && field != "usage" {
					message[field] = value
				}
			}
			if usage := httpcall.Object(event["usage"]); usage != nil {
				merged := clone(httpcall.Object(message["usage"]))
				for field, value := range usage {
					merged[field] = value
				}
				message["usage"] = merged
			}
		case "message_stop":
			ended = true
		case "error":
			// In place of the rest of the message: the failure the call would have had.
			return nil, httpFailure(200, nil, event, nil)
		}
		// A ping, and kinds of event added since, say nothing of the message.
	}
	if message == nil || !ended {
		// Most likely the connection was lost on the way: the call is worth making again.
		failure := httpcall.Fail(httpcall.InvalidResponse, "the "+label+" stream ended before its message did")
		failure.Retryable = true
		return nil, failure
	}
	for index, fb := range textBuilders {
		block := blocks[index]
		if block == nil {
			continue
		}
		for field, sb := range fb {
			block[field] = sb.String()
		}
	}
	indexes := make([]int, 0, len(blocks))
	for index := range blocks {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	content := make([]any, 0, len(indexes))
	for _, index := range indexes {
		content = append(content, blocks[index])
	}
	message["content"] = content
	return message, nil
}

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
