package duckgo

import (
	duckgotypes "aurora/typings/duckgo"
	"encoding/json"
	"net/http"
	"strings"
)

// ImageResult holds the extracted image data from the SSE stream
type ImageResult struct {
	Text   string
	Images []duckgotypes.ImagePart
}

// ReadImageResponse reads the SSE response and extracts both text and image parts
func ReadImageResponse(response *http.Response) ImageResult {
	var text strings.Builder
	var images []duckgotypes.ImagePart
	titles := make(map[string]string)
	for event, err := range events(response.Body) {
		if err != nil {
			return ImageResult{}
		}
		if event.Role == "assistant" || event.Role == "" {
			text.WriteString(event.Message)
		}
		for _, part := range event.Parts {
			if part.Type != "generated-image" && part.Type != "image" {
				continue
			}
			if part.Data != nil && !part.Data.Final() {
				continue
			}
			images = append(images, part)
		}
		if event.ToolName != "GenerateImage" && event.Name != "generate-image" {
			continue
		}
		var data duckgotypes.ImagePartData
		if json.Unmarshal(event.Data, &data) != nil {
			continue
		}
		if data.Type == "image-title" {
			titles[event.ToolCallId] = data.Title
			continue
		}
		if !data.Final() || data.B64Image == "" {
			continue
		}
		if data.Title == "" {
			data.Title = titles[event.ToolCallId]
		}
		images = append(images, duckgotypes.ImagePart{
			Type: "generated-image", Data: &data, Result: data.B64Image,
			Format: data.Format, Width: data.Width, Height: data.Height,
		})
	}
	return ImageResult{Text: text.String(), Images: images}
}
