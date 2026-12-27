package initialize

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	convert "aurora/conversion/requests/duckgo"
	"aurora/internal/duckgo"
	types "aurora/typings/duckgo"
	"aurora/typings/official"

	"github.com/gin-gonic/gin"
)

func TestSearchHistoryRoundTrip(t *testing.T) {
	const events = `data: {"action":"success","role":"tool-invocation","state":"call","toolCallId":"web","toolName":"WebSearch","toolArguments":"{}"}
data: [PING]
data: {"action":"success","role":"tool-invocation","state":"result","toolCallId":"web","result":"ok","data":{"version":1,"citations":[{"id":4,"url":"https://example.org"},{"id":1,"url":"https://example.com"}]}}
data:{"role":"assistant","message":"中文<"}
data: {"role":"assistant","message":"citation src=\"1,"}
data: {"role":"assistant","message":"4\"></citation>"}
data: {"role":"source","source":{"url":"https://example.net","title":"extra"}}
data: [DONE]
data: {"role":"assistant","message":"ignored"}`
	var text strings.Builder
	result := duckgo.ReadStream(strings.NewReader(events), time.Now(), func(delta official.Delta) error {
		text.WriteString(delta.Content)
		return nil
	})
	if result.Err != nil || result.Text != "中文[1][4]" || text.String() != result.Text || len(result.Annotations) != 2 || len(result.Sources) != 1 {
		t.Fatalf("unexpected search result: %+v", result)
	}
	if citation := result.Annotations[0].URLCitation; citation.StartIndex != 2 || citation.EndIndex != 5 || citation.URL != "https://example.com" {
		t.Fatalf("unexpected citation: %+v", citation)
	}
	msg := result.ChatCompletion(types.DefaultModel, duckgo.HandlerStats{}).Choices[0].Message
	encoded, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var history official.ApiMessage
	if err := json.Unmarshal(encoded, &history); err != nil {
		t.Fatal(err)
	}
	request := convert.ConvertAPIRequest(official.APIRequest{Messages: []official.ApiMessage{history}, ReasoningEffort: "high"})
	wire, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if request.Model != "gpt-6-luna" || request.ReasoningEffort != "low" || !bytes.Contains(wire, []byte(`"metadata":{}`)) || !bytes.Contains(wire, []byte(`"content":"","parts"`)) {
		t.Fatal("unexpected follow-up request")
	}
	parts := request.Messages[0].Parts
	if len(parts) != 3 || parts[1].ToolCallID != "web" || parts[2].Text != `中文<citation src="1,4"></citation>` {
		t.Fatalf("lost search history: %+v", parts)
	}
}

func TestSummaryAcrossFormats(t *testing.T) {
	const events = `data: [CHAT_TITLE]
data: {"role":"reasoning","state":"text-delta","text":"摘要"}
data: {"role":"reasoning","state":"done","summaryText":["摘要"],"encryptedText":"hidden"}
data: {"role":"assistant","message":"答案"}`
	stats := duckgo.HandlerStats{Start: time.Now()}
	writer := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(writer)
	result := handleResponsesStream(ctx, strings.NewReader(events), types.DefaultModel, stats)
	if result.Summary != "摘要" || result.Text != "答案" || strings.Contains(writer.Body.String(), "hidden") {
		t.Fatalf("unexpected reasoning: %+v", result)
	}
	sequence := 0
	var completed *official.ResponseAPI
	for line := range strings.SplitSeq(writer.Body.String(), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event official.ResponseStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			t.Fatal(err)
		}
		sequence++
		if event.Sequence != sequence {
			t.Fatalf("bad sequence %d", event.Sequence)
		}
		if event.Type == "response.completed" {
			completed = event.Response
		}
	}
	if completed == nil || len(completed.Output) != 2 || completed.Output[0].Type != "reasoning" || completed.Output[1].Content[0].Text != "答案" {
		t.Fatalf("unexpected completed response: %+v", completed)
	}
	writer = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(writer)
	anthropic := handleAnthropicStream(ctx, strings.NewReader(events), types.DefaultModel, true, stats.Start, 0, 0, 0, "low")
	blocks := buildAnthropicResponse(types.DefaultModel, anthropic, 0, 0, 0, "low").Content
	if len(blocks) != 2 || blocks[0].Thinking != "摘要" || blocks[1].Text != "答案" || strings.Count(writer.Body.String(), "thinking_delta") != 1 {
		t.Fatal("thinking block mismatch")
	}
}

func TestImageFramesAndEditInput(t *testing.T) {
	const events = `data: {"role":"ui-component","name":"generate-image","toolCallId":"one","data":{"type":"image-title","title":"sample"}}
data: {"toolName":"GenerateImage","toolCallId":"one","data":{"type":"image-partial","b64Image":"preview"}}
data: {"toolName":"GenerateImage","toolCallId":"one","data":{"status":"success","b64Image":"final","width":1024,"format":"jpeg","generationDurationMs":234,"imageModelDisplayName":"Example"}}
data: [DONE]`
	result := duckgo.ReadImageResponse(&http.Response{Body: io.NopCloser(strings.NewReader(events))})
	if len(result.Images) != 1 || result.Images[0].Result != "final" || result.Images[0].Data.Title != "sample" {
		t.Fatalf("invalid frames: %+v", result)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	request := convert.ImageRequest("", convert.ImageEditContent("edit", "image/png", buf.Bytes()), "none")
	parts := request.Messages[0].Content.Parts
	if !request.Metadata.ToolChoice.GenerateImage || len(parts) != 2 || parts[1].Image != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(buf.Bytes()) {
		t.Fatal("missing original image")
	}
}

func TestResponsesOptions(t *testing.T) {
	var input official.ResponseAPIRequest
	if err := json.Unmarshal([]byte(`{"input":"hello","tools":[{"type":"web_search"}],"reasoning":{"effort":"medium"}}`), &input); err != nil {
		t.Fatal(err)
	}
	request := convert.ConvertAPIRequest(input.ToChatCompletionRequest())
	if request.Model != types.DefaultModel || request.ReasoningEffort != "low" || request.Metadata == nil || !request.Metadata.ToolChoice.WebSearch {
		t.Fatal("missing search or reasoning")
	}
	input.WebSearch = new(false)
	if *input.ToChatCompletionRequest().WebSearch {
		t.Fatal("explicit false should prevail")
	}
}
