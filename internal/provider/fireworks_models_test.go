package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/catalog"
)

// nexusTestRow is a row as /v1/serverless/models gives it: named by the
// model's path, and with no tags on a Flex one.
func nexusTestRow(model, mode, more string) string {
	row := fmt.Sprintf(`{"id":"accounts/fireworks/models/%[1]s","name":"accounts/fireworks/models/%[1]s","display_name":"%[2]s","serverless_mode":"%[3]s","supports_image_input":true`,
		model, strings.ToUpper(model), mode)
	if mode != "standard" && mode != "priority" {
		row += `,"usage_identifier":"accounts/fireworks/routers/` + model + "-" + mode + `"`
	}
	return row + more + "}"
}

const (
	nexusCoding = `,"context_length":262144,"use_cases":["chat","coding"]`
	nexusFree   = `{"nexusPlans":[{"tier":"PRO","state":"ACTIVE","allowModelChoice":true}]}`
	nexusHeld   = `{"nexusPlans":[{"tier":"PRO","state":"ACTIVE"}]}`
	nexusGLM    = "accounts/fireworks/models/glm"
	nexusGLMs   = "accounts/fireworks/routers/glm-"
)

var (
	nexusList = `{"data":[` + strings.Join([]string{
		nexusTestRow("glm", "flex", ""),
		nexusTestRow("glm", "priority", nexusCoding+`,"usage_identifier":"`+nexusGLM+`"`),
		nexusTestRow("glm", "standard", nexusCoding),
		nexusTestRow("glm", "spot", nexusCoding),
		nexusTestRow("glm", "flex-spot", nexusCoding),
		nexusTestRow("glm", "ultrafast", nexusCoding),
		nexusTestRow("glm", "fast", nexusCoding),
		nexusTestRow("poet", "standard", `,"use_cases":["chat"]`),
		nexusTestRow("poet", "flex", ""),
	}, ",") + `]}`
	nexusAll = []string{"auto", nexusGLMs + "flex", nexusGLM, nexusGLMs + "ultrafast", nexusGLMs + "fast"}
)

// nexusAnswers is Fireworks answering each key with its plans, or a status
// in their place, and with list to all.
func nexusAnswers(plans map[string]string, list ...string) *fireworksFake {
	return &fireworksFake{email: "person@example.com", users: fireworksTestUsers, reply: func(r *http.Request) (int, string) {
		if r.URL.Path == "/v1/serverless/models" {
			n := 0
			fmt.Sscan(r.URL.Query().Get("pageToken"), &n)
			return http.StatusOK, list[n]
		}
		body, status := plans[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")], 0
		if fmt.Sscan(body, &status); status != 0 {
			return status, `{"error":{"message":"not for acct-one"}}`
		}
		return http.StatusOK, body
	}}
}

func nexusOn(t *testing.T, f *fireworksFake, keys ...string) Provider {
	t.Helper()
	fireworksOn(t, f)
	catalog.Reset()
	t.Cleanup(catalog.Reset)
	p, err := FromPreset("fireworks-nexus")
	if err != nil {
		t.Fatal(err)
	}
	p.ID, p.Key = "fireworks-nexus", keys[0]
	for _, k := range keys[1:] {
		p.Keys = append(p.Keys, KeyAccount{Key: k})
	}
	if err := Save(p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A Nexus key's list is what its plan lets it use: auto, and the coding
// models with their Ultra-fast, Fast and Flex modes when it may name one.
func TestNexusModels(t *testing.T) {
	for name, c := range map[string]struct {
		plans string
		free  bool
	}{
		"may choose":           {nexusFree, true},
		"held to auto":         {nexusHeld, false},
		"a team's, ending":     {`{"nexusPlans":[{"tier":"TEAMS","state":"CANCELING","allowModelChoice":true}]}`, true},
		"unpaid":               {`{"nexusPlans":[{"tier":"PRO","state":"PAST_DUE","allowModelChoice":true}]}`, false},
		"an old one before it": {`{"nexusPlans":[{"tier":"PRO","state":"ENDED"},{"tier":"PRO","state":"ACTIVE","allowModelChoice":true}]}`, true},
		"ended":                {`{"nexusPlans":[{"tier":"PRO","state":"ENDED","allowModelChoice":true}]}`, false},
		"enterprise":           {`{"nexusPlans":[{"tier":"ENTERPRISE","state":"ACTIVE"}]}`, true},
		"no plan":              {`{}`, true},
		"no plan, 403":         {`403`, true},
		"no plan, 404":         {`404`, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := nexusAnswers(map[string]string{"k": c.plans}, nexusList)
			p := nexusOn(t, f, "k")
			ms, err := p.Fetch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			want := nexusAll
			if !c.free {
				want = []string{"auto"}
			}
			if got := modelIDs(ms); !slices.Equal(got, want) {
				t.Fatalf("models %v; want %v", got, want)
			}
			if own := ownList(t.Context(), p); !slices.Equal(own, want) {
				t.Errorf("a new key's models %v; want %v", own, want)
			}
			if ms[0].Context != 1_048_575 || ms[0].Output != 131_072 || !ms[0].Images {
				t.Errorf("auto: %+v", ms[0])
			}
			var names []string
			for _, m := range ms[1:] {
				names = append(names, m.Name)
				if !m.Images {
					t.Errorf("%s takes no images", m.ID)
				}
			}
			if c.free && (!slices.Equal(names, []string{"GLM (Flex)", "GLM", "GLM (Ultra-fast)", "GLM (Fast)"}) || ms[2].Context != 262144) {
				t.Errorf("named %q, the second holding %d", names, ms[2].Context)
			}
		})
	}
}

// A list that couldn't be read whole changes nothing, and its error doesn't
// name the account. On a plan now held to auto the user's other picks are set
// aside, and are back when it may choose again.
func TestNexusModelsKept(t *testing.T) {
	plans := map[string]string{"k": nexusFree}
	list := []string{nexusList}
	f := nexusAnswers(plans)
	was := f.reply
	f.reply = func(r *http.Request) (int, string) {
		if r.URL.Path == "/v1/serverless/models" {
			return nexusAnswers(plans, list...).reply(r)
		}
		return was(r)
	}
	p := nexusOn(t, f, "k")
	p.Models = []string{"auto", nexusGLMs + "fast"}
	if err := Save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Fetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := func(token string) string {
		return strings.TrimSuffix(nexusList, "}") + `,"nextPageToken":"` + token + `"}`
	}
	for name, c := range map[string]struct {
		plans string
		list  []string
	}{
		"plan refused":    {"401", nil},
		"plan busy":       {"503", nil},
		"plan unreadable": {"<html>", nil},
		"list unreadable": {nexusFree, []string{"<html>"}},
		"half a list":     {nexusFree, []string{next("1"), "<html>"}},
		"no end":          {nexusFree, []string{next("0")}},
	} {
		f.set(func() { plans["k"], list = c.plans, c.list })
		if ms, err := p.Fetch(t.Context()); err == nil || strings.Contains(err.Error(), "acct-one") {
			t.Errorf("%s: %v, %v", name, modelIDs(ms), err)
		}
		if ms, _, _ := catalog.Live(p.ID); !slices.Equal(modelIDs(ms), nexusAll) {
			t.Errorf("%s: kept %v", name, modelIDs(ms))
		}
	}
	for _, c := range []struct {
		plans       string
		lists, pick []string
	}{{nexusHeld, []string{"auto"}, []string{"auto"}}, {nexusFree, nexusAll, p.Models}} {
		f.set(func() { plans["k"], list = c.plans, []string{nexusList} })
		if ms, err := p.Fetch(t.Context()); err != nil || !slices.Equal(modelIDs(ms), c.lists) {
			t.Errorf("listed %v, %v; want %v", modelIDs(ms), err, c.lists)
		}
		if q, err := Find(p.ID); err != nil || !slices.Equal(q.Models, c.pick) {
			t.Errorf("picked %v, %v; want %v", q.Models, err, c.pick)
		}
	}
}

// Every page is read, by either name of its token; a list with no tags at
// all is listed whole.
func TestNexusModelPages(t *testing.T) {
	p := nexusOn(t, nexusAnswers(map[string]string{"k": nexusFree},
		`{"data":[`+nexusTestRow("a", "standard", "")+`],"nextPageToken":"1"}`,
		`{"data":[`+nexusTestRow("b", "standard", "")+`],"next_page_token":"2"}`,
		`{"data":[`+nexusTestRow("a", "flex", "")+`],"nextPageToken":""}`), "k")
	ms, err := p.Fetch(t.Context())
	if want := []string{"auto", "accounts/fireworks/models/a", "accounts/fireworks/models/b", "accounts/fireworks/routers/a-flex"}; err != nil || !slices.Equal(modelIDs(ms), want) {
		t.Fatalf("%v, %v; want %v", modelIDs(ms), err, want)
	}
}

// Two keys on different plans: each model is asked for with the keys that
// may use it.
func TestNexusModelsTwoKeys(t *testing.T) {
	p := nexusOn(t, nexusAnswers(map[string]string{"held": nexusHeld, "free": nexusFree}, nexusList), "held", "free")
	ms, err := p.Fetch(t.Context())
	if err != nil || len(ms) != len(nexusAll) {
		t.Fatalf("%v, %v; want %v", modelIDs(ms), err, nexusAll)
	}
	for _, m := range ms {
		if held := slices.Contains(m.Keys, keyID("held")); held != (m.ID == "auto") || !slices.Contains(m.Keys, keyID("free")) {
			t.Errorf("%s is asked for with %v", m.ID, m.Keys)
		}
	}
}

// The user's own Models URL is asked, and a relay's address with the
// relay's key; neither tells Fireworks' API anything.
func TestNexusModelsElsewhere(t *testing.T) {
	for name, change := range map[string]func(*Provider){
		"a Models URL": func(p *Provider) { p.ModelsURL = "https://list.example.com/models" },
		"a relay":      func(p *Provider) { p.Chat, p.Responses, p.Anthropic = "https://relay.example.com/v1", "", "" },
		"half a relay": func(p *Provider) { p.Responses = "https://relay.example.com/v1" },
	} {
		t.Run(name, func(t *testing.T) {
			f := nexusAnswers(map[string]string{"k": nexusFree}, nexusList)
			p := nexusOn(t, f, "k")
			change(&p)
			p.Fetch(t.Context())
			for _, path := range f.asked {
				if strings.Contains(path, "acct-one") || path == "/verifyApiKey" || path == "/v1/serverless/models" {
					t.Errorf("Fireworks was asked for %s", path)
				}
			}
		})
	}
}
