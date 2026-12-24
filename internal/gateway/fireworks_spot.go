package gateway

import (
	"net/http"
	"strings"
)

// spotModel says c's model is one of Fireworks' Spot routers, whose ids
// end in -spot (-flex-spot and -us-spot among them): by the vendor's own
// id, as the user may list it by another.
func (c candidate) spotModel() bool {
	return strings.HasSuffix(strings.ToLower(c.p.OwnModelID(c.model)), "-spot")
}

// spotRefused says Fireworks answered 403 to a try that asked for Spot, by
// its model or its service_tier. Spot is only for an account past a
// spending tier, and the 403 another gets ("You do not have permission to
// make this request.") doesn't name it: Spot is what was refused, and the
// key's other models, the same model at its other tiers among them, are
// still served.
func spotRefused(c candidate, status int) bool {
	return status == http.StatusForbidden && c.p.VendorHost() == "api.fireworks.ai" && (c.spotModel() || c.tier == "spot")
}
