package nextmoca

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func jsonServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func validRequest() Request {
	return Request{RequestID: "request-1", TaskPrompt: "task", Records: []Record{{ID: "message-0", Text: "context"}}}
}

func TestNewHTTPClientAppliesDefaults(t *testing.T) {
	require.Equal(t, defaultTimeout, NewHTTPClient(nil).config.Timeout)
	client := NewHTTPClient(&Config{})
	require.Equal(t, defaultTimeout, client.config.Timeout)
	require.Equal(t, defaultFailures, client.config.BreakerFailures)
	require.Equal(t, defaultCooldown, client.config.BreakerCooldown)
}

func TestSelectValidatesRequest(t *testing.T) {
	client := NewHTTPClient(&Config{Endpoint: "http://127.0.0.1:1", APIKey: "k"})
	_, err := client.Select(context.Background(), Request{TaskPrompt: "task"})
	require.ErrorContains(t, err, "request_id")
	_, err = client.Select(context.Background(), Request{RequestID: "request-1"})
	require.ErrorContains(t, err, "task prompt")
	_, err = client.Select(context.Background(), Request{RequestID: "request-1", TaskPrompt: "task", Records: []Record{{ID: "r", Text: strings.Repeat("x", maxWireBytes)}}})
	require.ErrorContains(t, err, "exceeds")
}

func TestSelectRejectsInvalidResponses(t *testing.T) {
	tests := map[string]struct {
		status int
		body   string
	}{
		"server error":            {status: http.StatusInternalServerError, body: `{}`},
		"client error":            {status: http.StatusUnauthorized, body: `{}`},
		"invalid json":            {status: http.StatusOK, body: `{`},
		"missing delivery fields": {status: http.StatusOK, body: `{"request_id":"request-1","outcome":"selected"}`},
		"selected without id": {status: http.StatusOK, body: `{"request_id":"request-1","outcome":"selected","fallback_used":false,"rendered_context":"","tokens_before":1,"tokens_after":1,` +
			`"tokens_saved":0,"engine_latency_ms":1,"selected":[{"record_id":"","excerpt":"x"}]}`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			server := jsonServer(t, tc.status, tc.body)
			client := NewHTTPClient(&Config{Endpoint: server.URL, APIKey: "k"})
			_, err := client.Select(context.Background(), validRequest())
			require.Error(t, err)
		})
	}
}

func TestSelectOpensBreakerAfterRepeatedFailures(t *testing.T) {
	server := jsonServer(t, http.StatusServiceUnavailable, `{}`)
	client := NewHTTPClient(&Config{Endpoint: server.URL, APIKey: "k", BreakerFailures: 2, BreakerCooldown: time.Minute})
	for range 2 {
		_, err := client.Select(context.Background(), validRequest())
		require.ErrorContains(t, err, "HTTP 503")
	}
	_, err := client.Select(context.Background(), validRequest())
	require.ErrorContains(t, err, "circuit breaker is open")
}

func TestSelectReportsUnreachableEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(server.Close)
	client := NewHTTPClient(&Config{Endpoint: server.URL, APIKey: "k"})
	_, err := client.Select(context.Background(), validRequest())
	require.ErrorContains(t, err, "call hosted Next Moca")
}

func TestSecurityModeMapping(t *testing.T) {
	require.Equal(t, "audit", securityMode("shadow"))
	require.Equal(t, "quarantine", securityMode("quarantine"))
	require.Equal(t, "enforce", securityMode("ENFORCE"))
	require.Equal(t, "off", securityMode("active"))
}
