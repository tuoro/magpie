package provider

import (
	"maps"
	"strings"
)

// moveCardHistories moves the kept lines of keys whose cards changed names
// after providers.json was written. A provider whose balance is one account
// card for all its keys names no card by a key, so moving its lines by key
// would move the account's line.
func moveCardHistories(was, now []Provider) {
	moves := map[string]string{}
	for _, p := range now {
		before, ok := find(was, p.ID)
		if !ok || wholeProviderBalance(before) || wholeProviderBalance(p) {
			continue
		}
		cardMoves(moves, before, p)
	}
	if len(moves) == 0 {
		return
	}
	moveHistories(func(k string) (string, bool) {
		to, ok := moves[k]
		return to, ok
	})
}

// cardMoves adds to moves the kept lines of was's keys whose cards p names
// another way. A name two keys go by, before or after, is nobody's: left.
func cardMoves(moves map[string]string, was, p Provider) {
	names := func(p Provider) (map[string]string, map[string]int) {
		byKey, count := map[string]string{}, map[string]int{}
		for _, ck := range cardKeys(p) {
			hist := quotaHistKey(p.ID, ck.user)
			byKey[ck.key] = hist
			count[hist]++
		}
		return byKey, count
	}
	before, beforeCount := names(was)
	after, afterCount := names(p)
	for key, from := range before {
		to, ok := after[key]
		if !ok || from == to || beforeCount[from] != 1 || afterCount[to] != 1 {
			continue
		}
		moves[from] = to
	}
}

// wholeProviderBalance is whether p's balance card is the provider's one
// account card, so a key's name does not name its history.
func wholeProviderBalance(p Provider) bool {
	if src, ok := balanceSourceOf(p); ok && src.token != "" {
		return true
	}
	return openCodeZen(p) || hasKeyBalanceAuth(p)
}

// moveLines moves the lines to selects; a target belongs to one key only
// (cardMoves leaves shared names out and a provider rename is one-to-one),
// so a line already under a target is replaced, never merged.
func moveLines[V any](h map[string]V, to func(string) (string, bool)) bool {
	moved := map[string]V{}
	for k, v := range h {
		if t, ok := to(k); ok {
			delete(h, k)
			moved[t] = v
		}
	}
	maps.Copy(h, moved)
	return len(moved) > 0
}

// moveHistories moves kept lines in the three history files, writing only
// files that changed. Quota history is written at once: providers.json
// already has the new names.
func moveHistories(to func(string) (string, bool)) {
	quotaHistMu.Lock()
	h := heldQuotaHist()
	moved := moveLines(h, to)
	if moved {
		keepQuotaHist(h)
	}
	misses := heldQuotaMisses()
	if moveLines(misses, to) {
		quotaHistLater(quotaHistPath()).misses = true
		moved = true
	}
	if moved {
		flushQuotaHistLocked()
	}
	quotaHistMu.Unlock()

	balanceHistMu.Lock()
	bh := readBalanceHist()
	if moveLines(bh, balanceHistKeyTo(to)) {
		writeBalanceHist(bh)
	}
	balanceHistMu.Unlock()
}

func balanceHistKeyTo(to func(string) (string, bool)) func(string) (string, bool) {
	return func(k string) (string, bool) {
		if t, ok := to(k); ok {
			return t, true
		}
		i := strings.LastIndexByte(k, '|')
		if i < 0 {
			return "", false
		}
		if t, ok := to(k[:i]); ok {
			return t + "|" + k[i+1:], true
		}
		return "", false
	}
}

// moveRenamedHistories moves every line of a provider to its new id.
func moveRenamedHistories(from, to string) {
	prefix := from + "|"
	moveHistories(func(k string) (string, bool) {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			return "", false
		}
		return to + "|" + rest, true
	})
}
