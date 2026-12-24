package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/testenv"
)

const fireworksPermissionError = `{"error":{"object":"error","type":"permission_error","code":"FORBIDDEN","message":"You do not have permission to make this request."}}`

func fireworksJSON(path string) string {
	switch {
	case strings.HasSuffix(path, "/messages"):
		return `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"fw"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	case strings.HasSuffix(path, "/responses"):
		return `{"id":"resp_1","object":"response","created_at":0,"status":"completed","model":"m","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"fw","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
	}
	return `{"id":"chat_1","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"fw"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
}

func TestFireworksSpot403(t *testing.T) {
	for _, c := range []struct {
		name, model, tier, alias string
		proto                    provider.Protocol
		path                     string
		extra                    map[string]string
		off                      bool
	}{
		{"spot model", "m-spot", "", "", provider.Chat, "/v1/chat/completions", nil, false},
		{"listed spot model", "cheap", "", "m-spot", provider.Chat, "/v1/chat/completions", nil, false},
		{"spot tier chat", "m", "spot", "", provider.Chat, "/v1/chat/completions", nil, true},
		{"spot tier responses", "m", "spot", "", provider.Responses, "/v1/responses", nil, true},
		{"spot tier messages", "m", "spot", "", provider.Anthropic, "/v1/messages", nil, true},
		{"extra body spot", "m", "", "", provider.Chat, "/v1/chat/completions", map[string]string{"service_tier": "spot"}, true},
		{"forced extra body spot", "m", "priority", "", provider.Chat, "/v1/chat/completions", map[string]string{"!service_tier": "spot"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fresh(t)
			var mu sync.Mutex
			fwHits, backupHits := 0, 0
			fw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				var q struct {
					Model       string `json:"model"`
					ServiceTier string `json:"service_tier"`
				}
				json.Unmarshal(b, &q)
				mu.Lock()
				fwHits++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(strings.ToLower(q.Model), "-spot") || q.ServiceTier == "spot" {
					w.WriteHeader(http.StatusForbidden)
					io.WriteString(w, fireworksPermissionError)
					return
				}
				io.WriteString(w, fireworksJSON(r.URL.Path))
			}))
			t.Cleanup(fw.Close)
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				backupHits++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, fireworksJSON(r.URL.Path))
			}))
			t.Cleanup(backup.Close)
			proxy, _ := testenv.VendorProxy(t, false, map[string]string{
				"api.fireworks.ai:80": strings.TrimPrefix(fw.URL, "http://"),
			})
			extra := provider.ExtraBody{}
			for k, v := range c.extra {
				extra[k] = json.RawMessage(`"` + v + `"`)
			}
			p := provider.Provider{
				ID: "fw", Name: "Fireworks", Key: "k1", Keys: []provider.KeyAccount{{Key: "k2"}},
				Chat:      "http://api.fireworks.ai/inference/v1",
				Responses: "http://api.fireworks.ai/inference/v1",
				Anthropic: "http://api.fireworks.ai/inference",
				Proxy:     proxy,
				Models:    []string{"m", "m-spot"},
				Fallback:  []string{"backup/m"},
				ExtraBody: extra,
			}
			if err := provider.Save(p); err != nil {
				t.Fatal(err)
			}
			if c.alias != "" {
				if _, _, err := provider.SetModelID("fw/"+c.alias, c.model); err != nil {
					t.Fatal(err)
				}
			}
			if err := provider.Save(provider.Provider{ID: "backup", Name: "Backup", Key: "b", Chat: backup.URL + "/v1", Models: []string{"m"}}); err != nil {
				t.Fatal(err)
			}
			s := New()
			body := fireworksRequest(c.proto, "fw/"+c.model, c.tier)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", c.path, strings.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			mu.Lock()
			seen, hits := fwHits, backupHits
			mu.Unlock()
			if hits != 1 || seen != 2 {
				t.Fatalf("fireworks %d, backup %d; want 2 and 1", seen, hits)
			}
			r := lastRoute(s)
			spots := 0
			for _, try := range r.Tries {
				if !strings.HasPrefix(try.ID, "fw") {
					continue
				}
				spots++
				if try.Rest == nil {
					t.Fatalf("fireworks try %+v has no rest", try)
				}
				if c.off {
					if try.Rest.By != "off" || try.Rest.Key != "" {
						t.Fatalf("tier spot rest %+v; want By off and no key", try.Rest)
					}
				} else {
					if try.Rest.By != "backoff" || !strings.HasSuffix(try.Rest.Key, "/"+c.model) || try.Rest.Failures != 1 {
						t.Fatalf("model spot rest %+v; want backoff on /%s once", try.Rest, c.model)
					}
				}
			}
			if spots != 2 {
				t.Fatalf("fireworks tries %d; want both keys", spots)
			}
			if c.extra != nil {
				return
			}
			// Both keys still serve the standard model after their Spot refusal.
			normal := fireworksRequest(c.proto, "fw/m", "")
			rec = httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", c.path, strings.NewReader(normal)))
			if rec.Code != http.StatusOK {
				t.Fatalf("standard model: %d %s", rec.Code, rec.Body)
			}
			mu.Lock()
			after, backupAfter := fwHits, backupHits
			mu.Unlock()
			if after != seen+1 || backupAfter != hits {
				t.Fatalf("standard model went to fw=%d backup=%d; want fw=%d backup=%d", after, backupAfter, seen+1, hits)
			}
		})
	}
}

func fireworksRequest(proto provider.Protocol, model, tier string) string {
	q := map[string]any{"model": model}
	switch proto {
	case provider.Responses:
		q["input"] = "hi"
	case provider.Anthropic:
		q["max_tokens"] = 16
		q["messages"] = []map[string]any{{"role": "user", "content": "hi"}}
	default:
		q["messages"] = []map[string]any{{"role": "user", "content": "hi"}}
	}
	if tier != "" {
		q["service_tier"] = tier
	}
	b, _ := json.Marshal(q)
	return string(b)
}

func TestFireworksSpot403Unchanged(t *testing.T) {
	for _, c := range []struct {
		name, host, model, tier string
		status                  int
		wantKey                 string
	}{
		{"other vendor", "api.other.test", "m-spot", "spot", http.StatusForbidden, "other"},
		{"fireworks no spot", "api.fireworks.ai", "m", "", http.StatusForbidden, "fw"},
		{"fireworks spot 401", "api.fireworks.ai", "m-spot", "", http.StatusUnauthorized, "fw"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fresh(t)
			fw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				io.WriteString(w, fireworksPermissionError)
			}))
			t.Cleanup(fw.Close)
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, fireworksJSON(r.URL.Path))
			}))
			t.Cleanup(backup.Close)
			proxy, _ := testenv.VendorProxy(t, false, map[string]string{
				c.host + ":80": strings.TrimPrefix(fw.URL, "http://"),
			})
			base := "http://" + c.host + "/inference/v1"
			pid := "fw"
			if c.wantKey == "other" {
				pid = "other"
			}
			if err := provider.Save(provider.Provider{ID: pid, Name: pid, Key: "k1", Chat: base, Proxy: proxy, Models: []string{"m", "m-spot"}, Fallback: []string{"backup/m"}}); err != nil {
				t.Fatal(err)
			}
			if err := provider.Save(provider.Provider{ID: "backup", Name: "Backup", Key: "b", Chat: backup.URL + "/v1", Models: []string{"m"}}); err != nil {
				t.Fatal(err)
			}
			s := New()
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fireworksRequest(provider.Chat, pid+"/"+c.model, c.tier))))
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			r := lastRoute(s)
			if len(r.Tries) < 2 || r.Tries[0].Rest == nil {
				t.Fatalf("tries %+v; want a rest before fallback", r.Tries)
			}
			if r.Tries[0].Rest.Key != c.wantKey {
				t.Fatalf("rest key %q; want %q (%+v)", r.Tries[0].Rest.Key, c.wantKey, r.Tries[0].Rest)
			}
		})
	}
}
