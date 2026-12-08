package nessy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"

	"github.com/iw2rmb/amata/internal/executor"
	"github.com/iw2rmb/amata/internal/executor/agent"
)

type runnerFunc func(ctx context.Context, args []string, dir string, env []string, stdin []byte, stdout, stderr io.Writer) error

type provider struct {
	run runnerFunc
}

func New() executor.Executor {
	return agent.New(provider{run: execRun})
}

func (provider) Name() string {
	return "nessy"
}

func (p provider) Execute(ctx context.Context, request agent.Request) (agent.Response, *agent.Error) {
	if request.Reasoning != "" {
		return agent.Response{}, &agent.Error{
			Code:    "unsupported_option",
			Message: "nessy does not support reasoning; remove reasoning from this step",
		}
	}

	prompt := request.Prompt
	structuredOutputMode := ""
	if request.Structured != nil {
		prompt = agent.StructuredPrompt(prompt, request.Structured.JSON)
		structuredOutputMode = "prompt_fallback"
	}

	sessionID := request.ContinuationSessionID
	args := []string{"--auth-type", "openai", "--chat-recording", "true", "--approval-mode", "auto-edit"}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	} else {
		var id [16]byte
		_, _ = rand.Read(id[:])
		id[6] = (id[6] & 0x0f) | 0x40
		id[8] = (id[8] & 0x3f) | 0x80
		sessionID = fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
		args = append(args, "--session-id", sessionID)
	}
	args = append(args, "--allowed-tools", "run_shell_command", "--output-format", "stream-json")
	if request.Model != "" {
		args = append(args, "--model", request.Model)
	}

	var terminal terminalLine
	stdoutWriter := io.Writer(&terminal)
	if request.StdoutWriter != nil {
		stdoutWriter = io.MultiWriter(&terminal, request.StdoutWriter)
	}

	// Nessy ignores positional text after "--". Stdin also keeps leading
	// dashes and multiline prompts out of its option parser.
	runErr := p.run(ctx, args, request.CWD, agent.CommandEnv(request.Env), []byte(prompt), stdoutWriter, request.StderrWriter)

	response := agent.Response{
		Prompt:     prompt,
		Transcript: terminal.bytes(),
		Metadata: map[string]any{
			"command":                 executor.CommandWithBinary("nessy", args),
			"continuation_session_id": sessionID,
		},
	}
	if structuredOutputMode != "" {
		response.Metadata["structuredOutputMode"] = structuredOutputMode
	}

	final, err := finalResponse(response.Transcript)
	if runErr != nil {
		message := fmt.Sprintf("nessy failed: %v", runErr)
		if err != nil && len(response.Transcript) > 0 {
			message += ": " + err.Error()
		}
		return response, &agent.Error{Code: "agent_failed", Message: message}
	}
	if err != nil {
		return response, &agent.Error{Code: "invalid_provider_output", Message: err.Error()}
	}
	response.Transcript = []byte(final)
	if request.Structured != nil {
		value, err := agent.ParseStructuredOutput(response.Transcript)
		if err != nil {
			return response, &agent.Error{
				Code:    "invalid_provider_output",
				Message: fmt.Sprintf("nessy output is invalid: %v", err),
			}
		}
		response.Value = value
		response.HasValue = true
	}

	return response, nil
}

// Keep the last nonempty record across arbitrary writes and trailing blank lines.
// The stdout artifact already retains the entire native event stream.
type terminalLine struct {
	pending []byte
	last    []byte
}

func (t *terminalLine) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			t.pending = append(t.pending, p...)
			break
		}
		t.pending = append(t.pending, p[:end+1]...)
		if len(bytes.TrimSpace(t.pending)) > 0 {
			t.last = t.pending
			t.pending = nil
		} else {
			t.pending = t.pending[:0]
		}
		p = p[end+1:]
	}
	return n, nil
}

func (t *terminalLine) bytes() []byte {
	if len(bytes.TrimSpace(t.pending)) > 0 {
		return t.pending
	}
	return t.last
}

// Nessy emits tool events and assistant messages before the terminal result.
func finalResponse(stream []byte) (string, error) {
	stream = bytes.TrimSpace(stream)
	line := stream[bytes.LastIndexByte(stream, '\n')+1:]
	var event struct {
		Type    string
		Subtype string
		Result  *string
		Error   struct{ Message string }
	}
	if err := json.Unmarshal(line, &event); err != nil {
		return "", fmt.Errorf("decode Nessy terminal result: %w", err)
	}
	if event.Type != "result" {
		return "", fmt.Errorf("Nessy stream ended without a result")
	}
	if event.Subtype != "success" || event.Result == nil {
		return "", fmt.Errorf("Nessy result %s: %s", event.Subtype, event.Error.Message)
	}
	return *event.Result, nil
}

func execRun(ctx context.Context, args []string, dir string, env []string, stdin []byte, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, "nessy", args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}
