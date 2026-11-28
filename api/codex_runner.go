package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/SREsAreHumanToo/ARTEX-CC/identity"
)

// codexBinFallback is used when no explicit codex binary was configured.
const codexBinFallback = "codex"

// codexTokenEnv carries the per-conversation identity bearer token issued for
// the artex MCP server (referenced via bearer_token_env_var in -c overrides).
const codexTokenEnv = "ARTEX_MCP_BEARER_TOKEN"

// codexConv drives an OpenAI Codex CLI conversation. Unlike the Claude Code
// runner, `codex exec` is one-shot: every user turn spawns a new process that
// resumes the previous session by id. While a turn runs, further messages
// queue and are replayed as additional `codex exec resume` invocations.
type codexConv struct {
	id       string
	model    string
	prefix   string // standing instructions prepended to every turn
	ctx      context.Context
	cancel   context.CancelFunc
	signal   chan struct{}
	done     chan struct{}
	pending  []string // guarded by Runner.mu
	stopping bool
}

// codexSystemPrefix folds the global system prompt, the conversation's own
// prompt, and the subagent strategy advice into a preamble, since codex exec
// has no --system-prompt/--append-system-prompt flags.
func codexSystemPrefix(settings LLMSettings, systemPrompt string) string {
	var lines []string
	if settings.GlobalSystemPrompt != "" {
		lines = append(lines, settings.GlobalSystemPrompt)
	}
	if systemPrompt != "" {
		lines = append(lines, systemPrompt)
	}
	switch settings.SubagentStrategy {
	case "parallel":
		lines = append(lines, "Dispatch independent subagent tasks in parallel when possible.")
		if settings.MaxParallelSubagents > 0 {
			lines = append(lines, fmt.Sprintf("Limit concurrent subagents to %d.", settings.MaxParallelSubagents))
		}
	case "sequential":
		lines = append(lines, "Run subagent tasks sequentially, one at a time.")
	case "per_agent":
		lines = append(lines, "Use each agent preset's configured model for subagents.")
	}
	out := ""
	for _, l := range lines {
		out += l + "\n\n"
	}
	return out
}

// startCodex registers a lazy codex conversation. The first Send triggers the
// actual `codex exec` process.
func (r *Runner) startCodex(ctx context.Context, id, model, systemPrompt string) {
	var settings LLMSettings
	if r.settings != nil {
		settings = r.settings()
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cc := &codexConv{
		id:      id,
		model:   model,
		prefix:  codexSystemPrefix(settings, systemPrompt),
		ctx:     runCtx,
		cancel:  cancel,
		signal:  make(chan struct{}, 1),
		done:    make(chan struct{}),
		pending: make([]string, 0, 1),
	}
	r.codexConvs[id] = cc
	go r.codexLoop(cc)
	r.publishStatus(id, "started")
}

// codexEnqueue records a message for the conversation, waking its loop. It
// returns false when no codex conversation is registered for the id.
func (r *Runner) codexEnqueue(id, message string) bool {
	r.mu.Lock()
	cc := r.codexConvs[id]
	if cc == nil {
		r.mu.Unlock()
		return false
	}
	cc.pending = append(cc.pending, message)
	r.mu.Unlock()
	select {
	case cc.signal <- struct{}{}:
	default:
	}
	return true
}

// codexLoop serialises one-shot codex executions until the conversation goes
// idle and is unregistered again.
func (r *Runner) codexLoop(cc *codexConv) {
	defer func() {
		cc.cancel()
		r.mu.Lock()
		if r.codexConvs[cc.id] == cc {
			delete(r.codexConvs, cc.id)
		}
		r.mu.Unlock()
		r.setStatus(cc.id, ChatStatusIdle)
		r.publishStatus(cc.id, "stopped")
		close(cc.done)
	}()
	for {
		select {
		case <-cc.ctx.Done():
			return
		case <-cc.signal:
		}
		for {
			r.mu.Lock()
			pending := cc.pending
			cc.pending = nil
			r.mu.Unlock()
			if len(pending) == 0 {
				break
			}
			for _, msg := range pending {
				if cc.ctx.Err() != nil {
					return
				}
				r.runCodexTurn(cc, msg)
			}
		}
		// Idle: unregister atomically with the emptiness check so a racing
		// Send either reaches this loop or triggers a fresh Start.
		r.mu.Lock()
		if len(cc.pending) == 0 {
			delete(r.codexConvs, cc.id)
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
}

func (r *Runner) codexBinPath() string {
	if r.codexBin != "" {
		return r.codexBin
	}
	return codexBinFallback
}

// mcpEndpoint returns the artex MCP server URL from the runner's MCP config.
func (r *Runner) mcpEndpoint() (string, error) {
	data, err := os.ReadFile(r.mcpConfig)
	if err != nil {
		return "", err
	}
	var cfg mcpConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", fmt.Errorf("parse %s: %w", r.mcpConfig, err)
	}
	srv, ok := cfg.MCPServers[builtinMCPName]
	if !ok || srv.URL == "" {
		return "", fmt.Errorf("%s has no %s server URL", r.mcpConfig, builtinMCPName)
	}
	return srv.URL, nil
}

// codexArtexOverrides renders the per-conversation identity for the artex MCP
// server as `codex -c` config overrides, the codex equivalent of the claude
// mcp-config file: the conversation holds its own chat/<id> claims even after
// a server restart because the token is minted again on every turn.
func (r *Runner) codexArtexOverrides(conversationID string) ([]string, string, error) {
	url, err := r.mcpEndpoint()
	if err != nil {
		return nil, "", err
	}
	token := ""
	if r.signer != nil {
		token, err = r.signer.Issue("chat/"+conversationID, identity.DefaultTTL)
		if err != nil {
			return nil, "", err
		}
	}
	args := []string{"-c", "mcp_servers.artex.url=" + strconv.Quote(url)}
	if token != "" {
		args = append(args, "-c", "mcp_servers.artex.bearer_token_env_var="+codexTokenEnv)
	}
	return args, token, nil
}

// codexBuildArgs assembles one `codex exec` invocation. sessionID empty means
// a fresh thread; otherwise the turn resumes the previous session. The prompt
// travels on stdin ("-").
func codexBuildArgs(dataDir, model, sessionID string, overrides []string, thinking string) []string {
	args := []string{
		"exec",
		"--json",
		"--skip-git-repo-check",
		"-C", dataDir,
		"-c", "approval_policy=never",
	}
	if model != "" {
		args = append(args, "-m", model)
	}
	args = append(args, overrides...)
	switch thinking {
	case "low", "medium", "high", "xhigh":
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(thinking))
	case "max":
		args = append(args, "-c", `model_reasoning_effort="high"`)
	}
	if sessionID != "" {
		args = append(args, "resume", sessionID)
	}
	args = append(args, "-")
	return args
}

// runCodexTurn performs a single `codex exec` invocation for one user message.
func (r *Runner) runCodexTurn(cc *codexConv, message string) {
	id := cc.id
	r.setStatus(id, ChatStatusRunning)

	var settings LLMSettings
	if r.settings != nil {
		settings = r.settings()
	}
	overrides, token, err := r.codexArtexOverrides(id)
	if err != nil {
		slog.Error("building codex mcp overrides", "conversation", id, "err", err)
		r.emit(id, ChatEvent{Kind: ChatKindError, Text: err.Error(), IsError: true})
		return
	}
	conv, err := r.store.Get(id)
	if err != nil {
		r.emit(id, ChatEvent{Kind: ChatKindError, Text: err.Error(), IsError: true})
		return
	}

	args := codexBuildArgs(r.dataDir, cc.model, conv.SessionID, overrides, settings.Thinking)
	runCtx, cancel := context.WithCancel(cc.ctx)
	cmd := exec.CommandContext(runCtx, r.codexBinPath(), args...)
	cmd.Dir = r.dataDir
	env := os.Environ()
	if token != "" {
		env = append(env, codexTokenEnv+"="+token)
	}
	cmd.Env = env
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = stopGracePeriod
	stderrBuf := &limitedBuffer{}
	cmd.Stderr = stderrBuf
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		r.emit(id, ChatEvent{Kind: ChatKindError, Text: err.Error(), IsError: true})
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		r.emit(id, ChatEvent{Kind: ChatKindError, Text: err.Error(), IsError: true})
		return
	}
	if err := cmd.Start(); err != nil {
		cancel()
		r.emit(id, ChatEvent{Kind: ChatKindError, Text: fmt.Sprintf("start codex: %v", err), IsError: true})
		return
	}
	if _, err := io.WriteString(stdin, cc.prefix+message+"\n"); err != nil {
		slog.Warn("writing codex prompt", "conversation", id, "err", err)
	}
	stdin.Close()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(nil, 16<<20)
	sessionID := conv.SessionID
	for sc.Scan() {
		parsed, err := parseCodexLine(sc.Bytes())
		if err != nil {
			slog.Debug("skipping unparseable codex line", "conversation", id, "err", err)
			continue
		}
		if parsed.sessionID != "" && parsed.sessionID != sessionID {
			sessionID = parsed.sessionID
			sid := sessionID
			if _, err := r.store.Update(id, func(c *Conversation) { c.SessionID = sid }); err != nil {
				slog.Error("storing session id", "conversation", id, "err", err)
			}
		}
		for _, ev := range parsed.events {
			r.emit(id, ev)
		}
		if parsed.turnDone {
			r.setStatus(id, ChatStatusIdle)
		}
	}
	if err := sc.Err(); err != nil {
		slog.Error("reading codex output", "conversation", id, "err", err)
	}
	waitErr := cmd.Wait()
	cancel()
	if waitErr != nil && cc.ctx.Err() == nil {
		msg := stderrBuf.String()
		if msg == "" {
			msg = waitErr.Error()
		}
		r.emit(id, ChatEvent{Kind: ChatKindError, Text: msg, IsError: true})
	}
	r.setStatus(id, ChatStatusIdle)
}

// stopCodex interrupts the conversation's loop and any running codex process.
func (r *Runner) stopCodex(id string) error {
	r.mu.Lock()
	cc := r.codexConvs[id]
	if cc != nil {
		cc.stopping = true
	}
	r.mu.Unlock()
	if cc == nil {
		return nil
	}
	cc.cancel()
	select {
	case <-cc.done:
	case <-time.After(stopGracePeriod):
		return fmt.Errorf("codex conversation %s did not stop", id)
	}
	return nil
}
