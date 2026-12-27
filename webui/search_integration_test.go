package webui

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mudler/LocalAGI/core/types"
)

// Exercise the playground's native registry and HTTP handler against a real TLS server.
func TestContextSearchPlayground(t *testing.T) {
	const secret = "synthetic-context-key-quoted-'\\-only"
	type scenario struct {
		name, query, provider, count, key, body, want string
		status, wantStatus, wantCalls                 int
	}
	cases := []scenario{
		{"highlights", "public query", "context", "2", secret, `{"results":[{"url":"https://example.org/one","title":"One","description":"unused description","highlights":["Focused passage","Second passage"]},{"url":"https://example.org/two","title":"Two","description":"Description fallback"}]}`, "Focused passage", 200, 200, 1},
		{"empty", "public query", "context", "2", secret, `{"results":[]}`, "No search results", 200, 200, 1},
		{"missing results", "public query", "context", "2", secret, `{}`, "", 200, 500, 1},
		{"null results", "public query", "context", "2", secret, `{"results":null}`, "", 200, 500, 1},
		{"malformed response", "public query", "context", "2", secret, `{"results":"invalid"}`, "", 200, 500, 1},
		{"authentication", "public query", "context", "2", secret, `{"error":"` + secret + `"}`, "", 401, 500, 1},
		{"rate limit", "public query", "context", "2", secret, secret, "", 429, 500, 1},
		{"provider failure", "public query", "context", "2", secret, secret, "", 503, 500, 1},
		{"redirect", "public query", "context", "2", secret, "", "", 307, 500, 1},
		{"missing key", "public query", "context", "2", "", "", "", 200, 500, 0},
		{"blank query", "  ", "context", "2", secret, "", "", 200, 500, 0},
		{"limit too low", "public query", "context", "0", secret, "", "", 200, 500, 0},
		{"limit too high", "public query", "context", "101", secret, "", "", 200, 500, 0},
		{"unknown provider", "public query", "unknown", "2", secret, "", "", 200, 500, 0},
	}
	var current atomic.Value
	var calls atomic.Int32
	current.Store(cases[0])
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := current.Load().(scenario)
		calls.Add(1)
		var wire struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
			Index struct {
				ID         string          `json:"id"`
				Highlights json.RawMessage `json:"highlights"`
			} `json:"index"`
		}
		if r.Method != http.MethodPost || r.Host != "api.context.dev" || r.URL.Path != "/v1/search" || r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&wire) != nil || wire.Query != c.query || wire.Limit != 2 || wire.Index.ID != "web" || string(wire.Index.Highlights) != "{}" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if c.status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "https://other.example/steal")
		}
		w.WriteHeader(c.status)
		_, _ = io.WriteString(w, c.body)
	}))
	defer upstream.Close()
	original := http.DefaultTransport
	transport := original.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{RootCAs: upstream.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: upstream.Certificate().DNSNames[0]}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = original; transport.CloseIdleConnections() }()
	app := NewApp(WithLocalRAGURL("http://127.0.0.1:1"), WithStateDir(t.TempDir()))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(listener) }()
	defer app.Shutdown()
	client := &http.Client{Transport: original, Timeout: 10 * time.Second}
	endpoint := "http://" + listener.Addr().String()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CONTEXT_DEV_API_KEY", c.key)
			current.Store(c)
			calls.Store(0)
			payload, _ := json.Marshal(map[string]any{"config": map[string]string{"provider": c.provider, "results": c.count}, "params": map[string]string{"query": c.query}})
			response, err := client.Post(endpoint+"/api/action/search/run", "application/json", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != c.wantStatus || int(calls.Load()) != c.wantCalls {
				t.Fatalf("status=%d calls=%d, want status=%d calls=%d", response.StatusCode, calls.Load(), c.wantStatus, c.wantCalls)
			}
			if strings.Contains(string(body), secret) || strings.Contains(string(body), strings.ReplaceAll(secret, "\\", "\\\\")) {
				t.Fatal("credential exposed by native handler")
			}
			if c.want != "" && !strings.Contains(string(body), c.want) {
				t.Fatalf("missing expected result %q", c.want)
			}
			if c.name == "highlights" {
				var result types.ActionResult
				if json.Unmarshal(body, &result) != nil || !strings.Contains(result.Result, "Second passage") || !strings.Contains(result.Result, "Description fallback") || strings.Contains(result.Result, "unused description") {
					t.Fatal("native passages/fallback contract failed")
				}
				urls, ok := result.Metadata["urls"].([]any)
				if !ok || len(urls) != 2 || urls[0] != "https://example.org/one" || urls[1] != "https://example.org/two" {
					t.Fatal("native URL metadata lost")
				}
			}
		})
	}
	response, err := client.Get(endpoint + "/api/agent/config/metadata")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"value":"duckduckgo"`)) || !bytes.Contains(body, []byte(`"value":"context"`)) || !bytes.Contains(body, []byte(`"defaultValue":"duckduckgo"`)) || bytes.Contains(body, []byte(secret)) {
		t.Fatal("provider metadata/default or credential boundary failed")
	}
}
