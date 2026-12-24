package provider

// Fireworks Nexus' model list, as Fireworks' own Nexus CLI makes it
// (models.mjs in fw-ai-external/nexus-cli): auto, and for a plan that lets
// a model be chosen, the coding models of /v1/serverless/models with their
// faster and cheaper modes.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/yetone/magpie/internal/catalog"
)

// IsNexus says p is Fireworks Nexus at Fireworks itself. Moved to a relay's
// address it isn't: the key is the relay's, and Fireworks isn't asked with it.
func (p Provider) IsNexus() bool {
	return p.Preset == "fireworks-nexus" && p.Host() == "api.fireworks.ai" &&
		!slices.ContainsFunc([]string{p.Chat, p.Responses, p.Anthropic}, func(u string) bool {
			return u != "" && HostOf(u) != "api.fireworks.ai"
		})
}

// nexusModels is what p's key may use: auto alone on a plan held to it.
func (p Provider) nexusModels(ctx context.Context) ([]catalog.Model, error) {
	auto := p.planModels(nil)
	o, err := fireworksOwnerOf(ctx, p.Key)
	if err != nil {
		return nil, err
	}
	if free, err := nexusChooses(ctx, p.Key, o.account); err != nil || !free {
		return auto, err
	}
	rows, err := fireworksServerless(ctx, p.Key)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(map[string]any{"data": nexusRows(rows)})
	if err != nil {
		return nil, err
	}
	ms, _, _, err := catalog.ReadPage(fireworksAPI+"/v1/serverless/models", b, nil)
	return append(auto, ms...), err
}

// nexusChooses says whether account's plan lets a model be named. Pro and
// Team take only auto, and answer 403 to any other, unless the plan says
// allowModelChoice; an Enterprise account, and one on no plan, may name any.
func nexusChooses(ctx context.Context, key, account string) (bool, error) {
	_, b, status, err := fireworksGet(ctx, key, "/v1/accounts/"+url.PathEscape(account)+"/nexusPlans")
	if err != nil || fireworksDenied(status) {
		return err == nil, err
	}
	type plan struct {
		Tier, State      string
		AllowModelChoice bool
	}
	var r struct{ NexusPlans []plan }
	if status != http.StatusOK || json.Unmarshal(b, &r) != nil {
		return false, fireworksRefused(status)
	}
	if len(r.NexusPlans) == 0 {
		return true, nil
	}
	// the plan in force, or the last one there was
	in := r.NexusPlans[max(0, slices.IndexFunc(r.NexusPlans, func(p plan) bool { return p.State != "ENDED" }))]
	if in.Tier != "PRO" && in.Tier != "TEAMS" {
		return true, nil
	}
	return in.AllowModelChoice && (in.State == "ACTIVE" || in.State == "CANCELING"), nil
}

// fireworksRow is a row of /v1/serverless/models: a model in one mode. The
// name is the model's id; a mode other than standard is asked for by its
// usage_identifier.
type fireworksRow struct {
	ID, Name string
	Label    string   `json:"display_name"`
	Mode     string   `json:"serverless_mode"`
	UsageID  string   `json:"usage_identifier"`
	UseCases []string `json:"use_cases"`
	whole    map[string]any
}

func (r *fireworksRow) UnmarshalJSON(b []byte) error {
	type plain fireworksRow
	return errors.Join(json.Unmarshal(b, (*plain)(r)), json.Unmarshal(b, &r.whole))
}

func (r fireworksRow) model() string { return cmp.Or(r.Name, r.ID) }
func (r fireworksRow) coding() bool  { return slices.Contains(r.UseCases, "coding") }

// fireworksServerless reads the whole list: half of it would take away
// models the user picked.
func fireworksServerless(ctx context.Context, key string) ([]fireworksRow, error) {
	var rows []fireworksRow
	path := "/v1/serverless/models"
	for range 20 {
		_, b, status, err := fireworksGet(ctx, key, path)
		if err != nil {
			return nil, err
		}
		var r struct {
			Data  []fireworksRow
			Next  string `json:"nextPageToken"`
			Snake string `json:"next_page_token"`
		}
		if status != http.StatusOK || json.Unmarshal(b, &r) != nil {
			return nil, fireworksRefused(status)
		}
		rows = append(rows, r.Data...)
		next := cmp.Or(r.Next, r.Snake)
		if next == "" {
			return rows, nil
		}
		path = "/v1/serverless/models?pageToken=" + url.QueryEscape(next)
	}
	return nil, errors.New("fireworks: the model list has no end")
}

var nexusModes = map[string]string{"ultrafast": "Ultra-fast", "fast": "Fast", "flex": "Flex"}

// nexusRows are the rows to list, each under the id it is asked for by, and
// a mode's named after it: "GLM 5.3 (Fast)". Left out are Spot, which
// Fireworks refuses (403) to accounts below its Tier 3, Priority, which is
// asked for with the model's own id and a service_tier, and a model not
// tagged for coding. No Flex row is tagged, so a mode goes by its model's.
func nexusRows(rows []fireworksRow) []map[string]any {
	tagged, coding := false, map[string]bool{}
	for _, r := range rows {
		tagged = tagged || len(r.UseCases) > 0
		coding[r.model()] = coding[r.model()] || r.coding()
	}
	out, seen := []map[string]any{}, map[string]bool{"auto": true}
	for _, r := range rows {
		id, name := r.model(), cmp.Or(r.Label, lastPart(r.model()))
		if r.Mode != "" && r.Mode != "standard" {
			id, name = r.UsageID, name+" ("+cmp.Or(nexusModes[r.Mode], r.Mode)+")"
		}
		if r.Mode == "priority" || strings.HasSuffix(r.Mode, "spot") || seen[id] || id == "" ||
			tagged && !r.coding() && (len(r.UseCases) > 0 || !coding[r.model()]) {
			continue
		}
		seen[id] = true
		r.whole["id"], r.whole["name"], r.whole["display_name"] = id, name, name
		if r.whole["supports_images"] == nil {
			r.whole["supports_images"] = r.whole["supports_image_input"]
		}
		out = append(out, r.whole)
	}
	return out
}
