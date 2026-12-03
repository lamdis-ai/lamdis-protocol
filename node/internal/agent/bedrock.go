package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/vision"
)

// Bedrock is a text model on Amazon Bedrock, called through the Converse API
// with the host's own AWS role, so there is no key to hold. It is used for
// the structured, text-only steps (reading transcribed documents into
// records, sorting replies, matching form fields): those are most of the
// calls and none of them needs to see an image.
type Bedrock struct {
	Model     string // e.g. us.amazon.ergo-1.0
	Region    string
	MaxTokens int
	Creds     *vision.CredentialSource
	HTTP      *http.Client
	// Base replaces https://bedrock-runtime.<region>.amazonaws.com (tests).
	Base string
}

// NewBedrock returns a Bedrock model, or nil without a model id.
func NewBedrock(model, region string) *Bedrock {
	if strings.TrimSpace(model) == "" {
		return nil
	}
	if region == "" {
		region = "us-east-1"
	}
	return &Bedrock{Model: model, Region: region, Creds: &vision.CredentialSource{}, HTTP: newModelClient()}
}

type cvBlock struct {
	Text       string        `json:"text,omitempty"`
	ToolUse    *cvToolUse    `json:"toolUse,omitempty"`
	ToolResult *cvToolResult `json:"toolResult,omitempty"`
}

type cvToolUse struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type cvToolResult struct {
	ToolUseID string    `json:"toolUseId"`
	Content   []cvBlock `json:"content"`
}

type cvMessage struct {
	Role    string    `json:"role"`
	Content []cvBlock `json:"content"`
}

// Complete sends one turn. Attachments are refused: this model reads text.
func (b *Bedrock) Complete(ctx context.Context, msgs []Message, tools []ToolSpec) (Message, Usage, error) {
	var system []cvBlock
	var conv []cvMessage
	add := func(role string, blk cvBlock) {
		// Converse wants alternating turns; consecutive same-role blocks merge.
		if n := len(conv); n > 0 && conv[n-1].Role == role {
			conv[n-1].Content = append(conv[n-1].Content, blk)
			return
		}
		conv = append(conv, cvMessage{Role: role, Content: []cvBlock{blk}})
	}
	for _, m := range msgs {
		for _, p := range m.parts {
			if p.Type != "text" {
				return Message{}, Usage{}, fmt.Errorf("bedrock: %s reads text only; transcribe files first", b.Model)
			}
		}
		switch m.Role {
		case "system":
			system = append(system, cvBlock{Text: m.Content})
		case "tool":
			add("user", cvBlock{ToolResult: &cvToolResult{ToolUseID: m.ToolCallID, Content: []cvBlock{{Text: orSpace(m.Content)}}}})
		case "assistant":
			if strings.TrimSpace(m.Content) != "" {
				add("assistant", cvBlock{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				in := json.RawMessage(tc.Function.Arguments)
				if !json.Valid(in) {
					in = json.RawMessage(`{}`)
				}
				add("assistant", cvBlock{ToolUse: &cvToolUse{ToolUseID: tc.ID, Name: tc.Function.Name, Input: in}})
			}
		default:
			text := m.Content
			for _, p := range m.parts {
				text += "\n" + p.Text
			}
			add("user", cvBlock{Text: orSpace(text)})
		}
	}
	body := map[string]any{"messages": conv}
	if len(system) > 0 {
		body["system"] = system
	}
	maxTok := b.MaxTokens
	if maxTok <= 0 {
		maxTok = 4000
	}
	body["inferenceConfig"] = map[string]any{"maxTokens": maxTok}
	if len(tools) > 0 {
		var ts []map[string]any
		for _, t := range tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			ts = append(ts, map[string]any{"toolSpec": map[string]any{"name": t.Name, "description": t.Description, "inputSchema": map[string]any{"json": params}}})
		}
		tc := map[string]any{"tools": ts}
		if len(tools) == 1 {
			// One tool means the caller wants exactly that answer shape.
			tc["toolChoice"] = map[string]any{"tool": map[string]any{"name": tools[0].Name}}
		}
		body["toolConfig"] = tc
	}
	payload, _ := json.Marshal(body)
	base := b.Base
	if base == "" {
		base = "https://bedrock-runtime." + b.Region + ".amazonaws.com"
	}
	u := base + "/model/" + url.PathEscape(b.Model) + "/converse"
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return Message{}, Usage{}, ctx.Err()
			case <-time.After(time.Duration(attempt*2) * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
		if err != nil {
			return Message{}, Usage{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		if b.Base == "" {
			cr, err := b.Creds.Get(ctx)
			if err != nil {
				return Message{}, Usage{}, err
			}
			vision.SignV4(req, payload, cr, b.Region, "bedrock", time.Now())
		}
		resp, err := b.HTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("bedrock: %d %s", resp.StatusCode, trunc(string(raw), 200))
			continue
		}
		if resp.StatusCode/100 != 2 {
			return Message{}, Usage{}, fmt.Errorf("bedrock: %d %s", resp.StatusCode, trunc(string(raw), 300))
		}
		var out struct {
			Output struct {
				Message struct {
					Content []struct {
						Text    string     `json:"text"`
						ToolUse *cvToolUse `json:"toolUse"`
					} `json:"content"`
				} `json:"message"`
			} `json:"output"`
			Usage struct {
				InputTokens  int `json:"inputTokens"`
				OutputTokens int `json:"outputTokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return Message{}, Usage{}, fmt.Errorf("bedrock: unreadable answer")
		}
		msg := Message{Role: "assistant"}
		for _, c := range out.Output.Message.Content {
			if c.Text != "" {
				msg.Content += c.Text
			}
			if c.ToolUse != nil {
				tc := ToolCall{ID: c.ToolUse.ToolUseID, Type: "function"}
				tc.Function.Name = c.ToolUse.Name
				tc.Function.Arguments = string(c.ToolUse.Input)
				msg.ToolCalls = append(msg.ToolCalls, tc)
			}
		}
		return msg, Usage{Prompt: out.Usage.InputTokens, Completion: out.Usage.OutputTokens}, nil
	}
	return Message{}, Usage{}, lastErr
}

func orSpace(s string) string {
	if strings.TrimSpace(s) == "" {
		return " "
	}
	return s
}
