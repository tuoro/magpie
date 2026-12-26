package provider

// A Fireworks Nexus plan's allowance: the month's, and the short window's
// once it has been used, told to the plan's key as Fireworks' own Nexus CLI
// asks for it (credit-standing.mjs in fw-ai-external/nexus-cli).
// Fireworks' pay-as-you-go keys are on the same host; their wallet is read
// by balance.go.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const fireworksAPI = "https://api.fireworks.ai"

// fireworksOwner is whose a Fireworks key is: an account, and the user in
// it, "" for a service account's key.
type fireworksOwner struct{ account, user string }

// fireworksOwners: whose each key is, by its hash; that doesn't change, so
// it is asked once. Both ids can hold the start of the user's email: they
// stay in memory, and out of errors.
var fireworksOwners sync.Map

// fireworksOwnerOf asks whose key is: its account and the email it was
// made with, then the account's user of that email.
func fireworksOwnerOf(ctx context.Context, key string) (fireworksOwner, error) {
	h := sha256.Sum256([]byte(key))
	if o, ok := fireworksOwners.Load(h); ok {
		return o.(fireworksOwner), nil
	}
	head, _, status, err := fireworksGet(ctx, key, "/verifyApiKey")
	if err != nil {
		return fireworksOwner{}, err
	}
	o := fireworksOwner{account: strings.TrimPrefix(head.Get("x-fireworks-account-id"), "accounts/")}
	if status != http.StatusOK || o.account == "" {
		return fireworksOwner{}, fireworksRefused(status)
	}
	if email := head.Get("x-fireworks-developer-email"); email != "" {
		q := url.Values{"filter": {"email=" + strconv.Quote(email)}, "pageSize": {"2"}}
		_, b, status, err := fireworksGet(ctx, key, "/v1/accounts/"+url.PathEscape(o.account)+"/users?"+q.Encode())
		if err != nil {
			return fireworksOwner{}, err
		}
		var r struct{ Users []struct{ Name string } }
		if !fireworksDenied(status) && (status != http.StatusOK || json.Unmarshal(b, &r) != nil) {
			return fireworksOwner{}, fireworksRefused(status)
		}
		// two users of one email: neither is known to be the key's
		if len(r.Users) == 1 {
			if user, ok := strings.CutPrefix(r.Users[0].Name, "accounts/"+o.account+"/users/"); ok {
				o.user = user
			}
		}
	}
	fireworksOwners.Store(h, o)
	return o, nil
}

// fireworksGet asks Fireworks' API for path with key. Its error is without
// the URL, which names the account and may hold the email.
func fireworksGet(ctx context.Context, key, path string) (http.Header, []byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fireworksAPI+path, nil)
	if err != nil {
		return nil, nil, 0, errors.New("fireworks: not an address")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	res, err := Keyed(http.DefaultClient).Do(req)
	for ue := (*url.Error)(nil); errors.As(err, &ue); {
		err = ue.Err
	}
	if err != nil {
		return nil, nil, 0, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.Header, b, res.StatusCode, err
}

// fireworksDenied says a status is Fireworks' "not for this key", rather
// than a failure that passes.
func fireworksDenied(status int) bool {
	return status == http.StatusForbidden || status == http.StatusNotFound
}

// fireworksRefused is a reply that told nothing, without its words, which
// name the account.
func fireworksRefused(status int) error {
	if status == http.StatusOK {
		return errors.New("fireworks: a reply that can't be read")
	}
	return fmt.Errorf("fireworks: HTTP %d", status)
}

// fireworksTier is the plan a key was last told of; the lock has the plan
// card and the balance card, read at once, ask once.
type fireworksTier struct {
	sync.Mutex
	tier string
	at   time.Time // zero until told
}

var fireworksPlans sync.Map

// fireworksPlan is the tier of the Nexus plan in force on key's account
// ("Pro"), "" when it has none; ok is false until a plan has been read.
func fireworksPlan(ctx context.Context, key, account string) (tier string, ok bool) {
	v, _ := fireworksPlans.LoadOrStore(sha256.Sum256([]byte(key)), new(fireworksTier))
	c := v.(*fireworksTier)
	c.Lock()
	defer c.Unlock()
	if time.Since(c.at) > 10*time.Minute {
		if tier, ok := askNexusPlan(ctx, key, account); ok {
			c.tier, c.at = tier, time.Now()
		}
	}
	return c.tier, !c.at.IsZero()
}

// askNexusPlan asks which Nexus plan is in force: an ACTIVE or CANCELING
// one at once, else the first one not ENDED; no plan is ("", true).
func askNexusPlan(ctx context.Context, key, account string) (string, bool) {
	var r struct {
		NexusPlans []struct{ Tier, State string }
	}
	if err := fireworksRead(ctx, key, "/v1/accounts/"+url.PathEscape(account)+"/nexusPlans", &r); err != nil {
		return "", false
	}
	tier, found := "", false
	for _, p := range r.NexusPlans {
		if p.State == "ACTIVE" || p.State == "CANCELING" {
			tier, found = p.Tier, true
			break
		}
		if !found && p.State != "ENDED" {
			tier, found = p.Tier, true
		}
	}
	return nexusTierName(tier), !found || tier != ""
}

func nexusTierName(tier string) string {
	tier = strings.TrimSpace(tier)
	if tier == "" {
		return ""
	}
	return strings.ToUpper(tier[:1]) + strings.ToLower(tier[1:])
}

// fireworksBalanceKey says p's keys may have a Fireworks wallet to read.
// It does not use planQuotaSourceOf: a typed balance on one key must not
// hide the wallet of another key.
func fireworksBalanceKey(p Provider) bool {
	if p.Account != nil || p.Key == "" || strings.TrimSpace(p.BalanceURL) != "" || hasQuotaGroups(p) {
		return false
	}
	return slices.ContainsFunc([]string{p.Chat, p.Anthropic, p.Responses}, func(base string) bool {
		return hostOf(base) == "api.fireworks.ai"
	})
}

// fireworksRead reads path's reply into v; errNoBalance when Fireworks
// says it is not for this key.
func fireworksRead(ctx context.Context, key, path string, v any) error {
	_, b, status, err := fireworksGet(ctx, key, path)
	switch {
	case err != nil:
		return err
	case fireworksDenied(status):
		return errNoBalance
	case status != http.StatusOK || json.Unmarshal(b, v) != nil:
		return fireworksRefused(status)
	}
	return nil
}

// fireworksWallet is what is left in the account's own wallet. A personal
// wallet that can't be read is an error to keep the last reading; an
// organization's wallet and a 403 or 404 are errNoBalance.
func fireworksWallet(ctx context.Context, key, account string) (string, error) {
	var a struct {
		Organization string
	}
	if err := fireworksRead(ctx, key, "/v1/accounts/"+url.PathEscape(account), &a); err != nil {
		return "", err
	}
	if a.Organization != "" {
		return "", errNoBalance
	}
	var r struct {
		Money *struct {
			CurrencyCode string
			Units        int64 `json:",string"`
			Nanos        int32
		}
	}
	if err := fireworksRead(ctx, key, "/v1/accounts/"+url.PathEscape(account)+"/balance", &r); err != nil {
		return "", err
	}
	if r.Money == nil {
		return "", fireworksRefused(http.StatusOK)
	}
	return money(currencySign(r.Money.CurrencyCode), float64(r.Money.Units)+float64(r.Money.Nanos)/1e9), nil
}

// fireworksBalance is the pay-as-you-go wallet read by balanceReadMain.
// A plan, an organization's wallet, a typed balance, or a plan not read
// yet is errNoBalance; a failed wallet read keeps its error.
func fireworksBalance(ctx context.Context, p Provider) (string, error) {
	if _, typed := p.KeyOwnBalance(keyID(p.Key)); typed {
		return "", errNoBalance
	}
	o, err := fireworksOwnerOf(ctx, p.Key)
	if err != nil {
		return "", errNoBalance
	}
	tier, ok := fireworksPlan(ctx, p.Key, o.account)
	if !ok || tier != "" {
		return "", errNoBalance
	}
	return fireworksWallet(ctx, p.Key, o.account)
}

// nexusKeyWindows is the allowance of the Nexus plan key is on; none for a
// key on no plan.
func nexusKeyWindows(ctx context.Context, key string) (plan string, ws []QuotaWindow, err error) {
	o, err := fireworksOwnerOf(ctx, key)
	if err != nil || o.user == "" {
		return "", nil, err
	}
	_, b, status, err := fireworksGet(ctx, key, "/v1/accounts/"+url.PathEscape(o.account)+"/users/"+url.PathEscape(o.user)+"/nexusPlanUsage")
	switch {
	case err != nil:
		return "", nil, err
	case fireworksDenied(status):
		return "", nil, nil
	case status != http.StatusOK:
		return "", nil, fireworksRefused(status)
	}
	ws, overage, err := readNexusPlan(b)
	if err != nil || len(ws) == 0 {
		return "", nil, err
	}
	display := ""
	switch overage {
	case "OVERAGE_STATUS_DISABLED":
		display = "Off"
	case "OVERAGE_STATUS_ACTIVE":
		display = "On"
		if left, err := fireworksWallet(ctx, key, o.account); err == nil {
			display = left
		}
	}
	if display != "" {
		ws = append(ws, QuotaWindow{Name: "Extra usage", Display: display, Text: true, Aside: true})
	}
	plan, _ = fireworksPlan(ctx, key, o.account)
	return plan, ws, nil
}

// readNexusPlan reads
//
//	{"monthly":{"startTime":"2026-12-01T00:00:00Z","endTime":"2026-12-31T00:00:00Z","usedPercent":42.5},
//	 "rollingWindow":{"startTime":…,"endTime":…,"usedPercent":2.4},"overageStatus":…}
//
// rollingWindow isn't there until something is used in it. A window never
// holds the key (Aside): used up, it pauses the turns Fireworks' own models
// serve (docs.fireworks.ai/nexus/plans), while Nexus Auto still reaches
// Claude and GPT with the user's own keys, which may be set up on the
// account, where magpie can't see them. A request refused for it rests the
// key as any refusal does.
func readNexusPlan(b []byte) ([]QuotaWindow, string, error) {
	type window struct {
		StartTime, EndTime time.Time
		UsedPercent        *float64
	}
	var r struct {
		Monthly, RollingWindow window
		OverageStatus          string `json:"overageStatus"`
	}
	if json.Unmarshal(b, &r) != nil {
		return nil, "", fireworksRefused(http.StatusOK)
	}
	var ws []QuotaWindow
	add := func(name string, w window) {
		if w.UsedPercent == nil {
			return
		}
		q := QuotaWindow{Name: name, Used: *w.UsedPercent, Aside: true}
		if !w.EndTime.IsZero() {
			q.ResetsAt = &w.EndTime
			if !w.StartTime.IsZero() {
				q.Span = w.EndTime.Sub(w.StartTime)
			}
		}
		if name == "" {
			q.Name = quotaDurationName(int64(q.Span / time.Second))
		}
		ws = append(ws, q)
	}
	add("", r.RollingWindow)
	add("Month", r.Monthly)
	return ws, r.OverageStatus, nil
}
