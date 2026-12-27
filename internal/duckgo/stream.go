package duckgo

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	duckgotypes "aurora/typings/duckgo"
	officialtypes "aurora/typings/official"
	"aurora/util"
)

func events(body io.Reader) iter.Seq2[duckgotypes.ApiResponse, error] {
	return func(yield func(duckgotypes.ApiResponse, error) bool) {
		reader := bufio.NewReader(body)
		for {
			line, err := reader.ReadString('\n')
			if err != nil && err != io.EOF {
				yield(duckgotypes.ApiResponse{}, err)
				return
			}
			if len(line) == 0 && err == io.EOF {
				return
			}
			payload, ok := strings.CutPrefix(line, "data:")
			if !ok {
				continue
			}
			payload = strings.TrimSpace(payload)
			if payload == "[DONE]" {
				return
			}
			if !strings.HasPrefix(payload, "{") {
				continue
			}
			var event duckgotypes.ApiResponse
			if json.Unmarshal([]byte(payload), &event) != nil {
				continue
			}
			if event.Action != "" && event.Action != "success" {
				yield(event, errors.New("Duck.ai stream returned an error"))
				return
			}
			if !yield(event, nil) {
				return
			}
		}
	}
}

type StreamResult struct {
	Text         string
	Summary      string
	Annotations  []officialtypes.ChatAnnotation
	Sources      []duckgotypes.Source
	Parts        []duckgotypes.HistoryPart
	OutputTokens int
	TTFTMs       int64
	TotalMs      int64
	Err          error
}

type searchHistory struct {
	parts     []duckgotypes.HistoryPart
	citations map[int]duckgotypes.Citation
	pending   string
	position  int
}

func (history *searchHistory) record(event duckgotypes.ApiResponse) {
	if event.State == "call" && (event.ToolName == "WebSearch" || event.ToolName == "RelatedSearchTerms") {
		history.parts = append(history.parts, duckgotypes.HistoryPart{Type: event.Role, State: event.State,
			ToolCallID: event.ToolCallId, ToolName: event.ToolName, ToolArguments: event.ToolArguments})
		return
	}
	if event.State != "result" {
		return
	}
	var data duckgotypes.SearchData
	if json.Unmarshal(event.Data, &data) == nil && len(data.Citations) > 0 {
		history.citations = make(map[int]duckgotypes.Citation, len(data.Citations))
		for _, citation := range data.Citations {
			history.citations[citation.ID] = citation
		}
	}
	for _, call := range history.parts {
		if call.State == "call" && call.ToolCallID == event.ToolCallId {
			part := duckgotypes.HistoryPart{Type: event.Role, State: event.State, ToolCallID: event.ToolCallId, Result: event.Result}
			if len(data.Citations) > 0 {
				part.Data = &data
			}
			history.parts = append(history.parts, part)
			return
		}
	}
}

func (history *searchHistory) render(text string, result *StreamResult) string {
	if len(history.citations) == 0 {
		history.position += utf8.RuneCountInString(text)
		return text
	}
	const prefix = `<citation src="`
	const suffix = `"></citation>`
	text = history.pending + text
	history.pending = ""
	var rendered strings.Builder
	for len(text) > 0 {
		before, after, found := strings.Cut(text, "<")
		rendered.WriteString(before)
		history.position += utf8.RuneCountInString(before)
		if !found {
			break
		}
		candidate := text[len(before):]
		if strings.HasPrefix(candidate, prefix) {
			ids, rest, complete := strings.Cut(candidate[len(prefix):], suffix)
			if complete && strings.Trim(ids, "0123456789, ") == "" {
				for id := range strings.SplitSeq(ids, ",") {
					number, err := strconv.Atoi(strings.TrimSpace(id))
					if err != nil {
						continue
					}
					label := "[" + strconv.Itoa(number) + "]"
					start := history.position
					rendered.WriteString(label)
					history.position += len(label)
					if citation, ok := history.citations[number]; ok && citation.URL != "" {
						result.Annotations = append(result.Annotations, officialtypes.ChatAnnotation{Type: "url_citation",
							URLCitation: officialtypes.URLCitation{URL: citation.URL, Title: citation.Title, StartIndex: start, EndIndex: history.position}})
					}
				}
				text = rest
				continue
			}
			if !complete && len(candidate) < 512 {
				history.pending = candidate
				break
			}
		} else if strings.HasPrefix(prefix, candidate) {
			history.pending = candidate
			break
		}
		rendered.WriteByte('<')
		history.position++
		text = after
	}
	return rendered.String()
}

func ReadStream(body io.Reader, start time.Time, emit func(officialtypes.Delta) error) StreamResult {
	var result StreamResult
	var history searchHistory
	var text, summary, rawText strings.Builder
	appendDelta := func(delta officialtypes.Delta) error {
		if delta.Content == "" && delta.ReasoningContent == "" {
			return nil
		}
		if text.Len() == 0 && summary.Len() == 0 {
			result.TTFTMs = time.Since(start).Milliseconds()
		}
		text.WriteString(delta.Content)
		summary.WriteString(delta.ReasoningContent)
		if emit != nil {
			return emit(delta)
		}
		return nil
	}
	var hasSummaryDelta bool
	for event, err := range events(body) {
		if err != nil {
			return StreamResult{Err: err}
		}
		var delta officialtypes.Delta
		switch event.Role {
		case "tool-invocation":
			history.record(event)
		case "source":
			if event.Source != nil && event.Source.URL != "" {
				result.Sources = append(result.Sources, *event.Source)
			}
		case "reasoning":
			switch event.State {
			case "text-delta":
				delta.ReasoningContent = event.Text
				hasSummaryDelta = hasSummaryDelta || event.Text != ""
			case "done":
				if !hasSummaryDelta {
					delta.ReasoningContent = strings.Join(event.SummaryText, "\n")
				}
				hasSummaryDelta = false
			}
		case "assistant", "":
			if len(history.parts) > 0 {
				rawText.WriteString(event.Message)
			}
			delta.Content = history.render(event.Message, &result)
		}
		if err := appendDelta(delta); err != nil {
			return StreamResult{Err: err}
		}
	}
	if err := appendDelta(officialtypes.Delta{Content: history.pending}); err != nil {
		return StreamResult{Err: err}
	}
	if len(history.parts) > 0 && rawText.Len() > 0 {
		result.Parts = append(history.parts, duckgotypes.HistoryPart{Type: "text", Text: rawText.String()})
	}
	result.Text = text.String()
	result.Summary = summary.String()
	result.OutputTokens = util.CountToken(result.Text) + util.CountToken(result.Summary)
	result.TotalMs = time.Since(start).Milliseconds()
	return result
}
