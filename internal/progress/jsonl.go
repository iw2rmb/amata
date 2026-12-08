package progress

import (
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/iw2rmb/amata/internal/jsonutil"
)

type jsonlController struct {
	mu  sync.Mutex
	enc *json.Encoder
}

type jsonlStep struct {
	ExitCode   *int            `json:"exit_code,omitempty"`
	Flow       string          `json:"flow"`
	Index      int             `json:"index"`
	ID         string          `json:"id,omitempty"`
	Type       string          `json:"type,omitempty"`
	Status     StepStatus      `json:"status,omitempty"`
	Descriptor *DescriptorData `json:"descriptor,omitempty"`
	Error      *Failure        `json:"error,omitempty"`
}

type jsonlRecord struct {
	Kind           EventKind  `json:"kind"`
	At             time.Time  `json:"at"`
	RunID          string     `json:"run_id"`
	Status         RunStatus  `json:"status,omitempty"`
	Step           *jsonlStep `json:"step,omitempty"`
	Failure        *Failure   `json:"failure,omitempty"`
	ExecutionLabel string     `json:"execution_label,omitempty"`
	Stream         string     `json:"stream,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	Detail         any        `json:"detail,omitempty"`
	Part           int        `json:"part,omitempty"`
	Parts          int        `json:"parts,omitempty"`
}

func NewJSONLController(writer io.Writer) Sink {
	if writer == nil {
		return nil
	}
	enc := json.NewEncoder(writer)
	enc.SetEscapeHTML(false)
	return &jsonlController{enc: enc}
}

func (c *jsonlController) WriteProgress(event Event) {
	record := jsonlRecord{Kind: event.Kind, At: event.At, RunID: event.RunID, Status: event.Status, Failure: compactFailure(event.Failure)}
	if step := event.Step; step != nil {
		record.Step = &jsonlStep{Flow: step.Flow, Index: step.Index, ID: step.ID, Type: step.Type, Status: step.Status, Error: compactFailure(step.Error)}
		if event.Kind == EventStepFinished && step.Type == "shell" {
			if code, ok := jsonutil.IntField(step.Value, "exitCode"); ok {
				record.Step.ExitCode = &code
			}
		}
		if event.Kind == EventStepStarted && step.Descriptor != nil {
			record.Step.Descriptor = &DescriptorData{PrimaryText: boundedText(step.Descriptor.PrimaryText, 2048)}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.enc.Encode(record)
}

// Failure details may embed an entire provider response. Preserve the full
// failure in the durable state and keep its diagnostic fields in the log.
func compactFailure(f *Failure) *Failure {
	if f == nil {
		return nil
	}
	compact := &Failure{Code: boundedText(f.Code, 256), Message: boundedText(f.Message, 2048), Details: f.Details}
	if raw, err := json.Marshal(f.Details); err != nil || len(raw) > maxDetailBytes {
		compact.Details = nil
		if original, ok := f.Details["provider_error"].(map[string]any); ok {
			fields := map[string]any{}
			for _, key := range []string{"code", "type", "message", "param", "session_id"} {
				if text, ok := original[key].(string); ok {
					fields[key] = boundedText(text, 1024)
				}
			}
			compact.Details = map[string]any{"provider_error": fields}
		}
	}
	return compact
}
