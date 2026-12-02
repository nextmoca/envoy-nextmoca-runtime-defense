package policy

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nextmoca/envoy-nextmoca-runtime-defense/internal/adapter"
	"github.com/nextmoca/envoy-nextmoca-runtime-defense/internal/nextmoca"
)

func parseChat(t *testing.T, body string) adapter.Request {
	t.Helper()
	request, err := adapter.Parse([]byte(body), nil, "openai_chat")
	require.NoError(t, err)
	return request
}

const oneCandidate = `{"messages":[{"role":"tool","content":"context"},{"role":"user","content":"task"}]}`

func TestDecideOutcomes(t *testing.T) {
	original := []byte(oneCandidate)
	one := parseChat(t, oneCandidate)
	two := parseChat(t, `{"messages":[{"role":"tool","content":"a"},{"role":"tool","content":"b"},{"role":"user","content":"task"}]}`)
	selected := []nextmoca.SelectedRecord{{RecordID: "message-0", Excerpt: "excerpt"}}

	tests := map[string]struct {
		settings Settings
		request  Rewriter
		response nextmoca.Response
		err      error
		kind     Kind
		reason   string
	}{
		"selection error passes": {Settings{Mode: "quarantine"}, &one, nextmoca.Response{}, errors.New("down"), PassThrough, "selection_error"},
		"selection error blocks": {Settings{Mode: "enforce", OnSelectionError: "block"}, &one, nextmoca.Response{}, errors.New("down"), Block, "selection_error_blocked"},
		"shadow passes":          {Settings{Mode: "shadow"}, &one, nextmoca.Response{Outcome: "selected", Selected: selected}, nil, PassThrough, "shadow"},
		"selected rewrites":      {Settings{Mode: "active"}, &one, nextmoca.Response{Outcome: "engaged", Selected: selected}, nil, Transform, "selected"},
		"fallback passes":        {Settings{Mode: "active"}, &one, nextmoca.Response{Outcome: "selected", FallbackUsed: true, Selected: selected}, nil, PassThrough, "selection_not_deliverable"},
		"unknown record passes": {
			Settings{Mode: "active"},
			&one,
			nextmoca.Response{Outcome: "selected", Selected: []nextmoca.SelectedRecord{{RecordID: "message-9", Excerpt: "x"}}},
			nil,
			PassThrough, "selection_has_no_matching_candidate",
		},
		"sanitized rewrites":      {Settings{Mode: "quarantine"}, &one, nextmoca.Response{Outcome: "sanitized_fallback", RenderedContext: "clean"}, nil, Transform, "sanitized_fallback"},
		"sanitized empty blocks":  {Settings{Mode: "quarantine"}, &one, nextmoca.Response{Outcome: "sanitized_fallback"}, nil, Block, "empty_sanitized_fallback"},
		"sanitized two blocks":    {Settings{Mode: "enforce"}, &two, nextmoca.Response{Outcome: "sanitized_fallback", RenderedContext: "clean"}, nil, Block, "sanitized_fallback_requires_record_mapping"},
		"blocked blocks":          {Settings{Mode: "enforce"}, &one, nextmoca.Response{Outcome: "blocked"}, nil, Block, "blocked_by_nextmoca"},
		"blocked observed active": {Settings{Mode: "active"}, &one, nextmoca.Response{Outcome: "blocked"}, nil, PassThrough, "blocked_observed_not_enforced"},
		"unknown outcome passes":  {Settings{Mode: "quarantine"}, &one, nextmoca.Response{Outcome: "later"}, nil, PassThrough, "unknown_delivery_outcome"},
	}
	t.Run("nil response with error", func(t *testing.T) {
		decision := Decide(Settings{Mode: "quarantine"}, original, &one, nil, errors.New("down"))
		require.Equal(t, PassThrough, decision.Kind)
		require.Equal(t, "selection_error", decision.Reason)
	})
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			decision := Decide(tc.settings, original, tc.request, &tc.response, tc.err)
			require.Equal(t, tc.kind, decision.Kind)
			require.Equal(t, tc.reason, decision.Reason)
			require.Equal(t, tc.reason, decision.Receipt.Reason)
		})
	}
}
