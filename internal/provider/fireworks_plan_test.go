package provider

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fireworksTestUsers = `{"users":[{"name":"accounts/acct-one/users/user-one"}]}`
	fireworksTestMonth = `"monthly":{"startTime":"2026-12-01T00:00:00Z","endTime":"2026-12-31T00:00:00Z","usedPercent":42.5}`
)

// fireworksFake answers as Fireworks' API does for one key.
type fireworksFake struct {
	mu           sync.Mutex
	email, users string
	usage        string
	status       int                               // nexusPlanUsage's, 200 when 0
	fail         error                             // nexusPlanUsage doesn't answer
	reply        func(*http.Request) (int, string) // to any other path
	asked        []string
}

func (f *fireworksFake) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fireworksFake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := httptest.NewRecorder()
	if r.URL.Host != "api.fireworks.ai" {
		w.WriteHeader(http.StatusNotFound)
		return w.Result(), nil
	}
	f.asked = append(f.asked, r.URL.Path)
	switch r.URL.Path {
	case "/verifyApiKey":
		w.Header().Set("x-fireworks-account-id", "accounts/acct-one")
		if f.email != "" {
			w.Header().Set("x-fireworks-developer-email", f.email)
		}
	case "/v1/accounts/acct-one/users":
		if q := r.URL.Query(); q.Get("filter") != `email="`+f.email+`"` {
			w.WriteHeader(http.StatusBadRequest)
		}
		io.WriteString(w, f.users)
	case "/v1/accounts/acct-one/users/user-one/nexusPlanUsage":
		if f.fail != nil {
			return nil, f.fail
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			io.WriteString(w, `{"error":{"message":"person@example.com user-one of acct-one"}}`)
			break
		}
		io.WriteString(w, f.usage)
	default:
		status, body := http.StatusNotFound, ""
		if f.reply != nil {
			status, body = f.reply(r)
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
	return w.Result(), nil
}

// fireworksOn saves a Fireworks provider whose key f answers.
func fireworksOn(t *testing.T, f *fireworksFake) Provider {
	t.Helper()
	keyLimitsHome(t)
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = f
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	p := Provider{ID: "fw", Name: "Fireworks", Key: "fw-" + t.Name(), Chat: "https://api.fireworks.ai/inference/v1", Models: []string{"m"}}
	if err := Save(p); err != nil {
		t.Fatal(err)
	}
	return p
}

func fireworksCards(t *testing.T) []SubscriptionQuota {
	t.Helper()
	ForgetPlanQuotas()
	var out []SubscriptionQuota
	for _, q := range Quotas(context.Background()) {
		if q.Provider == "fw" {
			out = append(out, q)
		}
	}
	return out
}

func TestFireworksPlan(t *testing.T) {
	const me = "person@example.com"
	const day = 24 * time.Hour
	short := func(end string) string {
		return `"rollingWindow":{"startTime":"2026-12-30T00:00:00Z","endTime":"` + end + `","usedPercent":100}`
	}
	month := QuotaWindow{Name: "Month", Used: 42.5, Span: 30 * day}
	for name, c := range map[string]struct {
		fake *fireworksFake
		want []QuotaWindow
	}{
		"month": {&fireworksFake{email: me, users: fireworksTestUsers, usage: `{` + fireworksTestMonth + `,"overageStatus":"OVERAGE_STATUS_DISABLED"}`},
			[]QuotaWindow{month}},
		"both": {&fireworksFake{email: me, users: fireworksTestUsers, usage: `{` + fireworksTestMonth + `,` + short("2026-12-30T05:00:00Z") + `}`},
			[]QuotaWindow{{Name: "5 hours", Used: 100, Span: 5 * time.Hour}, month}},
		"another short window": {&fireworksFake{email: me, users: fireworksTestUsers, usage: `{` + short("2026-12-30T02:00:00Z") + `}`},
			[]QuotaWindow{{Name: "2 hours", Used: 100, Span: 2 * time.Hour}}},
		"a trial's month": {&fireworksFake{email: me, users: fireworksTestUsers, usage: `{"monthly":{"startTime":"2026-12-24T00:00:00Z","endTime":"2026-12-31T00:00:00Z","usedPercent":0},"rollingWindow":null}`},
			[]QuotaWindow{{Name: "Month", Span: 7 * day}}},
		"no start":          {&fireworksFake{email: me, users: fireworksTestUsers, usage: `{"monthly":{"endTime":"2026-12-31T00:00:00Z","usedPercent":1}}`}, []QuotaWindow{{Name: "Month", Used: 1}}},
		"nothing told":      {&fireworksFake{email: me, users: fireworksTestUsers, usage: `{"monthly":{}}`}, nil},
		"no plan, 403":      {&fireworksFake{email: me, users: fireworksTestUsers, status: 403}, nil},
		"no plan, 404":      {&fireworksFake{email: me, users: fireworksTestUsers, status: 404}, nil},
		"a service account": {&fireworksFake{}, nil},
		"no user":           {&fireworksFake{email: me, users: `{}`}, nil},
		"two users":         {&fireworksFake{email: me, users: `{"users":[{"name":"accounts/acct-one/users/user-one"},{"name":"accounts/acct-one/users/user-two"}]}`, usage: `{` + fireworksTestMonth + `}`}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := c.fake
			p := fireworksOn(t, f)
			cards := fireworksCards(t)
			if len(c.want) == 0 {
				if ws, err := nexusKeyWindows(context.Background(), p.Key); len(cards) != 0 || len(ws) != 0 || err != nil {
					t.Fatalf("cards %+v, windows %+v, error %v; want none", cards, ws, err)
				}
				return
			}
			if len(cards) != 1 || cards[0].Error != "" || len(cards[0].Windows) != len(c.want) {
				t.Fatalf("cards %+v; want one of %+v", cards, c.want)
			}
			for i, w := range cards[0].Windows {
				if want := c.want[i]; w.Name != want.Name || w.Used != want.Used || w.Span != want.Span || w.ResetsAt == nil || !w.Aside {
					t.Errorf("window %+v; want %+v, reset and aside", w, want)
				}
			}
			if a := keyAllowanceOf(p, cards[0].Windows, time.Now()); len(a) != 0 {
				t.Errorf("the plan's windows hold the key: %+v", a)
			}
		})
	}
}

// Whose a key is is asked once. A failure that passes keeps the card's
// windows, a refused key's card says so, and neither names anybody.
func TestFireworksPlanKept(t *testing.T) {
	f := &fireworksFake{email: "person@example.com", users: fireworksTestUsers, usage: `{` + fireworksTestMonth + `}`}
	p := fireworksOn(t, f)
	names := func(s string) bool {
		return strings.Contains(s, "person") || strings.Contains(s, "acct-one") || strings.Contains(s, "user-one")
	}
	if cards := fireworksCards(t); len(cards) != 1 {
		t.Fatalf("cards %+v; want the plan's", cards)
	}
	address := "https://api.fireworks.ai/v1/accounts/acct-one/users/user-one/nexusPlanUsage"
	for _, c := range []struct {
		status int
		fail   error
		kept   int
	}{{status: 429, kept: 1}, {status: 503, kept: 1}, {status: 401},
		{fail: &url.Error{Op: "Get", URL: address, Err: errors.New("connection refused")}, kept: 1}} {
		f.set(func() { f.status, f.fail = c.status, c.fail })
		if _, err := nexusKeyWindows(context.Background(), p.Key); err == nil || names(err.Error()) {
			t.Errorf("%+v: error %v; want one that names nobody", c, err)
		}
		cards := fireworksCards(t)
		if len(cards) != 1 || len(cards[0].Windows) != c.kept || names(cards[0].Error+cards[0].ReadError) {
			t.Errorf("%+v: cards %+v; want the card with %d windows, naming nobody", c, cards, c.kept)
		}
	}
	f.set(func() {
		if n := strings.Count(strings.Join(f.asked, " "), "verifyApiKey"); n != 1 {
			t.Errorf("whose the key is asked %d times; want once: %v", n, f.asked)
		}
	})
	filepath.WalkDir(os.Getenv("HOME"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(path); names(string(b)) {
				t.Errorf("%s names the key's user", path)
			}
		}
		return nil
	})
}

// What the user set for the provider is its card, and a key on no plan
// still takes a balance typed by hand.
func TestFireworksOwnCard(t *testing.T) {
	f := &fireworksFake{email: "person@example.com", users: fireworksTestUsers, usage: `{` + fireworksTestMonth + `}`}
	p := fireworksOn(t, f)
	if _, ok := planQuotaSourceOf(p); !ok || !p.TakesOwnBalance() {
		t.Errorf("plan read %v, takes a typed balance %v; want both", ok, p.TakesOwnBalance())
	}
	group, balance, typed := p, p, p
	group.QuotaGroups = []QuotaGroup{{Name: "Mine", URL: "https://api.fireworks.ai/mine", Used: "$used", Limit: "50"}}
	balance.BalanceURL, balance.BalancePath = "https://api.fireworks.ai/balance", "$left"
	typed.KeyOwnBalances = map[string]OwnBalance{keyID(p.Key): {USD: 5, At: time.Now()}}
	for name, p := range map[string]Provider{"a quota group": group, "a Balance URL": balance, "a typed balance": typed} {
		if _, ok := planQuotaSourceOf(p); ok || keyWindowsOfPlan(p) {
			t.Errorf("%s: the plan is read too", name)
		}
	}
	if !typed.TakesOwnBalance() || balance.TakesOwnBalance() {
		t.Error("who takes a typed balance changed")
	}
}
