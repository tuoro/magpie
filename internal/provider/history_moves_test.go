package provider

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/testenv"
)

const (
	histK1 = "relay-key-1"
	histK2 = "relay-key-2"
	histK3 = "relay-key-3"
)

type histCards map[string]float64

func histKey(name, value string) KeyAccount { return KeyAccount{Name: name, Key: value} }

func histHome(t *testing.T) {
	t.Helper()
	testenv.SetHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func histOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func historyProvider(id string, ks ...KeyAccount) Provider {
	return Provider{ID: id, Name: "Relay", Chat: "https://relay.example/v1", Key: ks[0].Key, KeyName: ks[0].Name, Keys: append([]KeyAccount(nil), ks[1:]...)}
}

func writeHistory(t *testing.T, by map[string]histCards) {
	t.Helper()
	t0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
	q, m, b := quotaHist{}, map[string][]QuotaMiss{}, balanceHist{}
	for id, cs := range by {
		for name, v := range cs {
			k := quotaHistKey(id, name)
			q[k] = map[string][]QuotaPoint{"5 hours": {{At: t0, Left: v}}}
			m[k] = []QuotaMiss{{From: t0, To: t0.Add(time.Minute), Why: strconv.FormatFloat(v, 'f', -1, 64)}}
			b[k] = []BalancePoint{{At: t0, Amount: v}}
			b[k+"|$"] = []BalancePoint{{At: t0, Amount: v + 100}}
		}
	}
	quotaHistMu.Lock()
	writeQuotaHist(q)
	quotaHistMu.Unlock()
	balanceHistMu.Lock()
	writeBalanceHist(b)
	balanceHistMu.Unlock()
	raw, err := json.Marshal(m)
	histOK(t, err)
	histOK(t, os.WriteFile(quotaMissesPath(), raw, 0o600))
}

func readHistJSON[V any](t *testing.T, path string) V {
	t.Helper()
	var v V
	raw, err := os.ReadFile(path)
	histOK(t, err)
	histOK(t, json.Unmarshal(raw, &v))
	return v
}

func readCards(t *testing.T, id string) histCards {
	t.Helper()
	q := readHistJSON[quotaHist](t, quotaHistPath())
	m := readHistJSON[map[string][]QuotaMiss](t, quotaMissesPath())
	b := readHistJSON[balanceHist](t, balanceHistPath())
	prefix := id + "|"
	bases := map[string]bool{}
	for k := range maps.Keys(q) {
		bases[strings.TrimSuffix(k, "|$")] = true
	}
	for k := range maps.Keys(m) {
		bases[strings.TrimSuffix(k, "|$")] = true
	}
	for k := range maps.Keys(b) {
		bases[strings.TrimSuffix(k, "|$")] = true
	}
	out := histCards{}
	for base := range bases {
		if !strings.HasPrefix(base, prefix) {
			continue
		}
		qp, mp, bp, bs := q[base]["5 hours"], m[base], b[base], b[base+"|$"]
		if len(qp) != 1 || len(mp) != 1 || len(bp) != 1 || len(bs) != 1 {
			t.Fatalf("%s: incomplete lines: quota=%v misses=%v balance=%v sign=%v", base, qp, mp, bp, bs)
		}
		v := qp[0].Left
		mv, err := strconv.ParseFloat(mp[0].Why, 64)
		if err != nil || mv != v || bp[0].Amount != v || bs[0].Amount != v+100 {
			t.Fatalf("%s: lines disagree: quota=%v misses=%v balance=%v sign=%v", base, v, mp[0].Why, bp[0].Amount, bs[0].Amount)
		}
		out[strings.TrimPrefix(base, prefix)] = v
	}
	return out
}

func saveKeys(ks ...KeyAccount) func() error {
	return func() error { return Save(historyProvider("relay", ks...)) }
}

func TestKeyHistoryMoves(t *testing.T) {
	one := historyProvider("relay", histKey("A", histK1))
	two := historyProvider("relay", histKey("A", histK1), histKey("B", histK2))
	token := one
	token.BalanceURL, token.BalanceToken = "https://relay.example/v1/balance", "account-token"
	zen := historyProvider("zen", histKey("A", histK1))
	zen.Chat = "https://opencode.ai/zen/v1"
	auth := one
	auth.KeyBalanceAuth = map[string]KeyBalanceAuth{keyID(histK1): {Token: "key-token"}}

	type moveCase struct {
		name, id  string
		before    Provider
		had, want histCards
		act       func() error
	}
	cases := []moveCase{
		{"add second key", "", one, histCards{"": 1}, histCards{"a": 1}, func() error { return AddKey("relay", "B", histK2, "") }},
		{"add several keys", "", one, histCards{"": 1}, histCards{"a": 1}, saveKeys(histKey("A", histK1), histKey("B", histK2), histKey("C", histK3))},
		{"rename first key", "", two, histCards{"a": 1, "b": 2}, histCards{"b": 2, "c": 1}, func() error { return RenameKey("relay", keyID(histK1), "C") }},
		{"swap key names", "", two, histCards{"a": 1, "b": 2}, histCards{"a": 2, "b": 1}, saveKeys(histKey("B", histK1), histKey("A", histK2))},
		{"delete first key", "", two, histCards{"a": 1, "b": 2}, histCards{"a": 1, "": 2}, func() error { return RemoveKey("relay", keyID(histK1)) }},
		{"delete second key", "", two, histCards{"a": 1, "b": 2}, histCards{"b": 2, "": 1}, func() error { return RemoveKey("relay", keyID(histK2)) }},
		{"turn off first key with old empty-name line", "", two, histCards{"": 1, "a": 2, "b": 3}, histCards{"a": 2, "": 3}, func() error { return SetKeyOn("relay", keyID(histK1), false) }},
		{"replace old line under target name", "", two, histCards{"a": 1, "b": 2, "c": 3}, histCards{"b": 2, "c": 1}, func() error { return RenameKey("relay", keyID(histK1), "C") }},
		{"two keys sharing a name do not move", "", historyProvider("relay", histKey("A", histK1), histKey("A", histK2)), histCards{"a": 1, "b": 2}, histCards{"a": 1, "b": 2}, saveKeys(histKey("B", histK1), histKey("B", histK2))},
		{"token balance provider does not move", "", token, histCards{"": 1}, histCards{"": 1}, func() error { return AddKey("relay", "B", histK2, "") }},
		{"openCodeZen balance provider does not move", "zen", zen, histCards{"": 1}, histCards{"": 1}, func() error { return AddKey("zen", "B", histK2, "") }},
		{"key balance auth provider does not move", "", auth, histCards{"": 1}, histCards{"": 1}, func() error { return AddKey("relay", "B", histK2, "") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			histHome(t)
			id := tc.id
			if id == "" {
				id = "relay"
			}
			histOK(t, Save(tc.before))
			writeHistory(t, map[string]histCards{id: tc.had})
			histOK(t, tc.act())
			if got := readCards(t, id); !maps.Equal(got, tc.want) {
				t.Errorf("history = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUnchangedKeyNamesDoNotTouchHistoryFiles(t *testing.T) {
	histHome(t)
	histOK(t, Save(historyProvider("relay", histKey("A", histK1), histKey("B", histK2))))
	writeHistory(t, map[string]histCards{"relay": {"a": 1, "b": 2}})
	paths := []string{quotaHistPath(), quotaMissesPath(), balanceHistPath()}
	oldRead := readQuotaHist
	reads := 0
	readQuotaHist = func() quotaHist { reads++; return oldRead() }
	t.Cleanup(func() { readQuotaHist = oldRead })
	for _, path := range paths {
		histOK(t, os.WriteFile(path, []byte("{not history"), 0o600))
	}
	got, err := Find("relay")
	histOK(t, err)
	got.Name = "Renamed Relay"
	histOK(t, Save(*got))
	if reads != 0 {
		t.Errorf("quota-history.json read %d times on a save with the same key names", reads)
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		histOK(t, err)
		if string(raw) != "{not history" {
			t.Errorf("%s changed on a save with the same key names", filepath.Base(path))
		}
		if bad, _ := filepath.Glob(path + ".bad-*"); len(bad) != 0 {
			t.Errorf("%s was touched and kept aside: %v", filepath.Base(path), bad)
		}
	}
}

func TestPendingReadingsMoveWithKeyName(t *testing.T) {
	histHome(t)
	quotaHistWindow(t, time.Hour)
	histOK(t, Save(historyProvider("relay", histKey("A", histK1))))
	t0 := time.Now().UTC().Truncate(time.Minute)
	reset := t0.Add(5 * time.Hour)
	noteQuotaHistory([]SubscriptionQuota{{Provider: "relay", Name: "Relay", Windows: []QuotaWindow{{Name: "5 hours", Used: 10, ResetsAt: &reset}}}}, t0)
	if _, err := os.Stat(quotaHistPath()); !os.IsNotExist(err) {
		t.Fatalf("quota history written before the move: %v", err)
	}
	balanceHistMu.Lock()
	writeBalanceHist(balanceHist{"relay|": {{At: t0, Amount: 1}}, "relay||$": {{At: t0, Amount: 2}}})
	if !balanceHistOurs.keep(balanceHistPath(), balanceHist{"relay|": {{At: t0, Amount: 90}}, "relay||$": {{At: t0, Amount: 190}}}) {
		balanceHistMu.Unlock()
		t.Fatal("balance history could not be kept in memory")
	}
	balanceHistMu.Unlock()
	quotaHistMu.Lock()
	heldQuotaMisses()["relay|"] = []QuotaMiss{{From: t0, To: t0.Add(time.Minute), Why: "90"}}
	quotaHistLater(quotaHistPath()).misses = true
	quotaHistMu.Unlock()
	histOK(t, AddKey("relay", "B", histK2, ""))
	if got, want := readCards(t, "relay"), (histCards{"a": 90}); !maps.Equal(got, want) {
		t.Errorf("history = %v, want %v", got, want)
	}
}

func TestRenameProviderMovesHistoryPrefix(t *testing.T) {
	histHome(t)
	histOK(t, Save(historyProvider("relay", histKey("A", histK1), histKey("B", histK2))))
	writeHistory(t, map[string]histCards{
		"relay":   {"": 1, "a": 2, "b": 3},
		"renamed": {"": 7, "a": 9, "b": 8},
	})
	histOK(t, Rename("relay", "renamed"))
	if got := readCards(t, "relay"); len(got) != 0 {
		t.Errorf("old provider history = %v", got)
	}
	if got, want := readCards(t, "renamed"), (histCards{"": 1, "a": 2, "b": 3}); !maps.Equal(got, want) {
		t.Errorf("renamed history = %v, want %v", got, want)
	}
}

func TestRestoreMovesKeyHistory(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func() error
	}{
		{"restore", func() error {
			_, _, err := Restore([]Provider{historyProvider("relay", histKey("B", histK2))})
			return err
		}},
		{"mirror", func() error { return Mirror([]Provider{historyProvider("relay", histKey("B", histK2))}, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			histHome(t)
			histOK(t, Save(historyProvider("relay", histKey("A", histK1), histKey("B", histK2))))
			writeHistory(t, map[string]histCards{"relay": {"a": 1, "b": 2}})
			histOK(t, tc.act())
			if got, want := readCards(t, "relay"), (histCards{"a": 1, "": 2}); !maps.Equal(got, want) {
				t.Errorf("history = %v, want %v", got, want)
			}
		})
	}
}
