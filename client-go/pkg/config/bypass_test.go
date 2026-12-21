package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLegacySubscriptionBypass(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "vault")
		st := StoreState{Settings: DefaultSettings()}
		st.Settings.SubscriptionURL = "https://example.org/sub"
		for i := 0; i < 2; i++ {
			oc := &OpenConnectConfig{WSURL: "wss://example.org", WSAuthSecret: "test"}
			if conflict && i == 1 {
				oc.WSURL = "wss://another.example.org"
			}
			st.Profiles = append(st.Profiles, Profile{IsSubscription: true, OpenConnect: oc})
		}
		data, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			s, err := NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			if s.GetSubscriptionBypass().Available() == conflict {
				t.Fatal("unexpected migration result")
			}
			for _, p := range s.state.Profiles {
				if p.OpenConnect.WSAuthSecret != "" {
					t.Fatal("profile still contains WS secret")
				}
			}
			if i == 1 {
				settings, _ := s.GetSettings()
				settings.SubscriptionURL = ""
				if err := s.SaveSettings(settings); err != nil {
					t.Fatal(err)
				}
				if s.GetSubscriptionBypass().Available() {
					t.Fatal("removed subscription retained credentials")
				}
			}
		}
	}
}

func TestSharedBypassLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := s.GetSettings()
	settings.SubscriptionURL = "https://example.org/sub"
	b := SubscriptionBypass{WSURL: "wss://example.org", WSAuthSecret: "first"}
	if err := s.SaveSubscription(settings, b, nil); err != nil {
		t.Fatal(err)
	}
	b.WSAuthSecret = "replacement"
	if err := s.SaveSubscription(settings, b, nil); err != nil {
		t.Fatal(err)
	}
	s, err = NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.GetSubscriptionBypass() != b {
		t.Fatal("replacement not persisted")
	}
	if err := s.DeleteSubscription(); err != nil {
		t.Fatal(err)
	}
	s, err = NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.GetSubscriptionBypass().Available() {
		t.Fatal("deleted gateway still active")
	}
}

func TestBannerPreservesAutomaticDetection(t *testing.T) {
	st := DefaultSettings()
	st.SetBannerBypass(true)
	if !st.BypassEnabled() || st.BypassMode != BypassModeAuto {
		t.Fatal("automatic preference lost")
	}
	st.SetBannerBypass(false)
	if st.BypassEnabled() || st.BypassMode != BypassModeAuto {
		t.Fatal("must recheck on automatic disable")
	}
	st.BypassMode = BypassModeOn
	st.SetBannerBypass(false)
	if st.BypassEnabled() || st.BypassMode != BypassModeOff {
		t.Fatal("explicit mode did not turn off")
	}
}
