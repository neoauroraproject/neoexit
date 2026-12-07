package engine

import (
	"testing"

	"neoexit/internal/config"
)

func TestServiceFor(t *testing.T) {
	svcs := []config.Service{
		{ID: "chatgpt", Enabled: true, Domains: []string{"openai.com", "chatgpt.com"}},
		{ID: "gemini", Enabled: true, Domains: []string{"gemini.google.com", "google.com", "googleapis.com"}},
		{ID: "youtube", Enabled: false, Domains: []string{"youtube.com", "youtubei.googleapis.com"}},
	}
	for host, want := range map[string]string{
		"openai.com": "chatgpt", "api.openai.com": "chatgpt", "chatgpt.com": "chatgpt",
		"notopenai.com": "", "openai.com.evil.net": "",
		// Gemini shares Google's front: the whole of it goes one way.
		"gemini.google.com": "gemini", "www.google.com": "gemini", "accounts.google.com": "gemini",
		"play.googleapis.com": "gemini",
		// the more specific domain wins, and a switched-off service keeps
		// its names: they don't fall to Gemini's broader googleapis.com.
		"youtubei.googleapis.com": "", "www.youtube.com": "",
	} {
		got := ""
		if s := serviceFor(svcs, host); s != nil {
			got = s.ID
		}
		if got != want {
			t.Errorf("serviceFor(%q) = %q, want %q", host, got, want)
		}
	}
	svcs[2].Enabled = true
	if s := serviceFor(svcs, "youtubei.googleapis.com"); s == nil || s.ID != "youtube" {
		t.Errorf("youtube on: %+v", s)
	}
}
