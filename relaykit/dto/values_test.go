package dto

import (
	"testing"

	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntValueUnmarshalJSON(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected int
	}{
		{name: "integer", input: `1768488160`, expected: 1768488160},
		{name: "float", input: `1786588600.0`, expected: 1786588600},
		{name: "scientific", input: `1.76848816E9`, expected: 1768488160},
		{name: "string integer", input: `"42"`, expected: 42},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var v IntValue
			require.NoError(t, kitutil.UnmarshalJsonStr(tc.input, &v))
			assert.Equal(t, tc.expected, int(v))
		})
	}
}

func TestResponsesStreamResponseCreatedAtFloat(t *testing.T) {
	var resp ResponsesStreamResponse
	require.NoError(t, kitutil.UnmarshalJsonStr(`{"response":{"id":"resp_1","created_at":1786588600.0}}`, &resp))
	require.NotNil(t, resp.Response)
	assert.Equal(t, 1786588600, int(resp.Response.CreatedAt))

	encoded, err := kitutil.Marshal(resp.Response)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"created_at":1786588600`)
	assert.NotContains(t, string(encoded), `1786588600.0`)
}

func TestResponsesStreamResponseDelta(t *testing.T) {
	for _, raw := range []string{
		`{"delta":{"stdout":"line\n","stderr":""},"type":"response.shell_call_output_content.delta","command_index":0,"item_id":"item_1","output_index":0,"sequence_number":1}`,
		`{"type":"response.shell_call_output_content.delta","delta":{"stdout":""}}`,
		`{"type":"response.shell_call_output_content.delta","delta":{"stderr":"warning"}}`,
		`{"type":"response.shell_call_output_content.delta","delta":{}}`,
		`{"type":"response.shell_call_output_content.delta","delta":"legacy"}`,
		`{"type":"response.shell_call_command.delta","delta":"ls"}`,
		`{"type":"response.output_text.delta","delta":"hello"}`,
		`{"type":"response.function_call_arguments.delta","delta":"{\"q\":"}`,
	} {
		var event ResponsesStreamResponse
		require.NoError(t, kitutil.UnmarshalJsonStr(raw, &event), raw)
		encoded, err := kitutil.Marshal(event)
		require.NoError(t, err)
		assert.JSONEq(t, raw, string(encoded))
	}
	for _, tc := range []struct{ raw, want string }{
		{`{"delta":"hello","type":"response.output_text.delta","delta":null}`, "hello"},
		{`{"type":"response.output_text.delta","delta":"first","delta":"last"}`, "last"},
		{`{"type":"response.output_text.delta","delta":"first","delt\u0061":"last","delta":null,"delta":null}`, "last"},
		{`{"type":"response.output_text.delta","delta":"first","delta":"","delta":null}`, ""},
	} {
		var event ResponsesStreamResponse
		require.NoError(t, kitutil.UnmarshalJsonStr(tc.raw, &event), tc.raw)
		assert.Equal(t, tc.want, event.Delta, tc.raw)
	}
	for _, raw := range []string{
		`{"type":"response.output_text.delta","delta":{"stdout":"wrong event"}}`,
		`{"type":"response.output_text.delta","delta":false,"delta":null}`,
		`{"type":"response.shell_call_output_content.delta","delta":{"stdout":42}}`,
		`{"type":"response.shell_call_output_content.delta","delta":{"stderr":[]}}`,
		`{"type":"response.shell_call_output_content.delta","delta":false}`,
	} {
		var event ResponsesStreamResponse
		assert.Error(t, kitutil.UnmarshalJsonStr(raw, &event), raw)
	}
}

func TestResponsesCompactionResponseCreatedAtFloat(t *testing.T) {
	var resp OpenAIResponsesCompactionResponse
	require.NoError(t, kitutil.UnmarshalJsonStr(`{"id":"resp_1","object":"response","created_at":1.76848816E9}`, &resp))
	assert.Equal(t, 1768488160, int(resp.CreatedAt))
}
