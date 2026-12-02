package nextmoca

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPClientSelectSendsContractAndValidatesResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer test-key" {
			t.Fatalf("authorization = %q", request.Header.Get("Authorization"))
		}
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if body["request_id"] != "request-1" {
			t.Fatalf("request id = %v", body["request_id"])
		}
		if got := body["security_mode"]; got != "quarantine" {
			t.Fatalf("security mode = %v", got)
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("X-Needlepath-Selection-Id", "selection-1")
		_, _ = writer.Write([]byte(`{"request_id":"request-1","outcome":"selected","fallback_used":false,"rendered_context":"selected","tokens_before":100,"tokens_after":20,"tokens_saved":80,"engine_latency_ms":7.5,"selected":[{"record_id":"message-1","excerpt":"selected"}]}`))
	}))
	defer server.Close()

	client := NewHTTPClient(&Config{Endpoint: server.URL, APIKey: "test-key", Mode: "quarantine", MaxContextTokens: 8192, CapacityTokens: 128000})
	response, err := client.Select(context.Background(), Request{
		RequestID:  "request-1",
		TaskPrompt: "What is the code?",
		Records:    []Record{{ID: "message-1", Kind: "tool_result", Source: "tool", SourceKind: "tool", Text: "code H7K2"}},
	})
	if err != nil {
		t.Fatalf("Select() error = %v", err)
	}
	if response.SelectionID != "selection-1" || response.TokensSaved != 80 || len(response.Selected) != 1 {
		t.Fatalf("response = %#v", response)
	}
}

func TestHTTPClientRejectsMismatchedResponseRequestID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"request_id":"wrong","outcome":"selected","fallback_used":false,"rendered_context":"selected","tokens_before":1,"tokens_after":1,"tokens_saved":0,"engine_latency_ms":1,"selected":[]}`))
	}))
	defer server.Close()

	client := NewHTTPClient(&Config{Endpoint: server.URL, APIKey: "test-key", Mode: "active", MaxContextTokens: 1, CapacityTokens: 1})
	_, err := client.Select(context.Background(), Request{RequestID: "request-1", TaskPrompt: "task"})
	if err == nil {
		t.Fatal("Select() error = nil, want contract error")
	}
}

func TestDecodeResponseReadsInstructions(t *testing.T) {
	raw := []byte(`{"request_id":"r","outcome":"stood_down","fallback_used":false,"rendered_context":"","tokens_before":0,"tokens_after":0,"tokens_saved":0,"engine_latency_ms":1,"selected":[],` +
		`"instructions":[{"record_id":"instruction-0","text":"kept","security_action":"quarantine","findings_count":1}]}`)
	response, err := decodeResponse(raw, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Instructions) != 1 || response.Instructions[0] != (Instruction{RecordID: "instruction-0", Text: "kept", SecurityAction: "quarantine"}) {
		t.Fatalf("instructions = %#v", response.Instructions)
	}
}

// A service older than the instruction kind answers 400 unknown_record_kind for
// the whole call; the context records are sent again without the instructions.
func TestSelectRetriesWithoutInstructionRecordsOnAnOlderService(t *testing.T) {
	var kinds [][]string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			RequestID string `json:"request_id"`
			Records   []struct {
				Kind string `json:"kind"`
			} `json:"records"`
		}
		_ = json.NewDecoder(request.Body).Decode(&body)
		var sent []string
		for _, record := range body.Records {
			sent = append(sent, record.Kind)
		}
		kinds = append(kinds, sent)
		for _, kind := range sent {
			if kind == "instruction" {
				writer.WriteHeader(http.StatusBadRequest)
				_, _ = writer.Write([]byte(`{"error":"bad_request","reason":"unknown_record_kind"}`))
				return
			}
		}
		_, _ = writer.Write([]byte(`{"request_id":"` + body.RequestID + `","outcome":"stood_down","fallback_used":false,"rendered_context":"","tokens_before":0,"tokens_after":0,"tokens_saved":0,"engine_latency_ms":1,"selected":[]}`))
	}))
	defer server.Close()
	client := NewHTTPClient(&Config{Endpoint: server.URL, APIKey: "k", Mode: "quarantine", MaxContextTokens: 1, CapacityTokens: 1})
	_, err := client.Select(context.Background(), Request{RequestID: "r", TaskPrompt: "p", Records: []Record{
		{ID: "instruction-0", Kind: "instruction", Text: "system"},
		{ID: "message-2", Kind: "tool_result", Text: "tool"},
	}})
	if err != nil || len(kinds) != 2 || len(kinds[1]) != 1 || kinds[1][0] != "tool_result" {
		t.Fatalf("err=%v calls=%v", err, kinds)
	}
}
