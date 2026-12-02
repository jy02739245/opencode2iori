package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"opencode2api/internal/identity"
	wire "opencode2api/internal/protocol"
)

func TestOfficialPromptRecognition(t *testing.T) {
	for _, marker := range []string{opencodePromptMarker, opencodePromptV2Marker} {
		for _, protocol := range []wire.Protocol{wire.Chat, wire.Responses, wire.Anthropic} {
			for _, content := range []any{marker + "\nClient instructions", []any{map[string]any{"type": "text", "text": marker}}} {
				payload := map[string]any{"model": "deepseek-v4.1-flash-free"}
				switch protocol {
				case wire.Chat:
					payload["messages"] = []any{map[string]any{"role": "system", "content": content}}
				case wire.Responses:
					payload["instructions"] = content
				case wire.Anthropic:
					payload["system"] = content
				}
				before, _ := json.Marshal(payload)
				if injectOfficialPrompt(payload, protocol, false, nil) {
					t.Fatalf("%s: recognized prompt was injected twice", protocol)
				}
				after, _ := json.Marshal(payload)
				if string(before) != string(after) {
					t.Fatalf("%s: supplied official instructions were changed", protocol)
				}
			}
		}
	}
	prompt := opencodeSystemPrompt("opencode/fixture-model", false, nil)
	for _, want := range []string{opencodePromptV2Marker, "<system-update>", "<background-result>", "- Model ID: fixture-model", "<id>opencode</id>", "Working directory: unknown", "Platform: unknown"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("v2 prompt is missing %q", want)
		}
	}
	if strings.Contains(prompt, "tools.automation.") || strings.Contains(prompt, opencodePromptMarker) {
		t.Fatal("v2 prompt advertised an unavailable Code Mode catalog or retained the legacy prompt")
	}
}

func TestV243ToolContracts(t *testing.T) {
	wantOrder := []string{"edit", "generate_image", "generate_video", "glob", "grep", "question", "read", "shell", "skill", "subagent", "webfetch", "websearch", "write", "execute"}
	if !reflect.DeepEqual(officialToolNames(false), wantOrder) {
		t.Fatalf("tool order differs from the 2.4.3 capture: %v", officialToolNames(false))
	}
	for _, name := range wantOrder {
		definition, ok := officialToolDefinition(name, false)
		if !ok || definition.Description == "" || definition.Parameters == nil {
			t.Fatalf("missing captured definition for %s", name)
		}
		if strict := officialTool(wire.Chat, name, false, "darwin")["function"].(map[string]any)["strict"]; strict != false {
			t.Fatalf("%s: strict = %v", name, strict)
		}
	}
	read, _ := officialToolDefinition("read", false)
	offset := read.Parameters["properties"].(map[string]any)["offset"].(map[string]any)
	if _, exists := offset["minimum"]; exists {
		t.Fatal("read.offset retained its obsolete minimum")
	}
	subagent, _ := officialToolDefinition("subagent", false)
	if _, exists := subagent.Parameters["properties"].(map[string]any)["background"]; exists {
		t.Fatal("subagent retained the removed background parameter")
	}
	execute, _ := officialToolDefinition("execute", false)
	if !strings.Contains(execute.Description, "Each call is a fresh program; nothing carries over from earlier calls.") {
		t.Fatal("execute description lacks the 2.4.3 fresh-program note")
	}
	shell := officialTool(wire.Chat, "shell", false, "darwin")["function"].(map[string]any)
	if !strings.Contains(shell["description"].(string), "on macOS using zsh") {
		t.Fatal("macOS shell does not match the captured platform")
	}
}

func TestClientPatchRemainsExecutable(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"patch": map[string]any{"type": "string"}}, "required": []any{"patch"}}
	for _, protocol := range []wire.Protocol{wire.Chat, wire.Responses, wire.Anthropic} {
		payload := map[string]any{"tools": []any{adapterTool(protocol, "Patch", schema)}}
		renames, _ := renameAndCompleteTools(payload, protocol, false, "linux")
		name, ok := renames.Wire("Patch")
		if !ok || !strings.HasPrefix(name, wire.ClientToolPrefix) || !renames.Keep(name) || renames.Restore(name) != "Patch" {
			t.Fatalf("%s: client Patch no longer round-trips: %q", protocol, name)
		}
		tools := payload["tools"].([]any)
		parameters, _, _ := toolSchema(tools[len(tools)-1].(map[string]any), protocol)
		if !reflect.DeepEqual(parameters, schema) {
			t.Fatalf("%s: client Patch schema was replaced", protocol)
		}
		arguments, _ := renames.ToClientArguments(name, `{"patch":"fixture diff"}`)
		if arguments != `{"patch":"fixture diff"}` {
			t.Fatalf("%s: Patch arguments changed: %v", protocol, arguments)
		}
	}
}

func TestV2TraceHeaders(t *testing.T) {
	ids := identity.RequestIDs{Session: "ses_df6620b34ffexlt70EMKHXmB8i", Project: strings.Repeat("a", 40)}
	tracePattern := regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-01$`)
	b3Pattern := regexp.MustCompile(`^([0-9a-f]{32})-([0-9a-f]{16})-1-([0-9a-f]{16})$`)
	for _, protocol := range []wire.Protocol{wire.Chat, wire.Responses, wire.Anthropic} {
		req, err := upstreamRequest(context.Background(), "https://opencode.ai/inference", protocol, []byte(`{}`), ids, "public")
		if err != nil {
			t.Fatal(err)
		}
		trace := tracePattern.FindStringSubmatch(req.Header.Get("traceparent"))
		b3 := b3Pattern.FindStringSubmatch(req.Header.Get("b3"))
		if trace == nil || b3 == nil || trace[1] != b3[1] || trace[2] != b3[2] {
			t.Fatalf("%s: inconsistent W3C/B3 tracing headers: %v", protocol, req.Header)
		}
		if req.UserAgent() != "opencode/latest/2.4.3/cli" {
			t.Fatalf("outdated v2 User-Agent: %s", req.UserAgent())
		}
		if req.Header.Get("x-opencode-session") != ids.Session || req.Header.Get("x-opencode-request") != "" {
			t.Fatal("v2 session headers changed")
		}
		other := http.Header{}
		setV2Headers(other, protocol, ids)
		if other.Get("traceparent") == req.Header.Get("traceparent") {
			t.Fatal("separate upstream attempts reused a trace span")
		}
	}
}

func TestV2GzipBody(t *testing.T) {
	ids := identity.RequestIDs{Session: "ses_df6620b34ffexlt70EMKHXmB8i", Project: strings.Repeat("a", 40)}
	body := []byte(`{"model":"fixture"}`)
	req, err := upstreamRequest(context.Background(), "https://opencode.ai/inference", wire.Chat, body, ids, "public")
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("v2 Content-Encoding = %q", got)
	}
	compressed, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	req.Body.Close()
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	if !bytes.Equal(plain, body) {
		t.Fatalf("gzip round trip = %s", plain)
	}

	for _, baseURL := range []string{"https://proxy.example/inference", "https://opencode.ai/zen"} {
		req, err := upstreamRequest(context.Background(), baseURL, wire.Chat, body, ids, "public")
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("%s: Content-Encoding = %q", baseURL, got)
		}
	}
}
