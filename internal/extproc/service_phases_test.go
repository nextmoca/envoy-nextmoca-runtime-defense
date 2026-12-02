package extproc

import (
	"context"
	"errors"
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/require"

	"github.com/nextmoca/envoy-nextmoca-runtime-defense/internal/nextmoca"
)

func openStream(t *testing.T, config *Config, selector nextmoca.Selector) extprocv3.ExternalProcessor_ProcessClient {
	t.Helper()
	client, cleanup := startExtProc(t, NewServer(config, selector))
	t.Cleanup(cleanup)
	stream, err := client.Process(context.Background())
	require.NoError(t, err)
	return stream
}

func sendBody(t *testing.T, stream extprocv3.ExternalProcessor_ProcessClient, contentType string, body string) *extprocv3.ProcessingResponse {
	t.Helper()
	require.NoError(t, stream.Send(requestHeaders(contentType)))
	_, err := stream.Recv()
	require.NoError(t, err)
	require.NoError(t, stream.Send(requestBody([]byte(body))))
	response, err := stream.Recv()
	require.NoError(t, err)
	return response
}

func TestNewServerAppliesDefaults(t *testing.T) {
	require.Equal(t, "shadow", NewServer(nil, &fakeSelector{}).config.Mode)
	server := NewServer(&Config{}, &fakeSelector{})
	require.Equal(t, Config{
		Mode: "shadow", RequestAdapter: "auto", UnsupportedShape: "pass", OnSelectionError: "pass",
		MaxContextTokens: 8192, CapacityTokens: 128000, OperatingPoint: "np-2026-10-r8",
	}, server.config)
}

func TestProcessContinuesResponseAndTrailerPhases(t *testing.T) {
	stream := openStream(t, &Config{}, &fakeSelector{})

	require.NoError(t, stream.Send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extprocv3.HttpHeaders{}}}))
	response, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, extprocv3.CommonResponse_CONTINUE, response.GetResponseHeaders().GetResponse().GetStatus())

	require.NoError(t, stream.Send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseBody{ResponseBody: &extprocv3.HttpBody{Body: []byte("{}"), EndOfStream: true}}}))
	response, err = stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, response.GetResponseBody())

	require.NoError(t, stream.Send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestTrailers{RequestTrailers: &extprocv3.HttpTrailers{}}}))
	response, err = stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, response.GetRequestTrailers())

	require.NoError(t, stream.Send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseTrailers{ResponseTrailers: &extprocv3.HttpTrailers{}}}))
	response, err = stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, response.GetResponseTrailers())

	require.NoError(t, stream.CloseSend())
}

func TestProcessRejectsUnknownPhase(t *testing.T) {
	stream := openStream(t, &Config{}, &fakeSelector{})
	require.NoError(t, stream.Send(&extprocv3.ProcessingRequest{}))
	_, err := stream.Recv()
	require.Error(t, err)
}

func TestProcessPassesNonJSONAndUnparsableBodies(t *testing.T) {
	selector := &fakeSelector{}
	stream := openStream(t, &Config{Mode: "quarantine", RequestAdapter: "openai_chat"}, selector)
	response := sendBody(t, stream, "text/plain", "hello")
	require.Equal(t, "non_json_request", headerValue(response.GetRequestBody().GetResponse().GetHeaderMutation(), "x-nextmoca-decision"))

	stream = openStream(t, &Config{Mode: "quarantine", RequestAdapter: "openai_chat"}, selector)
	response = sendBody(t, stream, "application/json", "{")
	require.Equal(t, "context_security_unsupported_request", headerValue(response.GetRequestBody().GetResponse().GetHeaderMutation(), "x-nextmoca-decision"))
	require.Empty(t, selector.request.RequestID)
}

func TestProcessBlocksUnsupportedShapeWhenConfigured(t *testing.T) {
	stream := openStream(t, &Config{Mode: "enforce", RequestAdapter: "openai_chat", UnsupportedShape: "block"}, &fakeSelector{})
	response := sendBody(t, stream, "application/json", `{"messages":"not an array"}`)
	require.Equal(t, typev3.StatusCode_UnprocessableEntity, response.GetImmediateResponse().GetStatus().GetCode())
}

func TestProcessSkipsRequestsWithoutCandidateContext(t *testing.T) {
	selector := &fakeSelector{}
	stream := openStream(t, &Config{Mode: "quarantine", RequestAdapter: "openai_chat"}, selector)
	response := sendBody(t, stream, "application/json", `{"messages":[{"role":"user","content":"task"}]}`)
	require.Equal(t, "no_candidate_context", headerValue(response.GetRequestBody().GetResponse().GetHeaderMutation(), "x-nextmoca-decision"))
	require.Empty(t, selector.request.RequestID)
}

func TestProcessSelectionErrorFailsOpenOrBlocks(t *testing.T) {
	body := `{"messages":[{"role":"tool","content":"context"},{"role":"user","content":"task"}]}`
	failing := &fakeSelector{err: errors.New("unavailable")}

	stream := openStream(t, &Config{Mode: "quarantine", RequestAdapter: "openai_chat"}, failing)
	response := sendBody(t, stream, "application/json", body)
	require.Nil(t, response.GetRequestBody().GetResponse().GetBodyMutation())
	require.Equal(t, "selection_error", headerValue(response.GetRequestBody().GetResponse().GetHeaderMutation(), "x-nextmoca-decision"))

	stream = openStream(t, &Config{Mode: "quarantine", RequestAdapter: "openai_chat", OnSelectionError: "block"}, failing)
	response = sendBody(t, stream, "application/json", body)
	require.Equal(t, typev3.StatusCode_ServiceUnavailable, response.GetImmediateResponse().GetStatus().GetCode())
}

func TestProcessBlocksWhenServiceBlocks(t *testing.T) {
	selector := &fakeSelector{response: nextmoca.Response{Outcome: "blocked"}}
	stream := openStream(t, &Config{Mode: "enforce", RequestAdapter: "openai_chat"}, selector)
	response := sendBody(t, stream, "application/json", `{"messages":[{"role":"tool","content":"context"},{"role":"user","content":"task"}]}`)
	require.Equal(t, typev3.StatusCode_Forbidden, response.GetImmediateResponse().GetStatus().GetCode())
}
