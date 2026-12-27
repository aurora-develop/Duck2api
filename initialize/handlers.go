package initialize

import (
	duckgoConvert "aurora/conversion/requests/duckgo"
	"aurora/httpclient/bogdanfinn"
	"aurora/internal/duckgo"
	"aurora/internal/proxys"
	duckgotypes "aurora/typings/duckgo"
	officialtypes "aurora/typings/official"
	"aurora/util"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type Handler struct {
	proxy *proxys.IProxy
}

func NewHandle(proxy *proxys.IProxy) *Handler {
	// Wire up file store for file_id resolution in chat
	duckgoConvert.FileStore = func(fileID string) (string, string, []byte, bool) {
		f, ok := fileStorage[fileID]
		if !ok {
			return "", "", nil, false
		}
		return f.Filename, f.MimeType, f.Bytes, true
	}
	return &Handler{proxy: proxy}
}

func optionsHandler(c *gin.Context) {
	// Set headers for CORS
	c.Header("Access-Control-Allow-Origin", "*")
	c.Header("Access-Control-Allow-Methods", "POST")
	c.Header("Access-Control-Allow-Headers", "*")
	c.JSON(200, gin.H{
		"message": "pong",
	})
}

func (h *Handler) duckduckgo(c *gin.Context) {
	var original_request officialtypes.APIRequest
	err := c.BindJSON(&original_request)
	if err != nil {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "Request must be proper JSON",
			"type":    "invalid_request_error",
			"param":   nil,
			"code":    err.Error(),
		}})
		return
	}

	// Resolve thinking effort: request field takes precedence, then CLAUDE_CODE_EFFORT_LEVEL env.
	effort := original_request.ReasoningEffort
	if effort == "" {
		effort = os.Getenv("CLAUDE_CODE_EFFORT_LEVEL")
		original_request.ReasoningEffort = effort
	}

	// Input token counting + prompt-cache simulation (cache creation / hit).
	inputTokens := util.CountMessagesTokens(original_request.Messages)
	promptHash := util.HashPrompt(messagesText(original_request.Messages))
	cacheCreation, cacheRead := util.RecordCache(promptHash, inputTokens)
	cachedTokens := cacheRead // a cache hit is what gets reported in usage

	start := time.Now()
	translated_request, response, err := h.startDuckDuckGoRequest(original_request)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	defer response.Body.Close()

	// Debug: log upstream response status
	if response.StatusCode != 200 {
		bodyBytes, _ := io.ReadAll(response.Body)
		log.Printf("[DEBUG] DuckDuckGo returned %d: %s", response.StatusCode, string(bodyBytes))
		// Reconstruct response for error handler
		c.JSON(response.StatusCode, gin.H{"error": gin.H{
			"message": string(bodyBytes),
			"type":    "upstream_error",
			"code":    response.Status,
			"model":   translated_request.Model,
		}})
		return
	}

	stats := duckgo.HandlerStats{
		Start:        start,
		PromptTokens: inputTokens,
		CachedTokens: cachedTokens,
		Effort:       effort,
	}

	// Cache breakdown is known before streaming starts, so set these headers
	// before the first chunk is flushed (works for both stream and non-stream).
	setCacheHeaders(c, promptHash, cacheCreation, cacheRead)

	result := duckgo.Handler(c, response, translated_request, original_request.Stream, stats)

	// Timing is only known after the stream completes. For non-stream this header
	// is delivered; for stream the same values are in the final usage chunk.
	c.Header("X-TTFT-Ms", fmt.Sprintf("%d", result.TTFTMs))
	c.Header("X-Total-Time-Ms", fmt.Sprintf("%d", result.TotalMs))

	if c.Writer.Status() != 200 {
		return
	}
	if !original_request.Stream {
		c.JSON(200, result.ChatCompletion(translated_request.Model, stats))
	} else {
		c.String(200, "data: [DONE]\n\n")
	}
}

// messagesText concatenates message contents into a single string for cache keying.
func messagesText(messages []officialtypes.ApiMessage) string {
	var sb strings.Builder
	for _, msg := range messages {
		sb.WriteString(util.MessageText(msg.EffectiveContent()))
		sb.WriteString("\n")
	}
	return sb.String()
}

// setCacheHeaders sets both the existing custom cache headers and the standard
// HTTP cache headers (X-Cache / Age) that external cache-statistics software
// (Varnish, Squid, CDNs, monitoring) can read.
func setCacheHeaders(c *gin.Context, promptHash string, cacheCreation, cacheRead int) {
	c.Header("X-Cache-Creation-Tokens", fmt.Sprintf("%d", cacheCreation))
	c.Header("X-Cache-Read-Tokens", fmt.Sprintf("%d", cacheRead))
	xCache, age := util.CacheHeaders(promptHash)
	c.Header("X-Cache", xCache)
	if xCache == "HIT" {
		c.Header("Age", fmt.Sprintf("%d", age))
	}
}

func (h *Handler) responses(c *gin.Context) {
	var responseRequest officialtypes.ResponseAPIRequest
	err := c.BindJSON(&responseRequest)
	if err != nil {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "Request must be proper JSON",
			"type":    "invalid_request_error",
			"param":   nil,
			"code":    err.Error(),
		}})
		return
	}

	// Resolve thinking effort: request field takes precedence, then CLAUDE_CODE_EFFORT_LEVEL env.
	chatRequest := responseRequest.ToChatCompletionRequest()
	effort := chatRequest.ReasoningEffort
	if effort == "" {
		effort = os.Getenv("CLAUDE_CODE_EFFORT_LEVEL")
	}

	chatRequest.ReasoningEffort = effort

	// Input token counting + prompt-cache simulation.
	inputTokens := util.CountMessagesTokens(chatRequest.Messages)
	promptHash := util.HashPrompt(messagesText(chatRequest.Messages))
	cacheCreation, cacheRead := util.RecordCache(promptHash, inputTokens)
	cachedTokens := cacheRead

	// Cache breakdown is known before streaming starts, so set these headers
	// before the first chunk is flushed (works for both stream and non-stream).
	setCacheHeaders(c, promptHash, cacheCreation, cacheRead)

	start := time.Now()
	translatedRequest, response, err := h.startDuckDuckGoRequest(chatRequest)
	if err != nil {
		c.JSON(500, gin.H{
			"error": err.Error(),
		})
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		c.JSON(response.StatusCode, gin.H{
			"error": duckgo.ReadResponseError(response).Error(),
		})
		return
	}

	stats := duckgo.HandlerStats{
		Start:        start,
		PromptTokens: inputTokens,
		CachedTokens: cachedTokens,
		Effort:       effort,
	}

	if responseRequest.Stream {
		handleResponsesStream(c, response.Body, translatedRequest.Model, stats)
		return
	}

	result := duckgo.Handler(c, response, translatedRequest, false, stats)
	c.Header("X-TTFT-Ms", fmt.Sprintf("%d", result.TTFTMs))
	c.Header("X-Total-Time-Ms", fmt.Sprintf("%d", result.TotalMs))

	if result.Err == nil {
		c.JSON(http.StatusOK, completeResponse(result, translatedRequest.Model, stats))
	}
}

func (h *Handler) startDuckDuckGoRequest(originalRequest officialtypes.APIRequest) (duckgotypes.ApiRequest, *http.Response, error) {
	proxyUrl := h.proxy.GetProxyIP()
	client := bogdanfinn.NewStdClient()
	token, err := duckgo.InitXVQD(client, proxyUrl)
	if err != nil {
		return duckgotypes.ApiRequest{}, nil, err
	}

	translatedRequest := duckgoConvert.ConvertAPIRequest(originalRequest)
	response, err := duckgo.POSTconversation(client, translatedRequest, token, proxyUrl)
	if err != nil {
		return duckgotypes.ApiRequest{}, nil, err
	}
	return translatedRequest, response, nil
}

func responseSummary(text string) officialtypes.ResponseOutput {
	return officialtypes.ResponseOutput{
		ID: "rs_" + util.RandomHexadecimalString(), Type: "reasoning", Status: "completed",
		Summary: []officialtypes.SummaryPart{{Type: "summary_text", Text: text}},
	}
}

func completeResponse(result duckgo.StreamResult, model string, stats duckgo.HandlerStats) officialtypes.ResponseAPI {
	response := officialtypes.NewResponseAPIFull(result.Text, model, int64(stats.PromptTokens), int64(result.OutputTokens),
		int64(stats.CachedTokens), result.TTFTMs, result.TotalMs, stats.Effort)
	part := &response.Output[0].Content[0]
	response.Output[0].Parts = result.Parts
	for _, annotation := range result.Annotations {
		part.Annotations = append(part.Annotations, officialtypes.ResponseAnnotation{Type: annotation.Type, URLCitation: annotation.URLCitation})
	}
	response.Sources = result.Sources
	if result.Summary != "" {
		response.Output = append([]officialtypes.ResponseOutput{responseSummary(result.Summary)}, response.Output...)
	}
	return response
}

func handleResponsesStream(c *gin.Context, body io.Reader, model string, stats duckgo.HandlerStats) duckgo.StreamResult {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	sequence := 0
	send := func(event officialtypes.ResponseStreamEvent) error {
		sequence++
		event.Sequence = sequence
		_, err := c.Writer.WriteString("event: " + event.Type + "\ndata: " + event.String() + "\n\n")
		c.Writer.Flush()
		return err
	}
	inProgress := officialtypes.NewResponseAPIWithModel("", model)
	inProgress.Status = "in_progress"
	inProgress.Output = []officialtypes.ResponseOutput{}
	inProgress.Usage = officialtypes.ResponseUsage{InputTokens: stats.PromptTokens}
	send(officialtypes.ResponseStreamEvent{Type: "response.created", Response: &inProgress})

	var reasoning *officialtypes.ResponseOutput
	var summary strings.Builder
	output := officialtypes.NewResponseOutput("")
	output.Status = "in_progress"
	messageStarted := false
	index := 0
	startMessage := func() {
		if messageStarted {
			return
		}
		messageStarted = true
		if reasoning != nil {
			reasoning.Status = "completed"
			reasoning.Summary[0].Text = summary.String()
			send(officialtypes.ResponseStreamEvent{Type: "response.reasoning_summary_text.done", ItemID: reasoning.ID, OutputIndex: &index, SummaryIndex: new(0), Text: summary.String()})
			send(officialtypes.ResponseStreamEvent{Type: "response.reasoning_summary_part.done", ItemID: reasoning.ID, OutputIndex: &index, SummaryIndex: new(0), Part: reasoning.Summary[0]})
			send(officialtypes.ResponseStreamEvent{Type: "response.output_item.done", Item: reasoning, OutputIndex: &index})
			index++
		}
		send(officialtypes.ResponseStreamEvent{Type: "response.output_item.added", OutputIndex: &index, Item: &output})
		send(officialtypes.ResponseStreamEvent{Type: "response.content_part.added", OutputIndex: &index, ItemID: output.ID, ContentIndex: new(0), Part: output.Content[0]})
	}
	result := duckgo.ReadStream(body, stats.Start, func(delta officialtypes.Delta) error {
		if delta.ReasoningContent != "" {
			if reasoning == nil {
				item := responseSummary("")
				item.Status = "in_progress"
				reasoning = &item
				send(officialtypes.ResponseStreamEvent{Type: "response.output_item.added", OutputIndex: &index, Item: reasoning})
				send(officialtypes.ResponseStreamEvent{Type: "response.reasoning_summary_part.added", OutputIndex: &index, ItemID: item.ID, SummaryIndex: new(0), Part: item.Summary[0]})
			}
			summary.WriteString(delta.ReasoningContent)
			return send(officialtypes.ResponseStreamEvent{Type: "response.reasoning_summary_text.delta", OutputIndex: &index, ItemID: reasoning.ID, SummaryIndex: new(0), Delta: delta.ReasoningContent})
		}
		startMessage()
		return send(officialtypes.ResponseStreamEvent{Type: "response.output_text.delta", OutputIndex: &index, ItemID: output.ID, ContentIndex: new(0), Delta: delta.Content})
	})
	if result.Err != nil {
		inProgress.Status = "failed"
		inProgress.Error = gin.H{"code": "server_error", "message": "Duck.ai stream failed"}
		send(officialtypes.ResponseStreamEvent{Type: "response.failed", Response: &inProgress})
		return result
	}
	startMessage()
	completed := completeResponse(result, model, stats)
	if reasoning != nil {
		completed.Output[0].ID = reasoning.ID
	}
	part := completed.Output[index].Content[0]
	for idx, annotation := range part.Annotations {
		send(officialtypes.ResponseStreamEvent{Type: "response.output_text.annotation.added", OutputIndex: &index, ItemID: output.ID, ContentIndex: new(0), AnnotationIndex: &idx, Annotation: &annotation})
	}
	send(officialtypes.ResponseStreamEvent{Type: "response.output_text.done", OutputIndex: &index, ItemID: output.ID, ContentIndex: new(0), Text: result.Text})
	send(officialtypes.ResponseStreamEvent{Type: "response.content_part.done", OutputIndex: &index, ItemID: output.ID, ContentIndex: new(0), Part: part})
	send(officialtypes.ResponseStreamEvent{Type: "response.output_item.done", OutputIndex: &index, Item: &completed.Output[index]})
	send(officialtypes.ResponseStreamEvent{Type: "response.completed", Response: &completed})
	return result
}

func (h *Handler) imageGenerations(c *gin.Context) {
	var req officialtypes.ImageGenerationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "Request must be proper JSON",
			"type":    "invalid_request_error",
			"param":   nil,
			"code":    err.Error(),
		}})
		return
	}

	if req.Prompt == "" {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "prompt is required",
			"type":    "invalid_request_error",
			"param":   "prompt",
			"code":    "missing_prompt",
		}})
		return
	}

	h.requestImage(c, req.Model, req.Prompt, req.ReasoningEffort)
}

func (h *Handler) requestImage(c *gin.Context, model string, content any, effort string) {
	proxyUrl := h.proxy.GetProxyIP()
	client := bogdanfinn.NewStdClient()
	token, err := duckgo.InitXVQD(client, proxyUrl)
	if err != nil {
		c.JSON(500, gin.H{"error": gin.H{
			"message": "Failed to initialize VQD token",
			"type":    "internal_server_error",
			"code":    err.Error(),
		}})
		return
	}

	translatedRequest := duckgoConvert.ImageRequest(model, content, effort)

	response, err := duckgo.POSTconversation(client, translatedRequest, token, proxyUrl)
	if err != nil {
		c.JSON(500, gin.H{"error": gin.H{
			"message": "Failed to generate image",
			"type":    "internal_server_error",
			"code":    err.Error(),
		}})
		return
	}
	defer response.Body.Close()

	if response.StatusCode != 200 {
		c.JSON(response.StatusCode, gin.H{"error": gin.H{
			"message": duckgo.ReadResponseError(response).Error(),
			"type":    "api_error",
			"code":    "upstream_error",
		}})
		return
	}

	writeImageResponse(c, duckgo.ReadImageResponse(response))
}

func writeImageResponse(c *gin.Context, result duckgo.ImageResult) {
	imageData := make([]officialtypes.ImageData, 0, len(result.Images))
	for _, img := range result.Images {
		b64 := img.Result
		if b64 == "" && img.Data != nil {
			b64 = img.Data.B64Image
		}
		if b64 == "" {
			continue
		}
		item := officialtypes.ImageData{B64JSON: b64, RevisedPrompt: result.Text, Format: img.Format, Width: img.Width, Height: img.Height}
		if img.Data != nil {
			item.Title = img.Data.Title
			item.ImageModel = img.Data.ImageModelDisplayName
			item.GenerationDurationMs = img.Data.GenerationDurationMs
			if item.GenerationDurationMs > 0 {
				c.Writer.Header().Add("Server-Timing", fmt.Sprintf("image;dur=%d", item.GenerationDurationMs))
			}
		}
		imageData = append(imageData, item)
	}

	if len(imageData) == 0 {
		c.JSON(500, gin.H{"error": gin.H{
			"message": "No images were generated",
			"type":    "internal_server_error",
			"code":    "no_images",
		}})
		return
	}
	c.JSON(200, officialtypes.ImageGenerationResponse{
		Created: time.Now().Unix(),
		Data:    imageData,
	})
}

func (h *Handler) imageEdits(c *gin.Context) {
	// Parse multipart form
	if err := c.Request.ParseMultipartForm(32 << 20); err != nil {
		// Try JSON body for base64 input
		var req officialtypes.ImageEditRequest
		if jsonErr := c.ShouldBindJSON(&req); jsonErr != nil {
			c.JSON(400, gin.H{"error": gin.H{
				"message": "Request must be multipart form or proper JSON",
				"type":    "invalid_request_error",
				"param":   nil,
				"code":    err.Error(),
			}})
			return
		}
		h.handleImageEditJSON(c, req)
		return
	}

	// Multipart form handling
	prompt := c.Request.FormValue("prompt")
	if prompt == "" {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "prompt is required",
			"type":    "invalid_request_error",
			"param":   "prompt",
			"code":    "missing_prompt",
		}})
		return
	}

	model := c.Request.FormValue("model")

	// Read image file
	file, _, err := c.Request.FormFile("image")
	if err != nil {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "image file is required",
			"type":    "invalid_request_error",
			"param":   "image",
			"code":    "missing_image",
		}})
		return
	}
	defer file.Close()

	imageBytes, err := io.ReadAll(file)
	if err != nil {
		c.JSON(500, gin.H{"error": gin.H{
			"message": "Failed to read image file",
			"type":    "internal_server_error",
			"code":    err.Error(),
		}})
		return
	}

	h.doImageEdit(c, prompt, model, imageBytes, c.Request.FormValue("reasoning_effort"))
}

func (h *Handler) handleImageEditJSON(c *gin.Context, req officialtypes.ImageEditRequest) {
	if req.Prompt == "" {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "prompt is required",
			"type":    "invalid_request_error",
			"param":   "prompt",
			"code":    "missing_prompt",
		}})
		return
	}

	if req.Image == "" {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "image is required",
			"type":    "invalid_request_error",
			"param":   "image",
			"code":    "missing_image",
		}})
		return
	}

	encoded := strings.TrimSpace(req.Image)
	if strings.HasPrefix(encoded, "data:") {
		_, encoded, _ = strings.Cut(encoded, ",")
	}
	imageBytes, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "Invalid base64 image", "type": "invalid_request_error", "param": "image"}})
		return
	}
	h.doImageEdit(c, req.Prompt, req.Model, imageBytes, req.ReasoningEffort)
}

func (h *Handler) doImageEdit(c *gin.Context, prompt, model string, imageBytes []byte, effort string) {
	mimeType := http.DetectContentType(imageBytes)
	if !strings.HasPrefix(mimeType, "image/") {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "Expected image data", "type": "invalid_request_error", "param": "image"}})
		return
	}
	h.requestImage(c, model, duckgoConvert.ImageEditContent(prompt, mimeType, imageBytes), effort)
}

func (h *Handler) engines(c *gin.Context) {
	models, statusCode, err := fetchDuckDuckGoModels(h.proxy.GetProxyIP())
	if err != nil {
		c.JSON(statusCode, gin.H{"error": gin.H{
			"message": err.Error(),
			"type":    "upstream_error",
			"code":    "models_fetch_failed",
		}})
		return
	}

	c.JSON(http.StatusOK, models)
}
