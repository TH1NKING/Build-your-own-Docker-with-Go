package model

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

type chunk struct {
	Choices []struct {
		Index  int    `json:"index"`
		Finish string `json:"finish_reason"`
		Delta  struct {
			Role    string `json:"role"`
			Content string `json:"content"`
			Calls   []struct {
				Index *int `json:"index"`
				ToolCall
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

func stream(body *io.LimitedReader, delta func(string)) (Message, error) {
	lines := bufio.NewScanner(body)
	lines.Buffer(nil, 1<<20)
	var text, arguments strings.Builder
	var m Message
	var call ToolCall
	var finish string
	var event []string
	for lines.Scan() {
		line := lines.Text()
		if line != "" {
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				event = append(event, strings.TrimPrefix(data, " "))
			}
			continue
		}
		if len(event) == 0 {
			continue
		}
		data := strings.Join(event, "\n")
		event = nil
		if data == "[DONE]" {
			m.Content = text.String()
			if call.ID != "" || arguments.Len() > 0 {
				call.Function.Arguments = arguments.String()
				m.ToolCalls = []ToolCall{call}
			}
			return validate(m, finish)
		}
		var part chunk
		if !utf8.ValidString(data) || json.Unmarshal([]byte(data), &part) != nil {
			return Message{}, ErrProtocol
		}
		if len(part.Choices) == 0 && len(part.Usage) > 0 && finish != "" {
			continue
		}
		if len(part.Choices) != 1 || part.Choices[0].Index != 0 || finish != "" {
			return Message{}, ErrProtocol
		}
		d := part.Choices[0].Delta
		finish = part.Choices[0].Finish
		if d.Role != "" {
			if d.Role != "assistant" {
				return Message{}, ErrProtocol
			}
			m.Role = d.Role
		}
		if d.Content != "" {
			text.WriteString(d.Content)
			if text.Len() > 128<<10 {
				return Message{}, ErrProtocol
			}
			delta(d.Content)
		}
		if len(d.Calls) == 0 {
			continue
		}
		c := d.Calls[0]
		if len(d.Calls) != 1 || c.Index == nil || *c.Index != 0 {
			return Message{}, ErrProtocol
		}
		if call.ID == "" {
			if c.ID == "" || c.Type != "function" {
				return Message{}, ErrProtocol
			}
			call = c.ToolCall
		} else if c.ID != "" || (c.Type != "" && c.Type != "function") {
			return Message{}, ErrProtocol
		} else {
			call.Function.Name += c.Function.Name
		}
		arguments.WriteString(c.Function.Arguments)
		if arguments.Len() > 128<<10 || len(call.Function.Name) > 128 {
			return Message{}, ErrProtocol
		}
	}
	if body.N == 0 || lines.Err() == bufio.ErrTooLong {
		return Message{}, ErrProtocol
	}
	// EOF before [DONE] is an interrupted transport even after a finish reason.
	return Message{}, &RetryableError{}
}
