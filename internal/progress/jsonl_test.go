package progress

import (
	"bytes"
	"encoding/json"
	"github.com/iw2rmb/amata/internal/executor"
	"github.com/iw2rmb/amata/internal/spec"
	"strings"
	"sync"
	"testing"
)

func TestJSONLLifecycleCarriesIdentityAndFailure(t *testing.T) {
	var buf bytes.Buffer
	c := NewJSONLController(&buf)
	step := Step{Flow: "main", Index: 2, ID: "fix", Type: "codex", Status: StepStatusRunning, Value: "private result", Descriptor: &DescriptorData{PrimaryText: "model", DetailText: []string{"private prompt"}}}
	c.WriteProgress(Event{Kind: EventStepStarted, RunID: "r", Step: &step})
	step.Status = StepStatusFailed
	step.Error = &Failure{Code: "provider_crashed", Message: "too long" + strings.Repeat("X", 1000000), Details: map[string]any{"raw": strings.Repeat("x", maxDetailBytes), "provider_error": map[string]any{"code": "invalid_value"}}}
	c.WriteProgress(Event{Kind: EventStepFinished, RunID: "r", Step: &step})
	if buf.Len() > maxDetailBytes || strings.Contains(buf.String(), "private") {
		t.Fatal("unbounded lifecycle output or repeated step contents")
	}
	var start, finish jsonlRecord
	d := json.NewDecoder(&buf)
	if err := d.Decode(&start); err != nil {
		t.Fatal(err)
	}
	if err := d.Decode(&finish); err != nil {
		t.Fatal(err)
	}
	if start.Step.Descriptor.PrimaryText != "model" || finish.Step.Status != StepStatusFailed || finish.Step.Error.Details["provider_error"].(map[string]any)["code"] != "invalid_value" {
		t.Fatalf("transition: %#v %#v", start, finish)
	}
}

func TestJSONLOutputFramesAndFlush(t *testing.T) {
	var buf bytes.Buffer
	ctx := executor.StepContext{RunID: "run", FlowName: "main", StepIndex: 2, ExecutionLabel: "seq-000007-a02", Step: spec.Step{Type: "codex"}}
	flush := BindStepOutput(NewJSONLController(&buf), &ctx)
	_, _ = ctx.Stdout.Write([]byte(`{"type":"item.completed","item":{"type":"command_execution",`))
	if buf.Len() != 0 {
		t.Fatal("emitted partial record")
	}
	_, _ = ctx.Stdout.Write([]byte("\"command\":\"dotnet test\",\"exit_code\":1}}\n"))
	if buf.Len() == 0 {
		t.Fatal("record buffered until attempt finish")
	}
	long := strings.Repeat("\x01界", maxDetailBytes)
	_, _ = ctx.Stdout.Write([]byte(long + "\n"))
	_, _ = ctx.Stderr.Write([]byte("Matching deny rule: run_shell_command"))
	flush()
	d := json.NewDecoder(&buf)
	var first jsonlRecord
	if err := d.Decode(&first); err != nil {
		t.Fatal(err)
	}
	if first.Kind != "step_output" || first.Step.Index != 2 || first.ExecutionLabel != ctx.ExecutionLabel || first.Detail.(map[string]any)["type"] != "item.completed" || !strings.Contains(first.Summary, "dotnet test (exit 1)") {
		t.Fatalf("first: %#v", first)
	}
	var rebuilt strings.Builder
	for i := 1; ; i++ {
		var rec jsonlRecord
		if err := d.Decode(&rec); err != nil {
			t.Fatal(err)
		}
		if rec.Part != i || (rec.Parts != 0 && rec.Parts != rec.Part) {
			t.Fatalf("bad fragment %d/%d", rec.Part, rec.Parts)
		}
		b, _ := json.Marshal(rec)
		frame, _ := json.Marshal(string(b))
		if len(frame) > 256*1024 {
			t.Fatalf("frame exceeded limit: %d", len(frame))
		}
		rebuilt.WriteString(rec.Detail.(string))
		if i == rec.Parts {
			break
		}
	}
	if rebuilt.String() != long {
		t.Fatal("fragment contents changed")
	}
	var last jsonlRecord
	if err := d.Decode(&last); err != nil {
		t.Fatal(err)
	}
	if last.Stream != "stderr" || last.Summary != "Matching deny rule: run_shell_command" {
		t.Fatalf("last: %#v", last)
	}
}

func TestNessyOutputSummaries(t *testing.T) {
	for _, tt := range []struct{ line, want string }{
		{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"run_shell_command","input":{"command":"docker compose up -d"}}]}}`, "docker compose up -d"},
		{`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-42","is_error":true,"content":"Nessy requires permission. Matching deny rule: run_shell_command."}]}}`, "tool failed tool-42 Nessy requires permission. Matching deny rule: run_shell_command."},
		{`{"type":"assistant","message":{"content":[{"type":"text","text":"build passed"}]}}`, "build passed"},
	} {
		if got := agentEventSummary("nessy", []byte(tt.line)); !strings.Contains(got, tt.want) {
			t.Errorf("summary = %q, want %q", got, tt.want)
		}
	}
}

func TestJSONLConcurrentDiagnosticsCloseBeforeFinish(t *testing.T) {
	var buf bytes.Buffer
	ctx := executor.StepContext{}
	closeOutput := BindStepOutput(NewJSONLController(&buf), &ctx)
	var wg sync.WaitGroup
	for _, line := range []string{"provider diagnostic", "process stderr"} {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = ctx.Stderr.Write([]byte(line + "\n")) }()
	}
	wg.Wait()
	_, _ = ctx.Stderr.Write([]byte("partial"))
	closeOutput()
	_, _ = ctx.Stderr.Write([]byte("after canceled attempt"))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[2], "partial") {
		t.Fatalf("lines = %v", lines)
	}
}

func TestLargeCodexCommandStreamsBeforeNewlineAndRetainsExit(t *testing.T) {
	var buf bytes.Buffer
	ctx := executor.StepContext{Step: spec.Step{Type: "codex"}}
	flush := BindStepOutput(NewJSONLController(&buf), &ctx)
	_, _ = ctx.Stdout.Write([]byte(`{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"`))
	block := strings.Repeat(`abc\"DEF`, maxDetailBytes)
	_, _ = ctx.Stdout.Write([]byte(block))
	if buf.Len() == 0 || len(ctx.Stdout.(*outputWriter).pending) > maxDetailBytes {
		t.Fatal("oversized line buffered until newline")
	}
	_, _ = ctx.Stdout.Write([]byte(`","exit_code":1,"command":"dotnet test"}}`))
	flush()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var last jsonlRecord
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if last.Part != last.Parts || last.Parts != len(lines) || !strings.Contains(last.Summary, "dotnet test (exit 1)") {
		t.Fatalf("invalid last part: %d/%d summary %q", last.Part, last.Parts, last.Summary)
	}
}

func TestOutputSummaryKeepsLongCommandExitAndPlainAgentText(t *testing.T) {
	var buf bytes.Buffer
	ctx := executor.StepContext{Step: spec.Step{Type: "codex"}}
	flush := BindStepOutput(NewJSONLController(&buf), &ctx)
	_, _ = ctx.Stdout.Write([]byte("provider message\n"))
	data, err := json.Marshal(map[string]any{"type": "item.completed", "item": map[string]any{"type": "command_execution", "command": "dotnet test " + strings.Repeat("x", maxDetailBytes*2), "exit_code": 1}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ctx.Stdout.Write(data)
	flush()
	d := json.NewDecoder(&buf)
	var first, last jsonlRecord
	if err := d.Decode(&first); err != nil || first.Summary != "provider message" {
		t.Fatalf("first: %q, err=%v", first.Summary, err)
	}
	for d.More() {
		last = jsonlRecord{}
		if err := d.Decode(&last); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(last.Summary, "dotnet test") || !strings.HasSuffix(last.Summary, "(exit 1)") {
		t.Fatalf("summary = %q", last.Summary)
	}
}
