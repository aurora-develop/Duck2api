package duckgo

import "encoding/json"

type Source struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Site  string `json:"site,omitempty"`
}

type SearchData struct {
	Version      int        `json:"version"`
	MarkerFormat string     `json:"markerFormat"`
	URLs         []string   `json:"urls"`
	Citations    []Citation `json:"citations"`
}

type Citation struct {
	ID         int      `json:"id"`
	URL        string   `json:"url"`
	Title      string   `json:"title"`
	Domain     string   `json:"domain,omitempty"`
	RootDomain string   `json:"root_domain,omitempty"`
	SiteName   *string  `json:"site_name"`
	Published  *string  `json:"published"`
	ChunkIDs   []string `json:"chunkIds,omitempty"`
}

type ImagePartData struct {
	B64Image              string `json:"b64Image"`
	Format                string `json:"format"`
	Width                 int    `json:"width,omitempty"`
	Height                int    `json:"height,omitempty"`
	Status                string `json:"status,omitempty"`
	GenerationDurationMs  int64  `json:"generationDurationMs,omitempty"`
	Title                 string `json:"title,omitempty"`
	ImageModelDisplayName string `json:"imageModelDisplayName,omitempty"`
	Type                  string `json:"type,omitempty"`
}

type ImagePart struct {
	Type   string         `json:"type"`
	Result string         `json:"result,omitempty"`
	Format string         `json:"format,omitempty"`
	Width  int            `json:"width,omitempty"`
	Height int            `json:"height,omitempty"`
	Data   *ImagePartData `json:"data,omitempty"`
}

type ApiResponse struct {
	Text          string          `json:"text,omitempty"`
	SummaryText   []string        `json:"summaryText,omitempty"`
	ToolArguments string          `json:"toolArguments,omitempty"`
	Source        *Source         `json:"source,omitempty"`
	Message       string          `json:"message"`
	Created       int             `json:"created"`
	Id            string          `json:"id"`
	Action        string          `json:"action"`
	Model         string          `json:"model"`
	Role          string          `json:"role,omitempty"`
	State         string          `json:"state,omitempty"`
	Name          string          `json:"name,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	ToolCallId    string          `json:"toolCallId,omitempty"`
	Result        string          `json:"result,omitempty"`
	Parts         []ImagePart     `json:"parts,omitempty"`
	Data          json.RawMessage `json:"data,omitempty"`
}

func (data ImagePartData) Final() bool {
	return data.Type != "image-partial" && (data.Status == "" || data.Status == "success" || data.Status == "completed")
}
