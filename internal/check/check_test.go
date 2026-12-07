package check

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func page(status int, body, final string) *Page {
	pg := &Page{Status: status, Source: body, Final: final, resp: &http.Response{StatusCode: status, Header: http.Header{}}}
	pg.Title, pg.Text = visible(body)
	pg.low, pg.lowTxt, pg.loc = strings.ToLower(body), strings.ToLower(pg.Text), final
	return pg
}

func TestRules(t *testing.T) {
	geo := Rule{Body: "unsupported_country"}
	if !geo.match(page(403, `{"error":{"code":"unsupported_country_region_territory"}}`, "")) {
		t.Fatal("OpenAI's country error should match")
	}
	if geo.match(page(403, `{"error":"invalid_api_key"}`, "")) {
		t.Fatal("a key error is not a country block")
	}
	loc := Rule{Location: "app-unavailable-in-region"}
	if !loc.match(page(307, "", "https://www.anthropic.com/app-unavailable-in-region")) {
		t.Fatal("Claude's redirect should match")
	}
	if (Rule{}).match(page(403, "anything", "")) {
		t.Fatal("an empty rule must never match")
	}
	txt := Rule{Text: "blocked here"}
	if txt.match(page(200, `<script>var m="blocked here"</script><p>hello</p>`, "")) {
		t.Fatal("a Text rule must not see scripts")
	}
	if !txt.match(page(200, `<p>Sorry, blocked here.</p>`, "")) {
		t.Fatal("a Text rule sees the page's text")
	}
}

// serve answers every path from pages and runs a probe against it.
func serve(t *testing.T, pages map[string]func(w http.ResponseWriter)) (Dial, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f := pages[r.URL.Path]; f != nil {
			f(w)
			return
		}
		http.NotFound(w, r)
	}))
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Listener.Addr().String())
	}
	return dial, srv.Close
}

func htmlPage(status int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func state(t *testing.T, dial Dial, p Probe) (string, string) {
	t.Helper()
	pg, err := fetch(context.Background(), dial, p)
	if err != nil {
		return Error, err.Error()
	}
	return judge(p, pg)
}

// The Gemini probe reads the page: the app must be in it.
func TestGeminiPage(t *testing.T) {
	cases := map[string]struct {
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
	pages := map[string]func(http.ResponseWriter){}
	for path, c := range cases {
		pages[path] = htmlPage(c.status, c.body)
	}
	dial, done := serve(t, pages)
	defer done()
	g := Builtin["gemini"][0]
	for path, c := range cases {
		g.URL = "http://gemini.test" + path
		if got, detail := state(t, dial, g); got != c.want {
			t.Errorf("%s: %s (%s), want %s", path, got, detail, c.want)
		}
	}
}

// A service added in the panel (say Muse or Grok) is judged by its whole
// page, whatever the site.
func TestGenericPage(t *testing.T) {
	big := strings.Repeat("<div>lorem ipsum dolor</div>", 30000) // ~840 KB: read whole
	cases := map[string]struct {
		page func(http.ResponseWriter)
		want string
		says string // in the detail
	}{
		"/ok":     {htmlPage(200, `<html><title>Muse</title><h1>Make music</h1><script>const i18n={geo:"This service is not available in your region"}</script></html>`), OK, ""},
		"/en":     {htmlPage(200, `<html><title>Grok</title><main><p>Grok is not available in your country yet.</p></main>`), Geo, "not available in your country"},
		"/region": {htmlPage(403, `<html><body><h2>Sorry, this service isn't supported in your region</h2></body>`), Geo, "supported in your region"},
		"/de":     {htmlPage(200, `<p>Dieser Dienst ist in deinem Land nicht verfügbar.</p>`), Geo, "verfügbar"},
		"/fa":     {htmlPage(200, `<p>این سرویس در کشور شما در دسترس نیست</p>`), Geo, "در دسترس نیست"},
		"/late":   {htmlPage(200, `<html><title>App</title>`+big+`<footer>Not available in your location</footer>`), Geo, "location"},
		"/451":    {htmlPage(451, `legal`), Geo, ""},
		"/json": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(403)
			io.WriteString(w, `{"error":"unsupported_region"}`)
		}, Geo, "unsupported_region"},
		"/moved":                 {func(w http.ResponseWriter) { w.Header().Set("Location", "/unavailable-in-region"); w.WriteHeader(302) }, Geo, "unavailable-in-region"},
		"/unavailable-in-region": {htmlPage(200, `<p>Hmm.</p>`), Geo, ""},
		"/cf":                    {htmlPage(403, `<html><title>Just a moment...</title><p>Enable JavaScript and cookies to continue</p>`), unseen, "Just a moment"},
		"/cfblock":               {htmlPage(403, `<html><title>Attention Required! | Cloudflare</title><h1>Sorry, you have been blocked</h1>`), Challenge, "blocked"},
		"/akamai":                {htmlPage(403, `<html><title>Access Denied</title><h1>Access Denied</h1>You don't have permission to access "http://x/" on this server.<p>Reference #18.1</p>`), Challenge, "permission"},
		"/vpn":                   {htmlPage(403, `<p>We detected a VPN or proxy. Please turn off your VPN and try again.</p>`), Challenge, "VPN"},
		"/busy":                  {htmlPage(429, `slow down`), Challenge, ""},
		"/down":                  {htmlPage(503, `<p>maintenance</p>`), Error, ""},
	}
	pages := map[string]func(http.ResponseWriter){}
	for path, c := range cases {
		pages[path] = c.page
	}
	dial, done := serve(t, pages)
	defer done()
	for path, c := range cases {
		if path == "/unavailable-in-region" {
			continue
		}
		p := Generic([]string{"muse.test"})[0]
		p.URL = "http://muse.test" + path
		got, detail := state(t, dial, p)
		if got != c.want || !strings.Contains(detail, c.says) {
			t.Errorf("%s: %s (%s), want %s saying %q", path, got, detail, c.want, c.says)
		}
	}
}

// Behind a browser check the site isn't seen: another probe decides, and
// alone it is open, saying why.
func TestBrowserCheck(t *testing.T) {
	dial, done := serve(t, map[string]func(http.ResponseWriter){
		"/cf": htmlPage(403, `<html><title>Just a moment...</title>`),
		"/geo": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(403)
			io.WriteString(w, `{"error":"request not allowed"}`)
		},
		"/api": func(w http.ResponseWriter) { w.WriteHeader(401); io.WriteString(w, `{"error":"no key"}`) },
	})
	defer done()
	cf := Probe{URL: "http://s.test/cf"}
	r := Service(context.Background(), dial, []Probe{cf})
	if r.State != OK || !strings.Contains(r.Detail, "browser check") {
		t.Errorf("alone: %+v", r)
	}
	r = Service(context.Background(), dial, []Probe{cf, {URL: "http://s.test/geo", Geo: []Rule{{Status: 403, Body: "request not allowed"}}}})
	if r.State != Geo {
		t.Errorf("with a geo probe: %+v", r)
	}
	r = Service(context.Background(), dial, []Probe{cf, {URL: "http://s.test/api"}})
	if r.State != OK || r.Detail != "" {
		t.Errorf("with an open probe: %+v", r)
	}
}

// Gemini's own block page (as people see it where Gemini isn't offered):
// caught as visible text, and as text a script draws, in any apostrophe,
// even when the page is served by the Gemini app itself.
func TestGeminiBlockedPage(t *testing.T) {
	app := `<script>window.WIZ_global_data={"qwAQke":"BardChatUi","cfb2h":"boq_gemini-web-uiserver"}</script>`
	pages := map[string]string{
		"/visible": `<html><title>Gemini</title>` + app + `<h1>Gemini</h1><p>Supercharge your creativity and productivity</p><p>Chat to start writing, planning, learning and more with Google AI</p><p><b>Gemini isn’t currently supported in your country. Stay tuned!</b></p>`,
		"/entity":  `<html>` + app + `<p>Gemini isn&#8217;t currently supported in your country. Stay tuned!</p>`,
		"/script":  `<html>` + app + `<script>AF_initDataCallback({data:["Gemini isn\u2019t currently supported in your country. Stay tuned!"]})</script><div id="app"></div>`,
		"/escaped": `<html>` + app + `<script>var m = "Gemini isn\u2019t currently supported in your country. Stay tuned!";</script>`,
	}
	h := map[string]func(http.ResponseWriter){}
	for p, b := range pages {
		h[p] = htmlPage(200, b)
	}
	dial, done := serve(t, h)
	defer done()
	for path := range pages {
		for i, g := range Builtin["gemini"] {
			g.URL = "http://gemini.test" + path
			if got, detail := state(t, dial, g); got != Geo {
				t.Errorf("%s probe %d: %s (%s), want geo", path, i, got, detail)
			}
		}
	}
	// a custom service showing the same words is caught by the page text
	p := Generic([]string{"gemini.test"})[0]
	p.URL = "http://gemini.test/visible"
	if got, detail := state(t, dial, p); got != Geo || !strings.Contains(detail, "supported in your country") {
		t.Errorf("generic: %s (%s)", got, detail)
	}
}
