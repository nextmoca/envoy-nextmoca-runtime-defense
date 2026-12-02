package adapter

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseRejectsInvalidRequests(t *testing.T) {
	tests := map[string]struct {
		body    string
		adapter string
		headers http.Header
	}{
		"invalid json":              {body: `{`, adapter: "auto"},
		"json null":                 {body: `null`, adapter: "auto"},
		"unknown adapter":           {body: `{"messages":[]}`, adapter: "bedrock"},
		"bare messages auto":        {body: `{"messages":[{"role":"user","content":"task"}]}`, adapter: "auto"},
		"openai chat without array": {body: `{"messages":"task"}`, adapter: "openai_chat"},
		"openai chat non-object":    {body: `{"messages":["task"]}`, adapter: "openai_chat"},
		"openai chat no role":       {body: `{"messages":[{"content":"task"}]}`, adapter: "openai_chat"},
		"openai chat unknown part":  {body: `{"messages":[{"role":"user","content":[{"type":"input_text","text":"task"}]}]}`, adapter: "openai_chat"},
		"openai chat without user":  {body: `{"messages":[{"role":"tool","content":"context"}]}`, adapter: "openai_chat"},
		"anthropic without array":   {body: `{"messages":{}}`, adapter: "anthropic_messages"},
		"responses without input":   {body: `{"model":"m"}`, adapter: "openai_responses"},
		"responses input number":    {body: `{"input":7}`, adapter: "openai_responses"},
		"responses item non-object": {body: `{"input":["x"]}`, adapter: "openai_responses"},
		"responses output object":   {body: `{"input":[{"type":"function_call_output","output":{}}]}`, adapter: "openai_responses"},
		"responses no role":         {body: `{"input":[{"type":"message","content":"x"}]}`, adapter: "openai_responses"},
		"responses empty content":   {body: `{"input":[{"role":"user","content":[]}]}`, adapter: "openai_responses"},
		"responses without user":    {body: `{"input":[{"role":"assistant","content":"x"}]}`, adapter: "openai_responses"},
		"gemini without contents":   {body: `{"model":"m"}`, adapter: "gemini_generate_content"},
		"gemini content non-object": {body: `{"contents":["x"]}`, adapter: "gemini_generate_content"},
		"gemini parts missing":      {body: `{"contents":[{"role":"user"}]}`, adapter: "gemini_generate_content"},
		"gemini part without data":  {body: `{"contents":[{"role":"user","parts":[{"thought":true}]}]}`, adapter: "gemini_generate_content"},
		"gemini image only":         {body: `{"contents":[{"role":"user","parts":[{"inline_data":{}}]}]}`, adapter: "gemini_generate_content"},
		"gemini without user":       {body: `{"contents":[{"role":"model","parts":[{"text":"x"}]}]}`, adapter: "gemini_generate_content"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body), tc.headers, tc.adapter)
			require.Error(t, err)
		})
	}
}

func TestParseOpenAIResponsesStringInputHasNoCandidates(t *testing.T) {
	request, err := Parse([]byte(`{"input":"What is the code?"}`), nil, "auto")
	require.NoError(t, err)
	require.Equal(t, "openai_responses", request.Adapter)
	require.Equal(t, "What is the code?", request.TaskPrompt)
	require.Zero(t, request.CandidateCount())

	_, err = request.RewriteSelected(map[string]string{})
	require.Error(t, err)
}

func TestRewriteSelectedOmitsUnselectedCandidates(t *testing.T) {
	request, err := Parse([]byte(`{"messages":[{"role":"tool","content":"first"},{"role":"tool","content":"second"},{"role":"user","content":"task"}]}`), nil, "openai_chat")
	require.NoError(t, err)
	require.Equal(t, 2, request.CandidateCount())
	require.True(t, request.HasCandidate("message-1"))
	require.False(t, request.HasCandidate("message-9"))

	body, err := request.RewriteSelected(map[string]string{"message-0": "first excerpt"})
	require.NoError(t, err)
	require.Contains(t, string(body), "first excerpt")
	require.Contains(t, string(body), OmissionMarker)
	require.NotContains(t, string(body), `"second"`)
}

func TestRewriteSingleCandidateRequiresOneCandidate(t *testing.T) {
	two, err := Parse([]byte(`{"messages":[{"role":"tool","content":"a"},{"role":"tool","content":"b"},{"role":"user","content":"task"}]}`), nil, "openai_chat")
	require.NoError(t, err)
	_, err = two.RewriteSingleCandidate("rendered")
	require.Error(t, err)

	one, err := Parse([]byte(`{"messages":[{"role":"tool","content":"a"},{"role":"user","content":"task"}]}`), nil, "openai_chat")
	require.NoError(t, err)
	_, err = one.RewriteSingleCandidate("  ")
	require.Error(t, err)

	body, err := one.RewriteSingleCandidate("rendered")
	require.NoError(t, err)
	require.Contains(t, string(body), "rendered")
}

func TestParseOpenAIResponsesRewritesMessagesAndToolOutput(t *testing.T) {
	request, err := Parse([]byte(`{"input":[{"role":"assistant","content":"earlier"},{"type":"function_call_output","output":"tool output"},{"type":"reasoning"},{"role":"user","content":"task"}]}`), nil, "openai_responses")
	require.NoError(t, err)
	require.Equal(t, 2, request.CandidateCount())

	body, err := request.RewriteSelected(map[string]string{"input-0": "earlier excerpt", "input-1": "tool excerpt"})
	require.NoError(t, err)
	require.Contains(t, string(body), "earlier excerpt")
	require.Contains(t, string(body), "tool excerpt")
}
