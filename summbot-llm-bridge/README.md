# summbot-llm-bridge

Isolated OpenAI-compatible bridge for SummBot text generation.

```text
SummBot → POST :8766/v1/chat/completions → disposable Paseo/Devin agent → response
```

- Listens on `:8766` by default.
- Uses `workspace/agent-instructions.md` for the isolated agent instructions
  (deployed to the runtime workspace as `AGENTS.md`).
- Persists the Paseo workspace id in `run/workspace.id`.
- Allows only `ALLOWED_CIDR` callers (SummBot Docker and WSL NAT ranges by default).
- Has no Telegram credentials or message-forwarding logic.
- Uses `--prompt-file`, so multiline OpenAI `system`/`user` messages are preserved.

The production runtime directory on this machine is
`C:\OSPanel\domains\Golang\llm-bridge-summbot`. Its `run/`, logs, binary and
`workspace.id` are runtime state and are intentionally not part of this source
package.

Build into the runtime directory from the repository root:

```powershell
go build -buildvcs=false -o C:\OSPanel\domains\Golang\llm-bridge-summbot\summbot-llm-bridge.exe .\summbot-llm-bridge
powershell -NoProfile -ExecutionPolicy Bypass -File C:\OSPanel\domains\Golang\llm-bridge-summbot\restart-summbot-bridge.ps1
curl http://localhost:8766/healthz
```

Or use the deploy helper, which also syncs `workspace/agent-instructions.md`
(as `workspace/AGENTS.md`) and the launcher scripts from `runtime/` to the
runtime directory:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\summbot-llm-bridge\deploy.ps1
```

The deployed `register-summbot-autostart.ps1` registers a user logon task named
`summbot-llm-bridge`.

Runtime logs: `C:\OSPanel\domains\Golang\llm-bridge-summbot\bridge.log` and
`bridge.err`.
