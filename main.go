// llm-bridge exposes Devin CLI (`devin -p`) as an OpenAI-compatible
// /v1/chat/completions endpoint so that OpenAI clients (e.g. Quasar Bridge on a
// Yandex Station) can talk to Devin models.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

type config struct {
	listenAddr        string
	paseoBin          string
	provider          string // paseo provider/model, e.g. "devin/swe-2-flash-high"
	workspaceID       string // paseo workspace hosting the bridge session
	workspaceDir      string // used to create the workspace when workspaceID is empty
	agentFile         string // persists the voice session agent id across restarts
	devinBin          string // throwaway `devin -p` for the classifier fallback
	devinModel        string
	botToken          string
	botChatID         string
	contactsFile      string
	timeout           time.Duration
	voiceIdleTTL      time.Duration
	authToken         string
	proxyURL          string
	ttsPrefix         string
	classifierOn      bool
	classifierTimeout time.Duration
	opencodeBin       string
	opencodeModel     string
	opencodeVariant   string
	repeatPhrases     map[string]bool // normalized "повтори"-family triggers
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() config {
	timeout, err := time.ParseDuration(envOr("TURN_TIMEOUT", "90s"))
	if err != nil {
		timeout = 90 * time.Second
	}
	classifierTimeout, err := time.ParseDuration(envOr("CLASSIFIER_TIMEOUT", "6s"))
	if err != nil {
		classifierTimeout = 6 * time.Second
	}
	voiceIdleTTL, err := time.ParseDuration(envOr("VOICE_IDLE_TTL", "30m"))
	if err != nil {
		voiceIdleTTL = 30 * time.Minute
	}
	repeatList := defaultRepeatPhrases
	if v := os.Getenv("REPEAT_PHRASES"); v != "" {
		repeatList = strings.Split(v, ",")
	}
	repeatPhrases := map[string]bool{}
	for _, p := range repeatList {
		if n := normalizePhrase(p); n != "" {
			repeatPhrases[n] = true
		}
	}
	return config{
		listenAddr:        envOr("LISTEN_ADDR", ":8765"),
		paseoBin:          envOr("PASEO_BIN", "paseo"),
		provider:          envOr("PASEO_PROVIDER", "devin/swe-2-flash-high"),
		workspaceID:       envOr("PASEO_WORKSPACE", "wks_b080f9f7ce6d8e09"),
		workspaceDir:      envOr("VOICE_WORKSPACE_DIR", `C:\OSPanel\domains\Golang\voice-agent`),
		agentFile:         envOr("VOICE_AGENT_FILE", "run/voice-agent.id"),
		devinBin:          envOr("DEVIN_BIN", "devin"),
		devinModel:        envOr("DEVIN_MODEL", "swe-2-flash-high"),
		botToken:          envOr("BOT_TOKEN", ""),
		botChatID:         envOr("BOT_ID", ""),
		contactsFile:      envOr("TG_CONTACTS_FILE", "run/tg-contacts.json"),
		timeout:           timeout,
		voiceIdleTTL:      voiceIdleTTL,
		authToken:         os.Getenv("AUTH_TOKEN"),
		proxyURL:          os.Getenv("PROXY_URL"),
		ttsPrefix:         os.Getenv("TTS_PREFIX"),
		classifierOn:      envOr("CLASSIFIER_ENABLED", "true") != "false",
		classifierTimeout: classifierTimeout,
		opencodeBin:       envOr("OPENCODE_BIN", "opencode"),
		opencodeModel:     envOr("OPENCODE_MODEL", "opencode/flint-40b-free"),
		opencodeVariant:   envOr("OPENCODE_VARIANT", "low"),
		repeatPhrases:     repeatPhrases,
	}
}

// --- OpenAI wire types ---

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
}

type chatCompletion struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int         `json:"index"`
		Message      chatMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

func writeOpenAIError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": msg,
			"type":    "server_error",
		},
	})
}

// --- core ---

type bridge struct {
	cfg      config
	mu       sync.Mutex // voice turns are serialized: one prompt at a time
	tgHTTP   *http.Client
	tgPoll   *http.Client
	agentID  string // paseo voice session; guarded by mu
	contacts *contactStore

	replyMu  sync.Mutex
	lastSent map[string]sentEntry // client|chat -> last forwarded payload: repeats are refused
}

type sentEntry struct {
	text string
	at   time.Time
}

// paseoCmd spawns the paseo CLI stripped of agent-scope env vars: otherwise
// the daemon treats calls as agent-originated and delivers them as
// agent-messages instead of plain user prompts.
func (b *bridge) paseoCmd(ctx context.Context, args ...string) ([]byte, error) {
	// paseo is a .cmd shim over Paseo.exe: CommandContext kills only the
	// cmd.exe wrapper, the real CLI survives holding our stdout pipe and
	// Output() hangs past the deadline. Wait in a goroutine and give up on
	// ctx ourselves; taskkill /T takes down the whole tree when ctx fires.
	cmd := exec.Command(b.cfg.paseoBin, args...)
	env := os.Environ()
	keep := env[:0]
	for _, e := range env {
		if strings.HasPrefix(e, "PASEO_AGENT_ID=") || strings.HasPrefix(e, "PASEO_WORKSPACE_ID=") {
			continue
		}
		keep = append(keep, e)
	}
	cmd.Env = keep
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-ctx.Done():
		exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F").Run()
		return nil, ctx.Err()
	case err := <-done:
		if err != nil {
			return nil, fmt.Errorf("%w: %s", err, truncate(stderr.String(), 200))
		}
		return out.Bytes(), nil
	}
}

func (b *bridge) ensureWorkspace(ctx context.Context) (string, error) {
	if b.cfg.workspaceID != "" {
		return b.cfg.workspaceID, nil
	}
	out, err := b.paseoCmd(ctx, "workspace", "create", "--isolation", "local",
		"--path", b.cfg.workspaceDir, "--title", "voice-assistant", "--json")
	if err != nil {
		return "", fmt.Errorf("workspace create: %w", err)
	}
	var r struct {
		WorkspaceID string `json:"workspaceId"`
	}
	if json.Unmarshal(out, &r) != nil || r.WorkspaceID == "" {
		return "", fmt.Errorf("workspace create: bad output %s", truncate(string(out), 200))
	}
	b.cfg.workspaceID = r.WorkspaceID
	return r.WorkspaceID, nil
}

func (b *bridge) createVoiceAgent(ctx context.Context) (string, error) {
	ws, err := b.ensureWorkspace(ctx)
	if err != nil {
		return "", err
	}
	out, err := b.paseoCmd(ctx, "run", "--workspace", ws,
		"--provider", b.cfg.provider, "--mode", "ask",
		"--title", "Voice-assistant", "--label", "source=voice",
		"--no-wait", "--json", "Привет")
	if err != nil {
		return "", fmt.Errorf("paseo run: %w", err)
	}
	var r struct {
		AgentID string `json:"agentId"`
	}
	if json.Unmarshal(out, &r) != nil || r.AgentID == "" {
		return "", fmt.Errorf("paseo run: bad output %s", truncate(string(out), 200))
	}
	return r.AgentID, nil
}

func (b *bridge) loadAgentID() string {
	data, err := os.ReadFile(b.cfg.agentFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func (b *bridge) saveAgentID(id string) {
	b.agentID = id
	b.touchAgentFile()
}

// touchAgentFile rewrites the id file so its mtime is the last voice turn:
// the idle-reset check below survives bridge restarts for free.
func (b *bridge) touchAgentFile() {
	if err := os.WriteFile(b.cfg.agentFile, []byte(b.agentID+"\n"), 0o644); err != nil {
		log.Printf("agent id write: %v", err)
	}
}

func (b *bridge) voiceStale() bool {
	st, err := os.Stat(b.cfg.agentFile)
	return err != nil || time.Since(st.ModTime()) > b.cfg.voiceIdleTTL
}

func parsePaseoSendOutput(out []byte, agentID string) (status, message string) {
	var r struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if json.Unmarshal(out, &r) == nil {
		return r.Status, r.Message
	}

	fields := strings.Fields(string(out))
	for index, field := range fields {
		if field == agentID && index+1 < len(fields) {
			return fields[index+1], strings.Join(fields[index+2:], " ")
		}
	}
	return "", ""
}

func (b *bridge) finishPaseoSend(ctx context.Context, agentID string, out []byte) (string, error) {
	status, message := parsePaseoSendOutput(out, agentID)
	switch status {
	case "completed":
		return b.fetchLastReply(ctx, agentID)
	case "permission":
		// Ask-mode agents can't wait for a human: deny the request and take
		// whatever the agent settles on without the tool.
		b.paseoCmd(ctx, "permit", "deny", agentID, "--all")
		b.paseoCmd(ctx, "wait", agentID, "--timeout", "30")
		if text, err := b.fetchLastReply(ctx, agentID); err == nil {
			return text, nil
		}
		return "Такое действие мне нельзя.", nil
	default:
		return "", fmt.Errorf("paseo send status %q: %s", status, message)
	}
}

// paseoSend delivers the prompt and waits for the turn; the reply itself is
// read back from the agent timeline by fetchLastReply.
func (b *bridge) paseoSend(ctx context.Context, agentID, prompt string) (string, error) {
	// interrupt: a voice question outranks whatever the session is still
	// chewing on; without it a send steers into a stale, over-time turn.
	out, err := b.paseoCmd(ctx, "send", agentID, "--behavior", "interrupt", "--prompt", prompt, "--json")
	if err != nil {
		return "", err
	}
	return b.finishPaseoSend(ctx, agentID, out)
}

// lastOfType returns id and text of the newest timeline item of the given
// type; the id tells a fresh item from a stale one.
func (b *bridge) lastOfType(ctx context.Context, agentID, itemType string) (string, string, error) {
	out, err := b.paseoCmd(ctx, "logs", agentID, "--tail", "12", "--json")
	if err != nil {
		return "", "", fmt.Errorf("paseo logs: %w", err)
	}
	var r struct {
		Items []struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			MessageID string `json:"messageId"`
		} `json:"items"`
	}
	if json.Unmarshal(out, &r) != nil {
		return "", "", fmt.Errorf("paseo logs: bad output %s", truncate(string(out), 200))
	}
	for i := len(r.Items) - 1; i >= 0; i-- {
		if r.Items[i].Type == itemType && strings.TrimSpace(r.Items[i].Text) != "" {
			return r.Items[i].MessageID, strings.TrimSpace(r.Items[i].Text), nil
		}
	}
	return "", "", fmt.Errorf("no %s in last %d items", itemType, len(r.Items))
}

func (b *bridge) lastAssistant(ctx context.Context, agentID string) (string, string, error) {
	return b.lastOfType(ctx, agentID, "assistant_message")
}

func (b *bridge) fetchLastReply(ctx context.Context, agentID string) (string, error) {
	_, text, err := b.lastAssistant(ctx, agentID)
	return text, err
}

func (b *bridge) askVoice(ctx context.Context, question, client string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, b.cfg.timeout)
	defer cancel()

	if b.agentID == "" {
		b.agentID = b.loadAgentID()
	}
	// Long-idle sessions only carry stale context: a fresh one is cheaper
	// than dragging the whole accumulated timeline into every reply.
	if b.agentID != "" && b.voiceStale() {
		log.Printf("voice session idle over %s — resetting", b.cfg.voiceIdleTTL)
		if _, err := b.paseoCmd(ctx, "delete", b.agentID); err != nil {
			log.Printf("voice session delete: %v", err)
		}
		b.agentID = ""
		os.Remove(b.cfg.agentFile)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if b.agentID == "" {
			id, err := b.createVoiceAgent(ctx)
			if err != nil {
				return "", err
			}
			b.saveAgentID(id)
			go b.sweepVoiceAgents(id)
		}
		// Baseline for the late-marker watcher: the turn keeps running
		// daemon-side even if the caller is about to leave, and any
		// assistant_message other than this one is new.
		prevID, _, _ := b.lastAssistant(ctx, b.agentID)
		text, err := b.paseoSend(ctx, b.agentID, question)
		if err == nil {
			b.touchAgentFile()
			return text, nil
		} else if ctx.Err() != nil {
			b.watchLateMarker(b.agentID, client, prevID)
			if ctx.Err() == context.DeadlineExceeded {
				return "", fmt.Errorf("paseo timeout after %s", b.cfg.timeout)
			}
			return "", fmt.Errorf("paseo aborted: %v", ctx.Err())
		}
		log.Printf("voice agent send failed, recreating session: %v", err)
		b.agentID = ""
	}
	return "", fmt.Errorf("voice agent unreachable after recreate")
}

// sweepVoiceAgents hard-deletes leftover source=voice agents in the voice
// workspace: the recreate path above forgets a failed agent without deleting
// it, and crashed runs leak the same way — orphans linger as dead
// Voice-assistant cards in the Paseo UI. Runs detached so the listing and
// deletes don't eat the voice turn's deadline.
func (b *bridge) sweepVoiceAgents(keepID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := b.paseoCmd(ctx, "ls", "--global", "--all", "--label", "source=voice", "--json")
	if err != nil {
		log.Printf("voice sweep list: %v", err)
		return
	}
	var agents []struct {
		ID  string `json:"id"`
		Cwd string `json:"cwd"`
	}
	if json.Unmarshal(out, &agents) != nil {
		log.Printf("voice sweep list: bad output %s", truncate(string(out), 200))
		return
	}
	for _, a := range agents {
		if a.ID == keepID || !strings.EqualFold(a.Cwd, b.cfg.workspaceDir) {
			continue
		}
		if _, err := b.paseoCmd(ctx, "delete", a.ID); err != nil {
			log.Printf("voice sweep delete %s: %v", a.ID, err)
		} else {
			log.Printf("voice sweep deleted orphan %s", a.ID)
		}
	}
}

func completionResponse(model, text string) chatCompletion {
	var r chatCompletion
	r.ID = fmt.Sprintf("chatcmpl-devin-%d", time.Now().UnixNano())
	r.Object = "chat.completion"
	r.Created = time.Now().Unix()
	r.Model = model
	r.Choices = []struct {
		Index        int         `json:"index"`
		Message      chatMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	}{{
		Index:        0,
		Message:      chatMessage{Role: "assistant", Content: text},
		FinishReason: "stop",
	}}
	return r
}

func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "..."
}

func lastUserMessage(messages []chatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[i].Content
		}
	}
	return ""
}

// Dedup is keyed by client IP plus target chat so one sender can't replay
// the same forward to the same person.
func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// Quasar re-sends the previous question on a bare "спроси нейросеть", which
// replays side-effecting commands like "отправь в телеграм". Identical
// payloads are refused within this window (quasar context ttl is 300s).
const telegramDedupTTL = 10 * time.Minute

func (b *bridge) alreadySent(key, text string) bool {
	b.replyMu.Lock()
	defer b.replyMu.Unlock()
	e, ok := b.lastSent[key]
	return ok && e.text == text && time.Since(e.at) < telegramDedupTTL
}

func (b *bridge) rememberSent(key, text string) {
	b.replyMu.Lock()
	defer b.replyMu.Unlock()
	b.lastSent[key] = sentEntry{text: text, at: time.Now()}
}

// --- Quasar routing classifier fast-path ---
//
// Quasar Bridge has no separate classifier backend: it sends its classifier
// instruction (which quotes all three {"route":"..."} literals) plus the user
// phrase to the same /v1/chat/completions. Answering those through `devin -p`
// costs several seconds and holds the devin mutex, so we detect them and
// forward to a cheap fast model instead.

var routeRe = regexp.MustCompile(`"route"\s*:\s*"(home|llm|yandex)"`)

func isClassifierRequest(messages []chatMessage) bool {
	var sb strings.Builder
	for _, m := range messages {
		sb.WriteString(m.Content)
	}
	compact := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, sb.String())
	return strings.Contains(compact, `{"route":"home"}`) &&
		strings.Contains(compact, `{"route":"llm"}`) &&
		strings.Contains(compact, `{"route":"yandex"}`)
}

func joinMessages(messages []chatMessage) string {
	var sb strings.Builder
	for _, m := range messages {
		sb.WriteString(m.Content)
		sb.WriteString("\n\n")
	}
	return strings.TrimSpace(sb.String())
}

// classify returns one of "home", "llm", "yandex"; any failure degrades to
// "yandex" so Quasar always gets a valid fast route instead of an error wait.
// Two hedged attempts: upstream latency spikes occasionally stall the first
// try past the deadline while a parallel retry answers in ~1s.
func (b *bridge) classify(ctx context.Context, messages []chatMessage) string {
	ctx, cancel := context.WithTimeout(ctx, b.cfg.classifierTimeout)
	defer cancel()

	results := make(chan string, 1)
	go b.classifyAttempt(ctx, messages, results)
	select {
	case r := <-results:
		return r
	case <-time.After(1500 * time.Millisecond):
	}
	go b.classifyAttempt(ctx, messages, results)
	select {
	case r := <-results:
		return r
	case <-ctx.Done():
		return "yandex"
	}
}

func (b *bridge) classifyAttempt(ctx context.Context, messages []chatMessage, results chan<- string) {
	// The official opencode CLI is the only identity Zen's anonymous free tier
	// accepts, so classification is a `opencode run` spawn, not an HTTP call.
	if r := b.classifyViaOpencode(ctx, messages); r != "" {
		select {
		case results <- r:
		default:
		}
	}
}

// classifyViaOpencode shells out to `opencode run --format json`, scans the
// NDJSON event stream for the last text part and extracts the route from it.
//
// A fixed --dir matters: opencode embeds the workdir into its ~11K-token agent
// system prompt, so a fresh temp dir per call busts the provider prompt cache
// and each classify costs ~10s. A stable dir caches the prefix → ~2s.
// opencode.json in that dir disables tools: the model must not go agentic and
// burn the budget on bash calls.
func (b *bridge) classifyViaOpencode(ctx context.Context, messages []chatMessage) string {
	prompt := joinMessages(messages)
	if prompt == "" {
		return ""
	}

	workDir := filepath.Join(os.TempDir(), "llm-bridge-cls")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		log.Printf("classifier(opencode) mkdir: %v", err)
		return ""
	}
	if err := os.WriteFile(filepath.Join(workDir, "opencode.json"),
		[]byte(`{"tools":{"bash":false,"edit":false,"write":false,"patch":false,"task":false,"skill":false,"webfetch":false,"read":false,"grep":false,"glob":false,"list":false,"todoread":false,"todowrite":false}}`),
		0o644); err != nil {
		log.Printf("classifier(opencode) write config: %v", err)
	}

	args := []string{"run", "--format", "json", "--pure", "-m", b.cfg.opencodeModel, "--dir", workDir}
	if b.cfg.opencodeVariant != "" {
		args = append(args, "--variant", b.cfg.opencodeVariant)
	}
	args = append(args, prompt)
	cmd := exec.CommandContext(ctx, b.cfg.opencodeBin, args...)
	cmd.Dir = workDir
	cmd.Env = os.Environ()

	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			log.Printf("classifier(opencode) exit %v: %s", err, truncate(string(ee.Stderr), 300))
		} else {
			log.Printf("classifier(opencode): %v", err)
		}
		return ""
	}

	var text string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") || !strings.Contains(line, `"type":"text"`) {
			continue
		}
		var ev struct {
			Part struct {
				Text string `json:"text"`
			} `json:"part"`
		}
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Part.Text != "" {
			text = ev.Part.Text
		}
	}
	if m := routeRe.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	log.Printf("classifier(opencode): no route in reply %q", truncate(text, 200))
	return ""
}

// classifyViaDevin answers a routing-classifier prompt with a throwaway
// `devin -p` run. Used only when the opencode classifier is disabled: keeps
// classify turns out of the shared voice session.
func (b *bridge) classifyViaDevin(ctx context.Context, prompt string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, b.cfg.timeout)
	defer cancel()

	workDir, err := os.MkdirTemp("", "devin-cls-")
	if err != nil {
		return "", fmt.Errorf("mktemp: %w", err)
	}
	defer os.RemoveAll(workDir)

	cmd := exec.CommandContext(ctx, b.cfg.devinBin,
		"-p", "--model", b.cfg.devinModel,
		"--permission-mode", "auto", // auto-approves read-only tools only
		"--respect-workspace-trust", "false",
		"--", prompt)
	cmd.Dir = workDir
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("devin timeout after %s", b.cfg.timeout)
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("devin exit %v: %s", err, truncate(string(ee.Stderr), 200))
		}
		return "", fmt.Errorf("devin: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// --- "повтори" fast-path ---
//
// "повтори" asks for the previous reply re-read verbatim — not a new
// question. Sending it into the voice session spends a turn regenerating a
// *different* answer and quotes the filler word into session context. The
// reply is served straight from the session log instead: verbatim, no
// turn, no thinking. Triggers are exact whole-phrase matches so requests
// like "повтори слово холодильник" still reach the agent.

var defaultRepeatPhrases = []string{
	"повтори", "повтори еще раз", "повтори пожалуйста",
	"еще раз", "еще разок", "скажи еще раз",
	"повтори ответ", "повтори последний ответ", "повтори свой ответ",
	"повтори что ты сказал", "что ты сказал",
}

func normalizePhrase(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "ё", "е")
	s = strings.Join(strings.Fields(s), " ")
	return strings.Trim(s, " .!?…,;:")
}

func (b *bridge) isRepeatRequest(q string) bool {
	return b.cfg.repeatPhrases[normalizePhrase(q)]
}

// turnTail locates the newest user_message and the newest non-empty
// assistant_message in the session log; pending means a question is still
// being answered daemon-side (a turn that outlived its caller).
type turnTail struct {
	asstText string
	pending  bool
}

func (b *bridge) turnTail(ctx context.Context, agentID string) (turnTail, error) {
	out, err := b.paseoCmd(ctx, "logs", agentID, "--tail", "12", "--json")
	if err != nil {
		return turnTail{}, fmt.Errorf("paseo logs: %w", err)
	}
	var r struct {
		Items []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"items"`
	}
	if json.Unmarshal(out, &r) != nil {
		return turnTail{}, fmt.Errorf("paseo logs: bad output %s", truncate(string(out), 200))
	}
	var t turnTail
	userIdx, asstIdx := -1, -1
	for i, it := range r.Items {
		switch it.Type {
		case "user_message":
			userIdx = i
		case "assistant_message":
			if s := strings.TrimSpace(it.Text); s != "" {
				asstIdx, t.asstText = i, s
			}
		}
	}
	t.pending = userIdx > asstIdx
	return t, nil
}

// Bounds of the repeat wait: when the newest user question has no answer
// yet (orphan turn still running), poll until it lands — but stay inside
// the ~64s Quasar client deadline.
const repeatWaitMax = 50 * time.Second
const repeatPoll = 4 * time.Second

// repeatReply serves "повтори" without a voice turn: the verbatim newest
// assistant_message from the session log. If that reply is still being
// produced by an orphaned turn, it is waited on so the answer that missed
// its deadline can still be heard.
func (b *bridge) repeatReply(ctx context.Context) (string, error) {
	agentID := b.loadAgentID()
	// No voiceStale gate: an idle-expired session still holds the reply the
	// caller wants re-heard — staleness is only a reason to drop context on
	// the next real turn. A truly dead agent fails turnTail's paseo logs.
	if agentID == "" {
		return "Пока нечего повторять.", nil
	}
	ctx, cancel := context.WithTimeout(ctx, repeatWaitMax)
	defer cancel()
	for {
		t, err := b.turnTail(ctx, agentID)
		if err != nil {
			return "", err
		}
		if !t.pending {
			if t.asstText == "" {
				return "Пока нечего повторять.", nil
			}
			return t.asstText, nil
		}
		select {
		case <-ctx.Done():
			return "Я ещё думаю — скажи повтори чуть позже.", nil
		case <-time.After(repeatPoll):
		}
	}
}

// --- telegram forwarding via agent marker ---
//
// The voice agent answers with "TG_SEND:" on its own line when the user asks
// to forward something to Telegram (contract lives in the workspace
// AGENTS.md); everything after the marker is the payload. Triggering is the
// model's semantic decision, so any phrasing works and no input regex is
// needed.

// tgMarkerRe matches the forward marker anywhere in the reply: "TG_SEND:"
// targets the owner's own chat, "TG_SEND_TO <name>:" resolves the name
// through the contacts file. Case-insensitive; the payload follows the colon.
var tgMarkerRe = regexp.MustCompile(`(?i)TG_SEND(?:_TO[ \t]*([^:\n]*))?[ \t]*:`)

// telegramMarker returns the target contact name ("" = the owner's own
// chat) and the payload to forward; ok is false without a marker or on an
// empty payload.
func telegramMarker(reply string) (target, payload string, ok bool) {
	m := tgMarkerRe.FindStringSubmatchIndex(reply)
	if m == nil {
		return "", "", false
	}
	payload = strings.TrimSpace(reply[m[1]:])
	if m[2] >= 0 {
		target = strings.TrimSpace(reply[m[2]:m[3]])
	}
	return target, payload, payload != ""
}

// resolveChat maps a marker target to a chat id: an empty name is the
// owner's own chat (BOT_ID), anything else looks up the contacts file.
func (b *bridge) resolveChat(target string) (int64, bool) {
	if target == "" {
		id, err := strconv.ParseInt(strings.TrimSpace(b.cfg.botChatID), 10, 64)
		return id, err == nil
	}
	return b.contacts.lookup(target)
}

func (b *bridge) actionForward(ctx context.Context, target, payload, client string) string {
	chatID, ok := b.resolveChat(target)
	if !ok {
		log.Printf("telegram send: unknown contact %q", target)
		if target == "" {
			return "Не получилось отправить."
		}
		return "Не знаю контакт " + target + "."
	}
	key := client + "|" + strconv.FormatInt(chatID, 10)
	if b.alreadySent(key, payload) {
		return "Уже отправлено."
	}
	if err := b.sendTelegram(ctx, chatID, payload); err != nil {
		log.Printf("telegram send: %v", err)
		return "Не получилось отправить."
	}
	b.rememberSent(key, payload)
	return "Отправлено."
}

// markerWatchTTL bounds the late-marker watch below; afterwards a still
// running orphan turn is killed via `paseo stop`.
const markerWatchTTL = 6 * time.Minute

// watchLateMarker keeps polling a voice turn whose HTTP caller is gone
// (client cancel or TURN_TIMEOUT): the turn runs on daemon-side, and a
// late TG_SEND marker is still delivered to Telegram. Each new
// assistant_message becomes the baseline — an interrupted or markerless
// turn just burns the TTL. alreadySent dedup inside actionForward covers
// the case where a later live request forwarded the same payload. When the
// TTL expires without a marker and the orphan's user_message is still the
// session's tail, the hung turn is stopped — a newer user_message means a
// live question owns the turn now, so it is left alone.
func (b *bridge) watchLateMarker(agentID, client, prevMsgID string) {
	ctx, cancel := context.WithTimeout(context.Background(), markerWatchTTL)
	// Captured synchronously, while b.mu still blocks a fresh send: the
	// newest user_message at this moment can only be our orphan's.
	ourUserID, _, _ := b.lastOfType(ctx, agentID, "user_message")
	go func() {
		defer cancel()
		for ctx.Err() == nil {
			time.Sleep(10 * time.Second)
			id, text, err := b.lastAssistant(ctx, agentID)
			if err != nil || id == "" || id == prevMsgID {
				continue
			}
			prevMsgID = id
			if target, payload, ok := telegramMarker(text); ok {
				log.Printf("late TG_SEND for %s: %s", client,
					b.actionForward(context.Background(), target, payload, client))
				return
			}
		}
		uid, _, err := b.lastOfType(context.Background(), agentID, "user_message")
		if err == nil && uid == ourUserID {
			log.Printf("voice turn outlived caller by %s — paseo stop %s", markerWatchTTL, agentID)
			if _, err := b.paseoCmd(context.Background(), "stop", agentID); err != nil {
				log.Printf("paseo stop %s: %v", agentID, err)
			}
		}
	}()
}

func (b *bridge) sendTelegram(ctx context.Context, chatID int64, text string) error {
	if b.cfg.botToken == "" {
		return fmt.Errorf("telegram not configured: set BOT_TOKEN")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	payload, _ := json.Marshal(map[string]any{
		"chat_id": chatID,
		"text":    text,
	})

	// The route to api.telegram.org (through the local ss proxy) flaps under
	// DPI: one attempt EOFs, the next gets through. Retry transport errors
	// so a send lands in a live window; API answers are not retried.
	for attempt := 1; ; attempt++ {
		err := b.sendTelegramOnce(ctx, payload)
		if err == nil {
			return nil
		}
		var apiErr *tgAPIError
		if errors.As(err, &apiErr) || attempt >= 4 || ctx.Err() != nil {
			return err
		}
		log.Printf("telegram send attempt %d failed (retrying): %v", attempt, err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(1500 * time.Millisecond):
		}
	}
}

// tgAPIError marks "Telegram answered, but not ok": retrying is pointless.
type tgAPIError struct {
	status int
	desc   string
}

func (e *tgAPIError) Error() string {
	return fmt.Sprintf("telegram api status %d: %s", e.status, e.desc)
}

func (b *bridge) sendTelegramOnce(ctx context.Context, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://api.telegram.org/bot"+b.cfg.botToken+"/sendMessage",
		bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.tgHTTP.Do(req)
	if err != nil {
		// url.Error strings the bot-token URL into logs; keep the cause only.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return uerr.Err
		}
		return err
	}
	defer resp.Body.Close()
	var out struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK || !out.OK {
		return &tgAPIError{status: resp.StatusCode, desc: out.Description}
	}
	return nil
}

// --- contacts & getUpdates poller ---
//
// The poller owns the bot's update queue — no other getUpdates consumer is
// allowed (a manual debug call now returns an empty queue; watch bridge.log
// instead). Every private-chat message teaches the contacts file the
// sender's first name and username, so anyone who once wrote the bot becomes
// a sendable TG_SEND_TO target. The offset lives only in memory: a restart
// re-reads Telegram's ~24h backlog, which is idempotent and even re-learns
// a deleted contacts file.

type tgUpdate struct {
	UpdateID int64            `json:"update_id"`
	Message  *tgUpdateMessage `json:"message"`
}

type tgUpdateMessage struct {
	From struct {
		FirstName string `json:"first_name"`
		Username  string `json:"username"`
	} `json:"from"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
}

func (b *bridge) pollTelegram(ctx context.Context) {
	var offset int64
	for ctx.Err() == nil {
		updates, err := b.getUpdates(ctx, offset)
		if err != nil {
			var apiErr *tgAPIError
			if errors.As(err, &apiErr) {
				log.Printf("telegram poller stopped: %v", err)
				return
			}
			log.Printf("telegram poll: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		for _, u := range updates {
			offset = u.UpdateID + 1
			if m := u.Message; m != nil && m.Chat.Type == "private" {
				b.contacts.learn([]string{
					strings.ToLower(strings.TrimSpace(m.From.FirstName)),
					strings.ToLower(strings.TrimSpace(m.From.Username)),
				}, m.Chat.ID)
			}
		}
	}
}

func (b *bridge) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates?offset=%d&timeout=25",
			b.cfg.botToken, offset), nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.tgPoll.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return nil, uerr.Err
		}
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		OK          bool       `json:"ok"`
		Description string     `json:"description"`
		Result      []tgUpdate `json:"result"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK || !out.OK {
		return nil, &tgAPIError{status: resp.StatusCode, desc: out.Description}
	}
	return out.Result, nil
}

// contactStore maps lowercased names/aliases to Telegram chat ids. The file
// is the source of truth: every lookup re-reads it so hand-added aliases
// apply without a restart, and learn merges into it so manual edits survive
// between polls.
type contactStore struct {
	mu      sync.Mutex
	path    string
	entries map[string]int64
}

func (s *contactStore) readFile() map[string]int64 {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil
	}
	m := map[string]int64{}
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	norm := make(map[string]int64, len(m))
	for k, v := range m {
		norm[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return norm
}

func (s *contactStore) current() map[string]int64 {
	if m := s.readFile(); m != nil {
		s.entries = m
	}
	return s.entries
}

func (s *contactStore) lookup(name string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.current()[strings.ToLower(strings.TrimSpace(name))]
	return id, ok
}

func (s *contactStore) learn(names []string, chatID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.current()
	if cur == nil {
		cur = map[string]int64{}
	}
	changed := false
	for _, n := range names {
		if n != "" && cur[n] != chatID {
			cur[n] = chatID
			log.Printf("tg: contact %q -> %d", n, chatID)
			changed = true
		}
	}
	if !changed {
		return
	}
	s.entries = cur
	data, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		log.Printf("tg: contacts write: %v", err)
		return
	}
	if err := os.Rename(tmp, s.path); err != nil {
		log.Printf("tg: contacts rename: %v", err)
	}
}

func (b *bridge) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "messages is empty")
		return
	}

	reqID := fmt.Sprintf("%x", time.Now().UnixNano()&0xFFFFFF)
	// provider= is the effective backend (req.Model from the client is
	// ignored), asked= is what was requested.
	log.Printf("req=%s from=%s provider=%q asked=%q messages=%d question=%q",
		reqID, r.RemoteAddr, b.cfg.provider, req.Model, len(req.Messages), truncate(lastUserMessage(req.Messages), 500))

	// Quasar routing classifier: detected before the voice session because
	// classify prompts quote the user phrase verbatim and must not pollute
	// its context. opencode backend when enabled; otherwise a throwaway
	// `devin -p` answers and we extract the route literal from its reply.
	if isClassifierRequest(req.Messages) {
		start := time.Now()
		route := ""
		if b.cfg.classifierOn {
			route = b.classify(r.Context(), req.Messages)
		} else if text, err := b.classifyViaDevin(r.Context(), joinMessages(req.Messages)); err == nil {
			if m := routeRe.FindStringSubmatch(text); m != nil {
				route = m[1]
			}
		} else {
			log.Printf("req=%s classifier devin error after %s: %v", reqID, time.Since(start).Round(time.Millisecond), err)
		}
		if route == "" {
			route = "yandex"
		}
		log.Printf("req=%s classifier route=%s in %s", reqID, route, time.Since(start).Round(time.Millisecond))
		b.writeReply(w, req.Stream, `{"route":"`+route+`"}`)
		return
	}

	start := time.Now()
	client := clientIP(r.RemoteAddr)
	question := lastUserMessage(req.Messages)

	// "повтори" replays the last reply verbatim, session state untouched.
	if b.isRepeatRequest(question) {
		text, err := b.repeatReply(r.Context())
		if err != nil {
			log.Printf("req=%s repeat error after %s: %v", reqID, time.Since(start).Round(time.Millisecond), err)
			text = "Пока нечего повторять."
		}
		if target, payload, ok := telegramMarker(text); ok {
			text = b.actionForward(r.Context(), target, payload, client)
		}
		log.Printf("req=%s repeat in %s: %q", reqID, time.Since(start).Round(time.Millisecond), truncate(text, 500))
		b.writeReply(w, req.Stream, b.cfg.ttsPrefix+text)
		return
	}

	text, err := b.askVoice(r.Context(), question, client)
	if err != nil {
		log.Printf("req=%s paseo error after %s: %v", reqID, time.Since(start).Round(time.Millisecond), err)
		writeOpenAIError(w, http.StatusBadGateway, err.Error())
		return
	}
	log.Printf("req=%s answered in %s: %q", reqID, time.Since(start).Round(time.Millisecond), truncate(text, 500))

	// TG_SEND marker: the voice agent asks us to forward a payload to
	// Telegram; the speaker hears a short confirmation instead of the body.
	if target, payload, ok := telegramMarker(text); ok {
		text = b.actionForward(r.Context(), target, payload, client)
	}

	// TTS markup prefix (e.g. <speaker voice="zahar" emotion="evil">) applies to
	// the whole reply; Quasar Bridge strips it before showing text.
	b.writeReply(w, req.Stream, b.cfg.ttsPrefix+text)
}

func (b *bridge) writeReply(w http.ResponseWriter, stream bool, text string) {
	resp := completionResponse(b.cfg.devinModel, text)
	w.Header().Set("Content-Type", "application/json")
	if stream {
		// Minimal SSE: one chunk with the whole reply, then [DONE].
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := map[string]any{
			"id": resp.ID, "object": "chat.completion.chunk",
			"created": resp.Created, "model": resp.Model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]string{"role": "assistant", "content": text},
				"finish_reason": "stop",
			}},
		}
		data, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return
	}
	json.NewEncoder(w).Encode(resp)
}

func (b *bridge) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if b.cfg.authToken != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if got != b.cfg.authToken {
				writeOpenAIError(w, http.StatusUnauthorized, "invalid API key")
				return
			}
		}
		next(w, r)
	}
}

func main() {
	// All log lines go to stdout: Start-Process redirects stdout to bridge.log,
	// stderr is reserved for actual panics/runtime errors.
	log.SetOutput(os.Stdout)

	cfg := loadConfig()
	b := &bridge{cfg: cfg, lastSent: make(map[string]sentEntry)}
	b.contacts = &contactStore{path: cfg.contactsFile}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.proxyURL != "" {
		if u, err := url.Parse(cfg.proxyURL); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	b.tgHTTP = &http.Client{Transport: tr, Timeout: 15 * time.Second}
	// The long-poll needs headroom over getUpdates?timeout=25; sharing the
	// proxied transport with the send client is fine.
	b.tgPoll = &http.Client{Transport: tr, Timeout: 45 * time.Second}
	if cfg.botToken != "" {
		go b.pollTelegram(context.Background())
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/v1/models", b.auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []map[string]any{{
				"id":       cfg.devinModel,
				"object":   "model",
				"created":  0,
				"owned_by": "llm-bridge",
			}},
		})
	}))
	mux.HandleFunc("/v1/chat/completions", b.auth(b.handleChatCompletions))

	ln, err := net.Listen("tcp", cfg.listenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", cfg.listenAddr, err)
	}
	log.Printf("llm-bridge listening on %s (provider=%s, workspace=%s, timeout=%s, tts_prefix=%q, classifier=%v:%s, telegram=%v)",
		cfg.listenAddr, cfg.provider, cfg.workspaceID, cfg.timeout, cfg.ttsPrefix, cfg.classifierOn, cfg.opencodeModel, cfg.botToken != "" && cfg.botChatID != "")
	log.Fatal(http.Serve(ln, mux))
}
