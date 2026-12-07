package check

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRules(t *testing.T) {
	resp := &http.Response{StatusCode: 403, Header: http.Header{}}
	geo := Rule{Body: "unsupported_country"}
	if !geo.match(resp, `{"error":{"code":"unsupported_country_region_territory"}}`, "") {
		t.Fatal("OpenAI's country error should match")
	}
	if geo.match(resp, `{"error":"invalid_api_key"}`, "") {
		t.Fatal("a key error is not a country block")
	}
	loc := Rule{Location: "app-unavailable-in-region"}
	if !loc.match(&http.Response{StatusCode: 307}, "", "https://www.anthropic.com/app-unavailable-in-region") {
		t.Fatal("Claude's redirect should match")
	}
	if (Rule{}).match(resp, "anything", "") {
		t.Fatal("an empty rule must never match")
	}
}

// The Gemini probe reads the page: the app must be in it.
func TestGeminiPage(t *testing.T) {
	pages := map[string]struct {
		status int
		body   string
		want   string
	}{
		"/app":     {200, `<html><script>window.WIZ_global_data={"qwAQke":"BardChatUi","cfb2h":"boq_gemini-web-uiserver_20261206.14_p0"}</script>`, OK},
		"/blocked": {200, `<html><h1>Gemini isn’t currently supported in your country. Stay tuned!</h1>`, Geo},
		"/other":   {200, `<html><title>Google</title>something else</html>`, Geo},
		"/sorry":   {429, `unusual traffic`, Challenge},
		"/down":    {502, `bad gateway`, Error},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := pages[r.URL.Path]
		w.WriteHeader(p.status)
		io.WriteString(w, p.body)
	}))
	defer srv.Close()
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Listener.Addr().String())
	}
	g := Builtin["gemini"][0]
	for path, p := range pages {
		g.URL = "http://gemini.test" + path
		if got, detail := run(context.Background(), dial, g); got != p.want {
			t.Errorf("%s: %s (%s), want %s", path, got, detail, p.want)
		}
	}
}
