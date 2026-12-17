package dto

import (
	"testing"

	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Agent loops replay tool definitions, tool calls, and tool output on every
// turn; the prompt estimate must see all of them as the model reads them.
func TestTokenCountMetaCountsAgentLoopContent(t *testing.T) {
	const toolOutput = "package main\n\nfunc main() {\n\tprintln(\"hi\")\n}"
	const imageData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

	for _, tc := range []struct {
		name      string
		raw       string
		request   interface{ GetTokenCountMeta() *types.TokenCountMeta }
		contains  []string
		files     int
		detail    string
		toolCount int
	}{
		{
			name: "chat",
			raw: `{"model":"m","messages":[
				{"role":"user","content":[{"type":"text","text":"show main.go"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + imageData + `"}}]},
				{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"package main\n\nfunc main() {\n\tprintln(\"hi\")\n}"}],
				"tools":[{"type":"function","function":{"name":"read_file","description":"Read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`,
			request:  &GeneralOpenAIRequest{},
			contains: []string{"read_file", `{"path":"main.go"}`, toolOutput, "Read a file", `"properties":{"path":{"type":"string"}}`},
			// An omitted detail stays empty so the estimate uses the upstream default (auto).
			files:     1,
			toolCount: 1,
		},
		{
			name: "responses",
			raw: `{"model":"m","instructions":"Be brief.\nUse tools.","input":[
				{"type":"message","role":"user","content":[{"type":"input_text","text":"show main.go"}]},
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Reading it now."}]},
				{"type":"function_call","call_id":"c1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},
				{"type":"function_call_output","call_id":"c1","output":"package main\n\nfunc main() {\n\tprintln(\"hi\")\n}"},
				{"type":"custom_tool_call","call_id":"c2","name":"apply_patch","input":"*** Begin Patch"},
				{"type":"custom_tool_call_output","call_id":"c2","output":[{"type":"input_text","text":"Done!"}]}]}`,
			request:  &OpenAIResponsesRequest{},
			contains: []string{"Be brief.\nUse tools.", "Reading it now.", "read_file", `{"path":"main.go"}`, toolOutput, "apply_patch", "*** Begin Patch", "Done!"},
		},
		{
			name: "claude",
			raw: `{"model":"m","max_tokens":1,"messages":[
				{"role":"user","content":"show main.go"},
				{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"read_file","input":{"path":"main.go"}}]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"c1","content":"package main\n\nfunc main() {\n\tprintln(\"hi\")\n}"},
					{"type":"tool_result","tool_use_id":"c2","content":[{"type":"text","text":"screenshot taken"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + imageData + `"}}]}]}],
				"tools":[{"name":"read_file","description":"Read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`,
			request:   &ClaudeRequest{},
			contains:  []string{"read_file", `{"path":"main.go"}`, toolOutput, "screenshot taken", "Read a file", `"properties":{"path":{"type":"string"}}`},
			files:     1,
			toolCount: 1,
		},
		{
			name: "gemini",
			raw: `{"systemInstruction":{"parts":[{"text":"Be brief."}]},"contents":[
				{"role":"user","parts":[{"text":"show main.go"}]},
				{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"main.go"}}}]},
				{"role":"user","parts":[{"functionResponse":{"name":"read_file","response":{"output":"package main\n\nfunc main() {\n\tprintln(\"hi\")\n}","exit_code":0}}}]},
				{"role":"user","parts":[{"functionResponse":{"name":"screenshot","response":{},"parts":[{"inlineData":{"mimeType":"image/png","data":"` + imageData + `"}}]}}]}],
				"generationConfig":{"mediaResolution":"MEDIA_RESOLUTION_LOW"},
				"tools":[{"functionDeclarations":[{"name":"read_file","description":"Read a file"}]}]}`,
			request:  &GeminiChatRequest{},
			contains: []string{"Be brief.", "read_file", `{"path":"main.go"}`, toolOutput, "Read a file"},
			files:    1,
			detail:   "MEDIA_RESOLUTION_LOW",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, kitutil.Unmarshal([]byte(tc.raw), tc.request))
			meta := tc.request.GetTokenCountMeta()
			for _, want := range tc.contains {
				assert.Contains(t, meta.CombineText, want)
			}
			// Tool output and instructions are counted as raw text, not JSON-escaped,
			// and images stay out of the text.
			assert.NotContains(t, meta.CombineText, `\n`)
			assert.NotContains(t, meta.CombineText, "map[")
			assert.NotContains(t, meta.CombineText, imageData)
			require.Len(t, meta.Files, tc.files)
			for _, file := range meta.Files {
				assert.Equal(t, types.FileTypeImage, file.FileType)
				assert.Equal(t, tc.detail, file.Detail)
			}
			assert.Equal(t, tc.toolCount, meta.ToolsCount)
		})
	}
}

func TestResponsesToolSearchOutput(t *testing.T) {
	const foundTools = `[
		{"type":"function","name":"get_time","description":"Get local time","parameters":{"type":"object","properties":{"city":{"type":"string"}}}},
		{"type":"function","name":"get_date"}
	]`
	const topLevelTools = `[{"type":"tool_search","execution":"client"}]`
	request := OpenAIResponsesRequest{
		Input: []byte(`[
			{"role":"user","content":"Keep it short"},
			{"type":"tool_search_output","call_id":"call-1","tools":` + foundTools + `},
			{"type":"tool_search_output","tools":null},
			{"type":"tool_search_output"}
		]`),
		Tools: []byte(topLevelTools),
	}

	assert.Equal(t, "Keep it short\n"+foundTools+"\n"+topLevelTools, request.GetTokenCountMeta().CombineText)
	assert.Equal(t, []MediaInput{
		{Type: "input_text", Text: "Keep it short"},
		{Type: "input_text", Text: foundTools},
	}, request.ParseInput())
}

func TestResponsesCompactShellCallOutput(t *testing.T) {
	compact := OpenAIResponsesCompactionRequest{Input: []byte(`[
		{"type":"shell_call_output","call_id":"call-1","output":[
			{"stderr":"warning","stdout":"line one\nline two","outcome":{"type":"exit","exit_code":1}},
			{"stdout":"","stderr":"  timed out\n","outcome":{"type":"timeout"}}
		]}
	]`)}
	meta := compact.GetTokenCountMeta()
	assert.Equal(t, "line one\nline two\nwarning\n  timed out\n", meta.CombineText)
	assert.Empty(t, meta.Files)

	parts := compact.ToResponsesRequest().ParseInput()
	clear(compact.Input)
	assert.Equal(t, []MediaInput{
		{Type: "input_text", Text: "line one\nline two"},
		{Type: "input_text", Text: "warning"},
		{Type: "input_text", Text: "  timed out\n"},
	}, parts)
}

func TestResponsesInputMedia(t *testing.T) {
	const input = `[{"role":"user","content":[
		{"type":"input_text","text":"compare"},
		{"type":"input_image","image_url":"data:image/png;base64,+/8="},
		{"type":"input_file","file_url":{"url":"https:\/\/example.com\/report.pdf"}},
		{"type":"output_text","text":"line one\nline two"},
		{"type":"input_image","image_url":{"url":"https://example.com/image.png","detail":"low"}},
		{"type":"input_file","file_url":"data:application/pdf;base64,+\u002F8="}
	]},{"type":"function_call_output","call_id":"c1","output":[
		{"type":"input_file","file_data":"JVBERg=="},
		{"type":"input_file","file_id":"file-doc"},
		{"type":"input_image","file_id":"file-image","detail":"original"},
		{"type":"input_audio","input_audio":{"data":"AQI=","format":"wav"}}
	]}]`
	const imageData = "data:image/png;base64,+/8="
	const fileURL = "https://example.com/report.pdf"
	const imageURL = "https://example.com/image.png"
	const fileData = "data:application/pdf;base64,+/8="

	request := OpenAIResponsesRequest{Input: []byte(input)}
	meta := request.GetTokenCountMeta()
	assert.Equal(t, "compare\nline one\nline two", meta.CombineText)
	assert.Equal(t, []*types.FileMeta{
		{FileType: types.FileTypeImage, Source: types.NewBase64FileSource(imageData, "")},
		{FileType: types.FileTypeFile, Source: types.NewURLFileSource(fileURL)},
		{FileType: types.FileTypeImage, Source: types.NewURLFileSource(imageURL), Detail: "low"},
		{FileType: types.FileTypeFile, Source: types.NewBase64FileSource(fileData, "")},
		{FileType: types.FileTypeFile, Source: types.NewBase64FileSource("JVBERg==", "")},
		{FileType: types.FileTypeFile, ReferenceOnly: true},
		{FileType: types.FileTypeImage, ReferenceOnly: true, Detail: "original"},
		{FileType: types.FileTypeAudio, Source: types.NewBase64FileSource("AQI=", "audio/wav")},
	}, meta.Files)
	assert.Equal(t, input, string(request.Input))

	parts := request.ParseInput()
	clear(request.Input)
	assert.Equal(t, []MediaInput{
		{Type: "input_text", Text: "compare"},
		{Type: "input_image", ImageUrl: imageData},
		{Type: "input_file", FileUrl: fileURL},
		{Type: "input_text", Text: "line one\nline two"},
		{Type: "input_image", ImageUrl: imageURL, Detail: "low"},
		{Type: "input_file", FileUrl: fileData},
		{Type: "input_file", FileData: "JVBERg=="},
		{Type: "input_file", FileId: "file-doc"},
		{Type: "input_image", FileId: "file-image", Detail: "original"},
		{Type: "input_audio", InputAudio: &MessageInputAudio{Data: "AQI=", Format: "wav"}},
	}, parts)
}

func TestResponsesCompactCountsMediaOnce(t *testing.T) {
	const raw = `{"instructions":"Be brief.","tools":[{"type":"web_search"}],"input":[{"role":"user","content":[
		{"type":"input_text","text":"compare"},
		{"type":"input_image","detail":"high","image_url":{"url":"https://example.com/photo","detail":"low"},"file_id":"file-image"},
		{"type":"input_file","file_data":"JVBERg==","file_url":"https://example.com/doc","file_id":"file-doc"},
		{"type":"input_file","file":{"file_id":"file-other"}},
		{"type":"input_audio","data":"AQI=","format":"mp3"},
		{"type":"input_file","file_id":""},
		{"type":"input_image","detail":"low"},
		{"type":"input_audio","input_audio":{"data":"","format":"wav"}}
	]},{"type":"shell_call_output","output":[{"stdout":"built","stderr":42},{"stderr":"warning"}]},
	{"type":"apply_patch_call_output","status":"completed","output":"patched"},
	{"type":"apply_patch_call_output","output":null},
	{"type":"code_interpreter_call","outputs":[
		{"type":"logs","logs":"plot\nready"},
		{"type":"image","url":"https://example.com/plot.png"},
		{"type":"logs","logs":false},
		{"type":"logs","logs":"done"}
	]}]}`
	var compact OpenAIResponsesCompactionRequest
	var responses OpenAIResponsesRequest
	require.NoError(t, kitutil.UnmarshalJsonStr(raw, &compact))
	require.NoError(t, kitutil.UnmarshalJsonStr(raw, &responses))

	meta := compact.GetTokenCountMeta()
	assert.Equal(t, responses.GetTokenCountMeta(), meta)
	assert.Equal(t, "compare\nbuilt\nwarning\npatched\nplot\nready\ndone\nBe brief.\n"+`[{"type":"web_search"}]`, meta.CombineText)
	assert.Equal(t, []*types.FileMeta{
		{FileType: types.FileTypeImage, Source: types.NewURLFileSource("https://example.com/photo"), Detail: "high"},
		{FileType: types.FileTypeFile, Source: types.NewBase64FileSource("JVBERg==", "")},
		{FileType: types.FileTypeFile, ReferenceOnly: true},
		{FileType: types.FileTypeAudio, Source: types.NewBase64FileSource("AQI=", "audio/mp3")},
		{FileType: types.FileTypeImage, Source: types.NewURLFileSource("https://example.com/plot.png")},
	}, meta.Files)
}

func TestChatFileReferences(t *testing.T) {
	var request GeneralOpenAIRequest
	require.NoError(t, kitutil.UnmarshalJsonStr(`{"messages":[{"role":"user","content":[
		{"type":"file","file":{"file_id":"file-doc"}},
		{"type":"file","file":{"file_id":" "}},
		{"type":"file","file":{"filename":"doc.pdf","file_data":"JVBERg=="}},
		{"type":"input_audio","input_audio":{"data":"AQI=","format":"wav"}}
	]}]}`, &request))
	meta := request.GetTokenCountMeta()
	assert.Equal(t, "user", meta.CombineText)
	assert.Equal(t, []*types.FileMeta{
		{FileType: types.FileTypeFile, ReferenceOnly: true},
		{FileType: types.FileTypeFile, Source: types.NewBase64FileSource("JVBERg==", "")},
		{FileType: types.FileTypeAudio, Source: types.NewBase64FileSource("AQI=", "audio/wav")},
	}, meta.Files)
}

// Embedding input can mix bare strings with chat-style parts; text parts count
// as text and image and video parts as files, like chat message content.
func TestEmbeddingTokenCountMetaCountsChatStyleParts(t *testing.T) {
	const imageData = "data:image/png;base64,iVBORw0KGgo="
	var request EmbeddingRequest
	require.NoError(t, kitutil.UnmarshalJsonStr(`{"model":"m","input":["a cat",{"type":"text","text":"on a mat"},`+
		`{"type":"image_url","image_url":{"url":"`+imageData+`","detail":"low"}},`+
		`{"type":"video_url","video_url":{"url":"https://example.com/cat.mp4"}}]}`, &request))

	meta := request.GetTokenCountMeta()
	assert.Equal(t, "a cat\non a mat", meta.CombineText)
	assert.Equal(t, []*types.FileMeta{
		{FileType: types.FileTypeImage, Source: types.NewBase64FileSource(imageData, ""), Detail: "low"},
		{FileType: types.FileTypeVideo, Source: types.NewURLFileSource("https://example.com/cat.mp4")},
	}, meta.Files)
}
