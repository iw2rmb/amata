package progress

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/iw2rmb/amata/internal/executor"
)

// Leave room for escaped text in both the Amata record and Ploy's job log frame.
const maxDetailBytes = 16 * 1024

type outputWriter struct {
	mu         sync.Mutex
	controller *jsonlController
	record     jsonlRecord
	pending    []byte
	closed     bool
	part       int
	preview    jsonPreview
}

// BindStepOutput sends process output only to the JSONL stream. Local renderers
// consume step artifacts independently. Flush both writers before finishing the attempt.
func BindStepOutput(sink Sink, ctx *executor.StepContext) func() {
	c, ok := sink.(*jsonlController)
	if !ok {
		return func() {}
	}
	step := &jsonlStep{Flow: ctx.FlowName, Index: ctx.StepIndex, ID: ctx.Step.ID, Type: ctx.Step.ExecutorType()}
	makeWriter := func(stream string) *outputWriter {
		return &outputWriter{
			controller: c,
			record: jsonlRecord{
				Kind:           "step_output",
				RunID:          ctx.RunID,
				Step:           step,
				ExecutionLabel: ctx.ExecutionLabel,
				Stream:         stream,
			},
		}
	}

	out, errOut := makeWriter("stdout"), makeWriter("stderr")
	ctx.Stdout, ctx.Stderr = out, errOut
	return func() { out.flush(); errOut.flush() }
}

func (w *outputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	if w.closed {
		return n, nil
	}
	for len(p) > 0 {
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		for len(line) > 0 {
			take := min(len(line), maxDetailBytes+1-len(w.pending))
			w.pending = append(w.pending, line[:take]...)
			line = line[take:]
			if len(w.pending) > maxDetailBytes {
				end := maxDetailBytes
				for back := 0; back < utf8.UTFMax-1 && !utf8.RuneStart(w.pending[end]); back++ {
					end--
				}
				w.emit(w.pending[:end], false)
				w.pending = append(w.pending[:0], w.pending[end:]...)
			}
		}
		if complete {
			w.emit(w.pending, true)
			w.pending = w.pending[:0]
		}
		p = rest
	}
	return n, nil
}

func (w *outputWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if len(w.pending) > 0 {
		w.emit(w.pending, true)
		w.pending = nil
	}
}

func (w *outputWriter) emit(piece []byte, final bool) {
	rec := w.record
	rec.At = time.Now().UTC()
	rec.Detail = string(piece)
	native := rec.Stream == "stdout" && isAgentStepType(rec.Step.Type)
	if !final || w.part > 0 {
		w.part++
		rec.Part = w.part
		if native {
			w.preview.write(piece)
		}
		if final {
			rec.Parts = rec.Part
			if native && !w.preview.full {
				rec.Summary = agentEventSummary(rec.Step.Type, w.preview.data)
			}
			w.part = 0
			w.preview = jsonPreview{}
		}
	} else if native {
		content := bytes.TrimSpace(piece)
		if len(content) > 0 && content[0] == '{' && json.Valid(content) {
			rec.Detail = json.RawMessage(content)
			rec.Summary = agentEventSummary(rec.Step.Type, content)
		} else {
			rec.Summary = outputSummary(string(piece))
		}
	}
	previewPlainText := native && rec.Part == 1 && !bytes.HasPrefix(bytes.TrimSpace(piece), []byte("{"))
	if previewPlainText || (rec.Stream == "stderr" && rec.Part <= 1) {
		rec.Summary = outputSummary(string(piece))
	}

	w.controller.mu.Lock()
	defer w.controller.mu.Unlock()
	_ = w.controller.enc.Encode(rec)
}

// Keep the small event fields surrounding large JSON strings (typically command
// output). The standard decoder interprets this preview only for a summary.
// Fragments always carry the original text.
type jsonPreview struct {
	data                            []byte
	inString, escape, dropped, full bool
	start                           int
}

func (p *jsonPreview) write(chunk []byte) {
	if p.full {
		return
	}
	for _, b := range chunk {
		if len(p.data) >= maxDetailBytes {
			p.full = true
			return
		}
		if !p.inString {
			p.data = append(p.data, b)
			if b == '"' {
				p.inString = true
				p.start = len(p.data)
			}
			continue
		}
		end := b == '"' && !p.escape
		if !p.dropped || end {
			p.data = append(p.data, b)
		}
		if end {
			p.inString = false
			p.dropped = false
		} else if !p.dropped && len(p.data)-p.start > 1024 {
			// Retain a valid UTF-8/JSON string prefix for long commands.
			prefix := p.data[p.start-1 : p.start+320]
			for len(prefix) > 1 {
				if utf8.Valid(prefix) && json.Valid(append(prefix, '"')) {
					break
				}
				prefix = prefix[:len(prefix)-1]
			}
			p.data = append(p.data[:p.start-1+len(prefix)], "..."...)
			p.dropped = true
		}
		p.escape = b == '\\' && !p.escape
	}
}

func agentEventSummary(provider string, raw []byte) string {
	var event map[string]any
	if err := json.Unmarshal(raw, &event); err != nil {
		return ""
	}
	kind, _ := stringField(event, "type")
	summary := ""
	switch provider {
	case "codex":
		item, _ := mapField(event, "item")
		if action, ok := codexActionFromItemEntry(event, time.Time{}, false, time.Time{}, false); ok {
			summary = kind + " " + action.Content
			if exitCode, ok := item["exit_code"].(float64); ok {
				summary = boundedText(summary, 288) + fmt.Sprintf(" (exit %.0f)", exitCode)
			}
		} else if text, ok := stringField(item, "text"); ok {
			summary = text
		}
	case "claude", "nessy":
		action, text, _ := claudeEventDescription(event)
		if action != "" {
			summary = strings.TrimSpace(action + " " + text)
		}
		blocks, _ := claudeContentBlocks(event)
		for _, rawBlock := range blocks {
			block, _ := rawBlock.(map[string]any)
			if block["type"] != "tool_result" {
				continue
			}
			id, _ := stringField(block, "tool_use_id")
			if failed, _ := block["is_error"].(bool); failed {
				msg, _ := stringField(block, "content")
				summary = strings.TrimSpace("tool failed " + id + " " + msg)
			} else {
				summary = strings.TrimSpace("tool completed " + id)
			}
		}
	}
	if kind == "error" {
		failure, _ := mapField(event, "error")
		msg, _ := stringField(failure, "message")
		if msg == "" {
			msg, _ = stringField(event, "message")
		}
		summary = strings.TrimSpace("error " + msg)
	}

	return outputSummary(summary)
}

func outputSummary(s string) string {
	return strings.Join(strings.Fields(boundedText(s, 320)), " ")
}

func boundedText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	end := limit - 3
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "..."
}
