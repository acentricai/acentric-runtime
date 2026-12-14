package antigravity

// The CLI's record of a conversation, transcript_full.jsonl, in the account's folder: one step
// to a line. The model's answers are its PLANNER_RESPONSE steps, each with its text, its calls
// and its tokens. An answer's step is written before the first of its calls is made.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
)

// step is one step of the record, as far as it is read.
type step struct {
	Index     int    `json:"step_index"`
	Type      string `json:"type"`
	Model     string `json:"model"`
	Content   string `json:"content"`
	Input     int    `json:"input_tokens"`
	CacheRead int    `json:"cache_read_tokens"`
	Output    int    `json:"output_tokens"`
	ToolCalls []struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"tool_calls"`
}

const answerStep = "PLANNER_RESPONSE"

// transcriptPath is where the CLI keeps the record of a conversation, for an account's folder.
func transcriptPath(folder, conversation string) string {
	return filepath.Join(folder, ".gemini", "antigravity-cli", "brain", conversation, ".system_generated", "logs", "transcript_full.jsonl")
}

// readAnswers are the model's answers in the record, in order.
func readAnswers(path string) ([]step, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []step
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var s step
			if json.Unmarshal(trimmed, &s) == nil && s.Type == answerStep {
				out = append(out, s)
			}
		}
		if err != nil {
			break
		}
	}
	return out, nil
}

// after are the answers past the step given.
func after(answers []step, index int) []step {
	for i, s := range answers {
		if s.Index > index {
			return answers[i:]
		}
	}
	return nil
}
