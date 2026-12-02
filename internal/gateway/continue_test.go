package gateway

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"opencode2api/internal/config"
	"opencode2api/internal/identity"
	"opencode2api/internal/models"
	wire "opencode2api/internal/protocol"
	"opencode2api/internal/telemetry"
)

const resumeFixtureSSE = `data: {"id":"chunk","object":"chat.completion.chunk","model":"fixture-free","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}` + "\n\n"

func TestResumeSegmentAliasAndProxySession(t *testing.T) {
	for _, tc := range []struct {
		name        string
		statuses    []int
		publicModel string
		wantModel   string
		wantRenew   bool
	}{
		{name: "keeps public model alias", statuses: []int{http.StatusOK}, publicModel: "fixture-public", wantModel: "fixture-public"},
		{name: "renews session after proxy 429", statuses: []int{http.StatusTooManyRequests, http.StatusOK}, wantModel: "fixture-free", wantRenew: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			sessions := make(chan string, 8)
			cfg := config.Config{
				Anonymous:   true,
				Retry:       config.RetryConfig{MaxAttempts: 3, TimeoutSeconds: 5},
				Performance: config.PerformanceConfig{ConnectTimeoutSeconds: 1, FailureCooldownSeconds: 1},
				// A non-/inference lane keeps the test on the plain HTTP proxy
				// client; the Bun transport would CONNECT through it instead.
				Upstream: config.UpstreamConfig{Anonymous: "http://upstream.invalid/resume", Zen: "http://upstream.invalid/resume"},
			}
			for range tc.statuses {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					position := int(count.Add(1)) - 1
					sessions <- r.Header.Get("x-opencode-session")
					status := http.StatusInternalServerError
					if position < len(tc.statuses) {
						status = tc.statuses[position]
					}
					if status/100 == 2 {
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(status)
						_, _ = fmt.Fprint(w, resumeFixtureSSE)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = fmt.Fprint(w, `{"fixture":true}`)
				}))
				t.Cleanup(server.Close)
				cfg.Proxies = append(cfg.Proxies, server.URL)
			}
			g, err := New(cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, proxy := range g.transports.items {
					proxy.client.CloseIdleConnections()
					proxy.bun.CloseIdleConnections()
				}
			})
			g.catalog.ReplaceWithCapabilities([]string{"fixture-free"}, nil,
				map[config.Tier]map[string]wire.Protocol{config.TierZen: {"fixture-free": wire.Chat}}, nil, nil)
			ids := identity.RequestIDs{
				Session: identity.CanonicalSessionID("resume-fixture-root"), ChildSession: identity.CanonicalSessionID("resume-fixture-child"),
				ParentSession: identity.CanonicalSessionID("resume-fixture-parent"), Project: "fixed-project", Request: "req-fixture", Message: "msg-fixture",
			}
			requestCtx, cancel := context.WithTimeout(telemetry.WithRequestMeta(context.Background(), &telemetry.RequestMeta{Request: ids.Request, Session: ids.Session}), 5*time.Second)
			defer cancel()
			resumer := &gatewayStreamResumer{
				g: g, requestCtx: requestCtx, clientCtx: context.Background(),
				streamState:         &anonymousStreamState{failed: map[*anonymousNode]bool{}},
				continuationTimeout: 5 * time.Second,
				route:               models.Route{ID: "fixture-free", Tier: config.TierZen, Protocol: wire.Chat, Anonymous: true},
				publicModel:         tc.publicModel, ids: ids,
				zenBody: []byte(`{"model":"fixture-free","messages":[{"role":"user","content":"Reply with OK"}],"stream":true}`),
			}
			reader, err := resumer.ResumeSegment("partial", "")
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			_ = reader.(io.Closer).Close()
			if !strings.Contains(string(body), `"model":"`+tc.wantModel+`"`) {
				t.Fatalf("resumed stream model = %q, want %q", body, tc.wantModel)
			}
			if tc.publicModel != "" && strings.Contains(string(body), `"model":"fixture-free"`) {
				t.Fatalf("resumed stream kept upstream model: %s", body)
			}
			if int(count.Load()) != len(tc.statuses) {
				t.Fatalf("attempts = %d, want %d", count.Load(), len(tc.statuses))
			}
			first := <-sessions
			if first == "" {
				t.Fatal("first attempt carried no session header")
			}
			if tc.wantRenew {
				second := <-sessions
				if second == "" || second == first {
					t.Fatalf("session was not renewed after proxy 429: %q -> %q", first, second)
				}
			}
		})
	}
}
