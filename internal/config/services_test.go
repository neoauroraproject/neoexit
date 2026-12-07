package config

import (
	"slices"
	"testing"
)

// A config saved before Gemini needed Google's front gets those domains
// once, keeps what the user added, and a custom service is left alone.
func TestServicesRevFill(t *testing.T) {
	c := Config{Services: []Service{
		{ID: "gemini", Enabled: true, Domains: []string{"gemini.google.com", "mine.example"}},
		{ID: "gemini2", Custom: true, Domains: []string{"x.example"}},
	}}
	c.fill()
	g := c.Services[0].Domains
	for _, d := range []string{"gemini.google.com", "mine.example", "google.com", "googleapis.com", "gstatic.com", "googleusercontent.com"} {
		if !slices.Contains(g, d) {
			t.Errorf("gemini lacks %q: %v", d, g)
		}
	}
	if c.ServicesRev != ServicesRev {
		t.Errorf("rev %d", c.ServicesRev)
	}
	if len(c.Services[1].Domains) != 1 {
		t.Errorf("custom service changed: %v", c.Services[1].Domains)
	}
	// Once only: a domain the user removes later stays removed.
	c.Services[0].Domains = []string{"gemini.google.com"}
	c.fill()
	if len(c.Services[0].Domains) != 1 {
		t.Errorf("added again: %v", c.Services[0].Domains)
	}
	// A new install already has them.
	if !slices.Contains(DefaultServices()[2].Domains, "google.com") {
		t.Error("default Gemini lacks google.com")
	}
}
