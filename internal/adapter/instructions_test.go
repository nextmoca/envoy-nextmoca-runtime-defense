package adapter

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type instructionFixture struct {
	Adapter      string            `json:"adapter"`
	Headers      map[string]string `json:"headers"`
	Body         json.RawMessage   `json:"body"`
	Instructions []struct {
		SourceKind string `json:"source_kind"`
		Source     string `json:"source"`
		Path       []any  `json:"path"`
	} `json:"instructions"`
}

// The shared fixtures (one per dialect) name every instruction record a
// connector must send: its source_kind, its exact field path, and the field
// written back.
func TestInstructionRecordsMatchTheSharedFixtures(t *testing.T) {
	files, err := filepath.Glob("testdata/instructions/*.json")
	if err != nil || len(files) != 4 {
		t.Fatalf("fixtures = %v, %v", files, err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var fixture instructionFixture
			if err := json.Unmarshal(raw, &fixture); err != nil {
				t.Fatal(err)
			}
			headers := http.Header{}
			for key, value := range fixture.Headers {
				headers.Set(key, value)
			}
			request, err := Parse(fixture.Body, headers, fixture.Adapter)
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if request.CandidateCount() != 0 || request.InstructionCount() != len(fixture.Instructions) {
				t.Fatalf("candidates=%d instructions=%d, want 0 and %d", request.CandidateCount(), request.InstructionCount(), len(fixture.Instructions))
			}
			body, _ := decodeObject(fixture.Body)
			texts := map[string]string{}
			for i, want := range fixture.Instructions {
				got := request.instructions[i]
				if got.record.Kind != "instruction" || got.record.SourceKind != want.SourceKind || got.record.Source != want.Source {
					t.Fatalf("instruction %d = %+v, want %+v", i, got.record, want)
				}
				if !reflect.DeepEqual(normalizePath(got.path), normalizePath(want.Path)) {
					t.Fatalf("instruction %d path = %v, want %v", i, got.path, want.Path)
				}
				if got.record.Text != valueAt(t, body, want.Path) {
					t.Fatalf("instruction %d text = %q", i, got.record.Text)
				}
				texts[got.record.ID] = "[rewritten]"
			}
			rewritten, changed, err := request.RewriteInstructions(fixture.Body, texts)
			if err != nil || !changed {
				t.Fatalf("RewriteInstructions() = %v, %v", changed, err)
			}
			root, _ := decodeObject(rewritten)
			for _, want := range fixture.Instructions {
				if got := valueAt(t, root, want.Path); got != "[rewritten]" {
					t.Fatalf("%v = %q after rewrite", want.Path, got)
				}
			}
		})
	}
}

func TestMissingInstructionEntryLeavesTheFieldUnchanged(t *testing.T) {
	raw, _ := os.ReadFile("testdata/instructions/openai_chat.json")
	var fixture instructionFixture
	_ = json.Unmarshal(raw, &fixture)
	request, err := Parse(fixture.Body, nil, fixture.Adapter)
	if err != nil {
		t.Fatal(err)
	}
	rewritten, changed, err := request.RewriteInstructions(fixture.Body, map[string]string{})
	if err != nil || changed || string(rewritten) != string(fixture.Body) {
		t.Fatalf("rewrite with no entries changed the body: %v %v", changed, err)
	}
}

func normalizePath(path []any) []string {
	out := make([]string, len(path))
	for i, part := range path {
		switch typed := part.(type) {
		case float64:
			out[i] = strings.TrimSuffix(strings.TrimSuffix(jsonNumber(typed), ".0"), ".")
		default:
			out[i] = toString(typed)
		}
	}
	return out
}

func jsonNumber(value float64) string { raw, _ := json.Marshal(value); return string(raw) }

func toString(value any) string {
	if number, ok := value.(int); ok {
		raw, _ := json.Marshal(number)
		return string(raw)
	}
	raw, _ := json.Marshal(value)
	return strings.Trim(string(raw), `"`)
}

func valueAt(t *testing.T, root map[string]any, path []any) string {
	t.Helper()
	var node any = root
	for _, part := range path {
		switch key := part.(type) {
		case string:
			node = node.(map[string]any)[key]
		case float64:
			node = node.([]any)[int(key)]
		case int:
			node = node.([]any)[key]
		}
	}
	text, _ := node.(string)
	return text
}
