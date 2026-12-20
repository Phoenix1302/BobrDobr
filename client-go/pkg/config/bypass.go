package config

import "strings"

// SubscriptionBypass is stored in the encrypted vault, outside UI settings and profiles.
type SubscriptionBypass struct {
	WSURL             string `json:"ws_url"`
	WSAuthSecret      string `json:"ws_auth_secret"`
	WSMode            string `json:"ws_mode,omitempty"`
	WSPingIntervalSec int    `json:"ws_ping_interval_sec,omitempty"`
}

func (b SubscriptionBypass) Available() bool { return b.WSURL != "" && b.WSAuthSecret != "" }

// CollectLegacyBypass strips old profile fields. Different profile gateways must
// never be combined with one another's credentials or promoted arbitrarily.
func CollectLegacyBypass(profiles []Profile) (shared SubscriptionBypass, changed bool) {
	conflict := false
	for i := range profiles {
		p := &profiles[i]
		oc := p.OpenConnect
		if oc == nil {
			continue
		}
		b := SubscriptionBypass{strings.TrimSpace(oc.WSURL), strings.TrimSpace(oc.WSAuthSecret), strings.TrimSpace(oc.WSMode), oc.WSPingIntervalSec}
		if b == (SubscriptionBypass{}) && !oc.WSBypass {
			continue
		}
		changed = true
		oc.WSBypass, oc.WSURL, oc.WSAuthSecret, oc.WSMode, oc.WSPingIntervalSec = false, "", "", "", 0
		if !p.IsSubscription || !b.Available() {
			continue
		}
		if shared.Available() && b != shared {
			conflict = true
		}
		shared = b
	}
	if conflict {
		shared = SubscriptionBypass{}
	}
	return
}
