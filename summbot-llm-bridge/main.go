// summbot-llm-bridge exposes an isolated OpenAI-compatible endpoint for
// SummBot text generation through Paseo/Devin agents.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type config struct {
	listenAddr    string
	paseoBin      string
	provider      string
	model         string
	workspaceID   string
	workspaceDir  string
	workspaceFile string
	agentTitle    string
	allowedCIDR   string
	timeout       time.Duration
	authToken     string
}

type bridge struct {
	cfg config
	mu  sync.Mutex
}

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
}

func envOr(key, def string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return def
}

func loadConfig() config {
	timeout, err := time.ParseDuration(envOr("TURN_TIMEOUT", "180s"))
	if err != nil {
		timeout = 180 * time.Second
	}
	return config{
		listenAddr:    envOr("LISTEN_ADDR", ":8766"),
		paseoBin:      envOr("PASEO_BIN", "paseo"),
		provider:      envOr("PASEO_PROVIDER", "devin/swe-2-flash-high"),
		model:         envOr("SUMMBOT_MODEL", "swe-2-flash-high"),
		workspaceID:   envOr("PASEO_WORKSPACE", ""),
		workspaceDir:  envOr("WORKSPACE_DIR", `C:\OSPanel\domains\Golang\llm-bridge-summbot\workspace`),
		workspaceFile: envOr("WORKSPACE_ID_FILE", `C:\OSPanel\domains\Golang\llm-bridge-summbot\run\workspace.id`),
		agentTitle:    envOr("AGENT_TITLE", "SummBot isolated LLM"),
		allowedCIDR:   envOr("ALLOWED_CIDR", "172.18.0.0/16,192.168.176.0/20"),
		timeout:       timeout,
		authToken:     os.Getenv("AUTH_TOKEN"),
	}
}

func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func (b *bridge) peerAllowed(remoteAddr string) bool {
	peer := net.ParseIP(clientIP(remoteAddr))
	if peer == nil {
		log.Printf("summbot bridge rejected malformed peer=%q", remoteAddr)
		return false
	}
	if ipv4 := peer.To4(); ipv4 != nil {
		peer = ipv4
	}
	for _, value := range strings.Split(b.cfg.allowedCIDR, ",") {
		_, allowed, err := net.ParseCIDR(strings.TrimSpace(value))
		if err == nil && allowed.Contains(peer) {
			return true
		}
	}
	log.Printf("summbot bridge rejected peer=%q allowed=%q", remoteAddr, b.cfg.allowedCIDR)
	return false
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

func promptFromMessages(messages []chatMessage) string {
	var sb strings.Builder
	for _, message := range messages {
		content := strings.TrimSpace(message.Content)
		if content == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(message.Role)) {
		case "system":
			sb.WriteString("System instructions:\n")
		case "user":
			sb.WriteString("User request:\n")
		default:
			sb.WriteString("Context:\n")
		}
		sb.WriteString(content)
		sb.WriteString("\n\n")
	}
	return strings.TrimSpace(sb.String())
}

func lastUserMessage(messages []chatMessage) string {
	for index := len(messages) - 1; index >= 0; index-- {
		if strings.EqualFold(messages[index].Role, "user") {
			return messages[index].Content
		}
	}
	return ""
}

// paseoCmd strips agent-scoped variables so child calls are treated as
// person-originated messages rather than agent-to-agent messages.
func (b *bridge) paseoCmd(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.Command(b.cfg.paseoBin, args...)
	env := os.Environ()
	keep := env[:0]
	for _, entry := range env {
		if strings.HasPrefix(entry, "PASEO_AGENT_ID=") || strings.HasPrefix(entry, "PASEO_WORKSPACE_ID=") {
			continue
		}
		keep = append(keep, entry)
	}
	cmd.Env = keep
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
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
		return stdout.Bytes(), nil
	}
}

func decodeJSON(out []byte, target any) error {
	if err := json.Unmarshal(out, target); err == nil {
		return nil
	}
	start := bytes.IndexByte(out, '{')
	end := bytes.LastIndexByte(out, '}')
	if start < 0 || end <= start {
		return fmt.Errorf("bad output %s", truncate(string(out), 200))
	}
	return json.Unmarshal(out[start:end+1], target)
}

func (b *bridge) ensureWorkspace(ctx context.Context) (string, error) {
	if b.cfg.workspaceID == "" && b.cfg.workspaceFile != "" {
		if data, err := os.ReadFile(b.cfg.workspaceFile); err == nil {
			b.cfg.workspaceID = strings.TrimSpace(string(data))
		}
	}
	if b.cfg.workspaceID != "" {
		return b.cfg.workspaceID, nil
	}
	out, err := b.paseoCmd(ctx, "workspace", "create", "--isolation", "local",
		"--path", b.cfg.workspaceDir, "--title", b.cfg.agentTitle, "--json")
	if err != nil {
		return "", fmt.Errorf("workspace create: %w", err)
	}
	var created struct {
		WorkspaceID string `json:"workspaceId"`
	}
	if err := decodeJSON(out, &created); err != nil || created.WorkspaceID == "" {
		return "", fmt.Errorf("workspace create: bad output %s", truncate(string(out), 200))
	}
	b.cfg.workspaceID = created.WorkspaceID
	if b.cfg.workspaceFile != "" {
		if err := os.MkdirAll(filepath.Dir(b.cfg.workspaceFile), 0o755); err == nil {
			if err := os.WriteFile(b.cfg.workspaceFile, []byte(created.WorkspaceID+"\n"), 0o644); err != nil {
				log.Printf("workspace id write: %v", err)
			}
		}
	}
	return created.WorkspaceID, nil
}

func (b *bridge) createAgent(ctx context.Context, workspaceID string) (string, error) {
	out, err := b.paseoCmd(ctx, "run", "--workspace", workspaceID,
		"--provider", b.cfg.provider, "--mode", "ask",
		"--title", b.cfg.agentTitle, "--label", "source=summbot",
		"--no-wait", "--json", "Wait for the next request.")
	if err != nil {
		return "", err
	}
	var created struct {
		AgentID string `json:"agentId"`
	}
	if err := decodeJSON(out, &created); err != nil || created.AgentID == "" {
		return "", fmt.Errorf("paseo run: bad output %s", truncate(string(out), 200))
	}
	return created.AgentID, nil
}

func parsePaseoSendOutput(out []byte, agentID string) (status, message string) {
	var result struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := decodeJSON(out, &result); err == nil && result.Status != "" {
		return result.Status, result.Message
	}
	fields := strings.Fields(string(out))
	for index, field := range fields {
		if field == agentID && index+1 < len(fields) {
			return fields[index+1], strings.Join(fields[index+2:], " ")
		}
	}
	for index, field := range fields {
		if field == "completed" {
			return field, strings.Join(fields[index+1:], " ")
		}
	}
	return "", ""
}

func (b *bridge) lastOfType(ctx context.Context, agentID, itemType string) (string, string, error) {
	out, err := b.paseoCmd(ctx, "logs", agentID, "--tail", "12", "--json")
	if err != nil {
		return "", "", fmt.Errorf("paseo logs: %w", err)
	}
	var result struct {
		Items []struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			MessageID string `json:"messageId"`
		} `json:"items"`
	}
	if err := decodeJSON(out, &result); err != nil {
		return "", "", fmt.Errorf("paseo logs: bad output %s", truncate(string(out), 200))
	}
	for index := len(result.Items) - 1; index >= 0; index-- {
		if result.Items[index].Type == itemType && strings.TrimSpace(result.Items[index].Text) != "" {
			return result.Items[index].MessageID, strings.TrimSpace(result.Items[index].Text), nil
		}
	}
	return "", "", fmt.Errorf("no %s in last %d items", itemType, len(result.Items))
}

func (b *bridge) fetchLastReply(ctx context.Context, agentID string) (string, error) {
	_, text, err := b.lastOfType(ctx, agentID, "assistant_message")
	return text, err
}

func (b *bridge) finishPaseoSend(ctx context.Context, agentID string, out []byte) (string, error) {
	status, message := parsePaseoSendOutput(out, agentID)
	switch status {
	case "completed":
		return b.fetchLastReply(ctx, agentID)
	case "permission":
		b.paseoCmd(ctx, "permit", "deny", agentID, "--all")
		b.paseoCmd(ctx, "wait", agentID, "--timeout", "30")
		if text, err := b.fetchLastReply(ctx, agentID); err == nil {
			return text, nil
		}
		return "Action requests are disabled for SummBot.", nil
	default:
		return "", fmt.Errorf("paseo send status %q: %s", status, message)
	}
}

func (b *bridge) sendPromptFile(ctx context.Context, agentID, path string) (string, error) {
	out, err := b.paseoCmd(ctx, "send", agentID, "--behavior", "interrupt", "--prompt-file", path, "--json")
	if err != nil {
		return "", err
	}
	return b.finishPaseoSend(ctx, agentID, out)
}

func (b *bridge) ask(ctx context.Context, prompt string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, b.cfg.timeout)
	defer cancel()

	promptFile, err := os.CreateTemp("", "summbot-prompt-*.txt")
	if err != nil {
		return "", fmt.Errorf("prompt file: %w", err)
	}
	promptPath := promptFile.Name()
	defer os.Remove(promptPath)
	if _, err := promptFile.WriteString(prompt); err != nil {
		promptFile.Close()
		return "", fmt.Errorf("prompt file write: %w", err)
	}
	if err := promptFile.Close(); err != nil {
		return "", fmt.Errorf("prompt file close: %w", err)
	}

	var agentID string
	for attempt := 0; attempt < 2; attempt++ {
		workspaceID, err := b.ensureWorkspace(ctx)
		if err != nil {
			return "", err
		}
		agentID, err = b.createAgent(ctx, workspaceID)
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "WORKSPACE_NOT_FOUND") {
			return "", fmt.Errorf("paseo run: %w", err)
		}
		b.cfg.workspaceID = ""
		if b.cfg.workspaceFile != "" {
			if removeErr := os.Remove(b.cfg.workspaceFile); removeErr != nil {
				log.Printf("workspace id remove: %v", removeErr)
			}
		}
	}
	if err != nil {
		return "", fmt.Errorf("paseo run: %w", err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		if _, err := b.paseoCmd(cleanupCtx, "delete", agentID); err != nil {
			log.Printf("summbot agent delete %s: %v", agentID, err)
		}
	}()
	return b.sendPromptFile(ctx, agentID, promptPath)
}

func hasActionMarker(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "TG_SEND:") || strings.HasPrefix(trimmed, "TG_SEND_TO")
}

func writeOpenAIError(w http.ResponseWriter, status int, message string) {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": message, "type": kind},
	})
}

func truncate(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "..."
}

func completionResponse(model, text string) chatCompletion {
	response := chatCompletion{
		ID:      fmt.Sprintf("chatcmpl-summbot-%d", time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
	}
	response.Choices = []struct {
		Index        int         `json:"index"`
		Message      chatMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	}{{
		Index:        0,
		Message:      chatMessage{Role: "assistant", Content: text},
		FinishReason: "stop",
	}}
	return response
}

func (b *bridge) writeReply(w http.ResponseWriter, stream bool, text string) {
	response := completionResponse(b.cfg.model, text)
	w.Header().Set("Content-Type", "application/json")
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := map[string]any{
			"id": response.ID, "object": "chat.completion.chunk",
			"created": response.Created, "model": response.Model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]string{"role": "assistant", "content": text},
				"finish_reason": "stop",
			}},
		}
		data, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		return
	}
	json.NewEncoder(w).Encode(response)
}

func (b *bridge) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	if !b.peerAllowed(r.RemoteAddr) {
		writeOpenAIError(w, http.StatusForbidden, "SummBot endpoint is restricted to its Docker network")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data": []map[string]any{{
			"id":       b.cfg.model,
			"object":   "model",
			"created":  0,
			"owned_by": "summbot-llm-bridge",
		}},
	})
}

func (b *bridge) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if !b.peerAllowed(r.RemoteAddr) {
		writeOpenAIError(w, http.StatusForbidden, "SummBot endpoint is restricted to its Docker network")
		return
	}
	var request chatRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if len(request.Messages) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "messages is empty")
		return
	}
	if strings.TrimSpace(lastUserMessage(request.Messages)) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "user message is empty")
		return
	}
	prompt := promptFromMessages(request.Messages)
	requestID := fmt.Sprintf("%x", time.Now().UnixNano()&0xFFFFFF)
	log.Printf("summbot req=%s from=%s provider=%q asked=%q messages=%d",
		requestID, r.RemoteAddr, b.cfg.provider, request.Model, len(request.Messages))
	text, err := b.ask(r.Context(), prompt)
	if err != nil {
		log.Printf("summbot req=%s failed: %v", requestID, err)
		writeOpenAIError(w, http.StatusBadGateway, "SummBot generation failed")
		return
	}
	if hasActionMarker(text) {
		log.Printf("summbot req=%s rejected action marker", requestID)
		writeOpenAIError(w, http.StatusBadGateway, "action markers are disabled for SummBot")
		return
	}
	b.writeReply(w, request.Stream, text)
}

func main() {
	log.SetOutput(os.Stdout)
	cfg := loadConfig()
	bridge := &bridge{cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/v1/models", bridge.auth(bridge.handleModels))
	mux.HandleFunc("/v1/chat/completions", bridge.auth(bridge.handleChatCompletions))
	server := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("summbot-llm-bridge listening on %s (provider=%s, timeout=%s, allowed=%s)",
		cfg.listenAddr, cfg.provider, cfg.timeout, cfg.allowedCIDR)
	log.Fatal(server.ListenAndServe())
}
