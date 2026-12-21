package main

import (
	"encoding/json"
	"testing"
)

func TestDecodeProposal(t *testing.T) {
	wrap := func(text string) string {
		raw, _ := json.Marshal(map[string]any{"content": []any{map[string]string{"type": "text", "text": text}}})
		return string(raw)
	}
	choice, err := decodeProposal(wrap("```json\n{\"question\":\"which?\"}\n```"))
	if err != nil || choice["question"] != "which?" {
		t.Fatal(choice, err)
	}
	for _, text := range []string{`{"field":1,"field":2}`, `[]`, `null`, `{} {}`, "```", `{"table":{"id":1,"id":2}}`} {
		if _, err := decodeProposal(wrap(text)); err == nil {
			t.Fatal(text)
		}
	}
}
