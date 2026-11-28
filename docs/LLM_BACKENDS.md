# LLM backends

ARTEX-CC conversations are driven by an external coding-agent CLI. Two
backends are supported; you pick one in **LLM settings** (web UI, `PUT
/api/llm/settings` with `backend`).

## Claude Code (default)

- Binary: `claude` (override with `--claude-bin` / `ARTEX_CLAUDE_BIN`).
- Auth: your existing Claude subscription via the Claude Code CLI login.
- Each conversation spawns `claude -p --output-format stream-json
  --input-format stream-json ...` with a per-conversation MCP config that
  carries a `chat/<conversation-id>` identity token.

## OpenAI Codex

Runs the same engagement on OpenAI models billed to a **ChatGPT
subscription** (Plus/Pro/Business) through the OpenAI Codex CLI.

1. Install and log in once, interactively, before starting ARTEX-CC:

   ```
   npm install -g @openai/codex
   codex login          # opens the ChatGPT browser flow
   codex login status   # must report "Logged in using ChatGPT"
   ```

2. Binary: `codex` (override with `--codex-bin` / `ARTEX_CODEX_BIN`).
3. Runtime model — unlike the interactive REPL, `codex exec` is one-shot:
   - Every user turn runs a new
     `codex exec --json --skip-git-repo-check -C <data dir>
     -c approval_policy=never [-m MODEL] [resume <SESSION_ID>] -`
     with the message on stdin. Sessions chain through the stored
     thread id, the codex equivalent of `claude --resume`.
   - The artex MCP server is injected per conversation via `-c
     mcp_servers.artex.url=...` and
     `mcp_servers.artex.bearer_token_env_var=ARTEX_MCP_BEARER_TOKEN`;
     the env var holds a freshly minted per-conversation identity token
     (the same `chat/<conversation-id>` claims the claude path issues).
   - Reasoning effort follows the **Thinking** setting (`low/medium/high`
     mapped to `-c model_reasoning_effort=...`).
   - Note: multi-tenant proxies or CI boxes need the login step above;
     auth is stored in `~/.codex` and reused automatically.

## Model catalogue

`GET /api/llm/status` reports both backends (availability, path, version)
and the grouped model list. Codex models (`Codex/OpenAI` group:
`gpt-5.2-codex`, `gpt-5.1-codex-max`, `gpt-5.1-codex`,
`gpt-5.1-codex-mini`) are only valid while `backend` is `codex`; the
catalogue lives in `api/llm_settings.go` and is easy to edit as OpenAI
ships new models.

> Maintained fork: https://github.com/neuraltan/ARTEX-CC-OpenAI-Claude
