package api

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseCodexFixture(t *testing.T) {
	f, err := os.Open("testdata/codex_stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var events []ChatEvent
	var sessionID string
	var turnDone bool
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p, err := parseCodexLine(sc.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		if p.sessionID != "" {
			sessionID = p.sessionID
		}
		turnDone = turnDone || p.turnDone
		events = append(events, p.events...)
	}

	if sessionID != "0199af7e-1111-7333-b2a1-example000001" || !turnDone {
		t.Fatalf("sessionID = %q, turnDone = %v", sessionID, turnDone)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	// tool_use (command start), tool_result, tool_use (mcp start), tool_result,
	// thinking, text, tool_result (failed mcp), result
	want := "tool_use,tool_result,tool_use,tool_result,thinking,text,tool_result,result"
	if got := strings.Join(kinds, ","); got != want {
		t.Fatalf("kinds = %s, want %s", got, want)
	}
	if events[0].ToolName != "shell" || events[0].Text != "" {
		t.Fatalf("command start = %+v", events[0])
	}
	if events[1].ToolID != "item_0" || events[1].Text != "22/tcp open ssh" || events[1].IsError {
		t.Fatalf("command result = %+v", events[1])
	}
	if events[2].ToolName != "artex__graph_overview" || string(events[2].Input) != `{"depth":2}` {
		t.Fatalf("mcp tool_use = %+v", events[2])
	}
	if events[3].ToolID != "item_1" || events[3].Text != "3 nodes indexed" {
		t.Fatalf("mcp tool_result = %+v", events[3])
	}
	if events[4].Kind != ChatKindThinking || events[4].Text != "Weighing scan coverage next." {
		t.Fatalf("thinking = %+v", events[4])
	}
	if events[5].Kind != ChatKindText || events[5].Text != "Scan finished; graph has 3 nodes." {
		t.Fatalf("text = %+v", events[5])
	}
	if events[6].Kind != ChatKindToolResult || !events[6].IsError || events[6].Text != "server unreachable" {
		t.Fatalf("failed mcp result = %+v", events[6])
	}
	u := events[7].Usage
	if u == nil || u.InputTokens != 16743 || u.OutputTokens != 42 || u.CacheReadTokens != 13312 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestParseCodexLineErrors(t *testing.T) {
	if _, err := parseCodexLine([]byte("ERROR noisy log line")); err == nil {
		t.Fatal("expected error for non-JSON line")
	}
	out, err := parseCodexLine([]byte(`{"type":"turn.started"}`))
	if err != nil || len(out.events) != 0 || out.turnDone {
		t.Fatalf("turn.started: %+v %v", out, err)
	}
	out, err = parseCodexLine([]byte(`{"type":"turn.failed","message":"quota exceeded"}`))
	if err != nil || !out.turnDone || !out.events[0].IsError || out.events[0].Text != "quota exceeded" {
		t.Fatalf("turn.failed: %+v %v", out, err)
	}
}

func TestParseCodexToolResultObject(t *testing.T) {
	raw := json.RawMessage(`[{"type":"text","text":"part1"},{"type":"text","text":"part2"}]`)
	if got := codexToolResultText(raw); got != "part1part2" {
		t.Fatalf("got %q", got)
	}
	if got := codexToolResultText(json.RawMessage(`"simple"`)); got != "simple" {
		t.Fatalf("got %q", got)
	}
	if got := codexToolResultText(nil); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestCodexBuildArgs(t *testing.T) {
	base := codexBuildArgs("/data", "gpt-5.2-codex", "", []string{"-c", "mcp_servers.artex.url=\"http://x\""}, "")
	want := "exec|--json|--skip-git-repo-check|-C|/data|-c|approval_policy=never|-m|gpt-5.2-codex|-c|mcp_servers.artex.url=\"http://x\"|-"
	if got := strings.Join(base, "|"); got != want {
		t.Fatalf("args = %s", got)
	}
	resume := codexBuildArgs("/data", "", "sess-1", nil, "high")
	if !containsArg(resume, "resume") || !containsArg(resume, "sess-1") {
		t.Fatalf("resume args = %v", resume)
	}
	if !containsArg(resume, "model_reasoning_effort=\"high\"") {
		t.Fatalf("effort args = %v", resume)
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestCodexSystemPrefix(t *testing.T) {
	s := LLMSettings{GlobalSystemPrompt: "be safe", SubagentStrategy: "parallel", MaxParallelSubagents: 4}
	p := codexSystemPrefix(s, "extra prompt")
	if !strings.Contains(p, "be safe") || !strings.Contains(p, "extra prompt") ||
		!strings.Contains(p, "Limit concurrent subagents to 4.") {
		t.Fatalf("prefix = %q", p)
	}
	if got := codexSystemPrefix(LLMSettings{}, ""); got != "" {
		t.Fatalf("empty prefix = %q", got)
	}
}

func TestRunnerCodexTurn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI binaries rely on shebang scripts; not executable on windows")
	}
	fixturePath, err := filepath.Abs("testdata/codex_stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sh := dir + "/codex"
	script := `while [ $# -gt 0 ]; do
  if [ "$1" = resume ]; then
    echo "$2" > ` + dir + `/resume
  fi
  shift
done
cat > ` + dir + `/prompt
cat ` + fixturePath + `
sleep 2
`
	if err := os.WriteFile(sh, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}

	// MCP config pointing at a fake endpoint (nothing dials it: codex stub ignores args).
	mcpPath, err := WriteMCPConfig(dir, "127.0.0.1:9401", "tok")
	if err != nil {
		t.Fatal(err)
	}

	store := newTestChatStore(t)
	r := NewRunner("", mcpPath, dir, 2)
	r.SetCodexBin(sh)
	r.SetSettings(func() LLMSettings { return LLMSettings{Backend: "codex", Thinking: "off"} })
	r.Bind(store, NewHub())
	conv, _ := store.Create(CreateConversationRequest{})

	if err := r.Start(context.Background(), conv.ID, "gpt-5.1-codex", "", "be terse"); err != nil {
		t.Fatal(err)
	}
	if !r.Running(conv.ID) {
		t.Fatal("expected codex conversation registered")
	}
	if err := r.Send(conv.ID, "scan localhost"); err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		c, _ := store.Get(conv.ID)
		return c.SessionID == "0199af7e-1111-7333-b2a1-example000001"
	})
	waitFor(t, func() bool {
		evs, _ := store.Events(conv.ID, 0)
		hasText, hasResult := false, false
		for _, e := range evs {
			if e.Kind == ChatKindText && e.Text == "Scan finished; graph has 3 nodes." {
				hasText = true
			}
			if e.Kind == ChatKindResult {
				hasResult = true
			}
		}
		return hasText && hasResult
	})
	prompt, err := os.ReadFile(dir + "/prompt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "scan localhost") || !strings.Contains(string(prompt), "be terse") {
		t.Fatalf("prompt = %q", prompt)
	}
	if _, err := os.Stat(dir + "/resume"); !os.IsNotExist(err) {
		t.Errorf("unexpected resume on first turn: %v", err)
	}

	// Second message starts a resume run with the stored session id.
	if err := r.Send(conv.ID, "again"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		data, err := os.ReadFile(dir + "/resume")
		return err == nil && strings.TrimSpace(string(data)) == "0199af7e-1111-7333-b2a1-example000001"
	})

	if err := r.Stop(conv.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !r.Running(conv.ID) })
}

func TestValidateBackendModels(t *testing.T) {
	valid := LLMSettings{Backend: "codex", MasterModel: "gpt-5.1-codex", SubagentModel: "gpt-5.1-codex-mini", SubagentStrategy: "parallel", MaxParallelSubagents: 2, MaxTurns: 10, MaxConversations: 2, Thinking: "default"}
	if err := validateLLMSettings(&valid); err != nil {
		t.Fatalf("codex settings rejected: %v", err)
	}
	mixed := valid
	mixed.SubagentModel = "opus"
	if err := validateLLMSettings(&mixed); err == nil {
		t.Fatal("claude model accepted for codex backend")
	}
	back := LLMSettings{Backend: "claude", MasterModel: "opus", SubagentModel: "sonnet", SubagentStrategy: "parallel", MaxParallelSubagents: 2, MaxTurns: 10, MaxConversations: 2, Thinking: "default"}
	if err := validateLLMSettings(&back); err != nil {
		t.Fatalf("claude settings rejected: %v", err)
	}
	claudeMixed := back
	claudeMixed.SubagentModel = "gpt-5.1-codex"
	if err := validateLLMSettings(&claudeMixed); err == nil {
		t.Fatal("codex model accepted for claude backend")
	}
	bad := LLMSettings{Backend: "opencode"}
	if err := validateLLMSettings(&bad); err == nil {
		t.Fatal("unknown backend accepted")
	}
}
