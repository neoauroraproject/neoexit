package check

// Reading a page the way a person would see it: the whole answer is read
// (up to maxPage), and besides the source, its title and the text it
// shows are taken out, without scripts and styles. A block message is
// looked for in what the page shows, so an app's own bundled messages
// ("not available in your region" among a thousand others in a script)
// don't count as a block.

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/html"
)

const maxPage = 4 << 20

// Page is one answer, read whole.
type Page struct {
	URL    string // asked for
	Final  string // after redirects
	Status int
	Type   string // Content-Type
	Title  string
	Text   string // what the page shows (title and visible text; all of it if not HTML)
	Source string
	resp   *http.Response
	low    string // Source, lowercase
	lowTxt string // Text, lowercase
	loc    string // the Location header and the final URL
}

func fetch(ctx context.Context, dial Dial, p Probe) (*Page, error) {
	resp, body, err := get(ctx, client(dial, p.Follow), p.URL)
	if err != nil {
		return nil, err
	}
	pg := &Page{URL: p.URL, Status: resp.StatusCode, Type: resp.Header.Get("Content-Type"), Source: body, resp: resp}
	pg.Final = p.URL
	if resp.Request != nil && resp.Request.URL != nil {
		pg.Final = resp.Request.URL.String()
	}
	pg.loc = resp.Header.Get("Location") + " " + pg.Final
	if strings.Contains(strings.ToLower(pg.Type), "html") || (pg.Type == "" && strings.Contains(strings.ToLower(body[:min(len(body), 512)]), "<html")) {
		pg.Title, pg.Text = visible(body)
	} else {
		pg.Text = body
	}
	pg.Text = quotes.Replace(pg.Text)
	pg.low, pg.lowTxt = fold(body), strings.ToLower(pg.Text)
	return pg, nil
}

// quotes: the ways a page writes an apostrophe ("isn’t", "isn&#39;t",
// "isn’t" in a script) all become "'", so one rule finds them all.
var quotes = strings.NewReplacer(
	"’", "'", "‘", "'", "&#8217;", "'", "&#x2019;", "'", "&rsquo;", "'", "&#39;", "'", "&#x27;", "'", "&apos;", "'",
	`’`, "'", `'`, "'", `'`, "'", `'`, "'",
)

// fold is s as rules compare it: lowercase, apostrophes alike.
func fold(s string) string { return quotes.Replace(strings.ToLower(s)) }

// visible is a page's title and the text it shows.
func visible(src string) (title, text string) {
	z := html.NewTokenizer(strings.NewReader(src))
	var b strings.Builder
	skip, inTitle := 0, false
	for {
		switch z.Next() {
		case html.ErrorToken:
			title = strings.Join(strings.Fields(title), " ")
			t := strings.Join(strings.Fields(b.String()), " ")
			if title != "" {
				t = title + " · " + t
			}
			return title, t
		case html.StartTagToken:
			n, _ := z.TagName()
			switch string(n) {
			case "script", "style", "noscript", "template", "svg":
				skip++
			case "title":
				inTitle = true
			}
		case html.EndTagToken:
			n, _ := z.TagName()
			switch string(n) {
			case "script", "style", "noscript", "template", "svg":
				if skip > 0 {
					skip--
				}
			case "title":
				inTitle = false
			}
		case html.TextToken:
			if inTitle && title == "" {
				title = string(z.Text())
			} else if skip == 0 && !inTitle {
				b.Write(z.Text())
				b.WriteByte(' ')
			}
		}
	}
}

// How sites say they aren't offered here, in what the page shows, in the
// languages exits' pages come in.
var geoText = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`(not|n['’]t|un)\s*(currently\s+|yet\s+)?(available|supported|offered|accessible)\s+(in|from|for)\s+(your|this)\s+(country|region|location|area|territory|market)`,
	`unavailable\s+in\s+(your|this)\s+(country|region|location|area)`,
	`unsupported[\s_-](country|region|location|territory)`,
	`(country|region|location)\s+(is\s+)?not\s+supported`,
	`location\s+is\s+not\s+supported`,
	`(in|from)\s+(your|this)\s+(country|region|location)\s+(is\s+)?(not|isn['’]t)\s+(available|supported|allowed)`,
	`in\s+(deinem|ihrem)\s+land\s+(nicht|leider\s+nicht)\s+verfügbar`, `in\s+(deiner|ihrer)\s+region\s+nicht\s+verfügbar`,
	`pas\s+(encore\s+)?disponible\s+dans\s+votre\s+(pays|région)`,
	`no\s+está\s+disponible\s+en\s+(tu|su)\s+(país|región)`,
	`não\s+está\s+disponível\s+(no\s+seu\s+país|na\s+sua\s+região)`,
	`non\s+è\s+disponibile\s+nel\s+tuo\s+paese`,
	`(недоступ\S*|не\s+доступ\S*)\s+в\s+вашей\s+(стране|регионе)`,
	`(ülkenizde|bölgenizde)\s+kullanılamıyor`,
	`お住まいの(国|地域)では(ご)?利用(いただ)?けません`,
	`در\s+کشور\s+شما\s+(در\s+دسترس\s+نیست|پشتیبانی\s+نمی‌?شود)`,
}, "|"))

// Addresses a site sends people to when it won't serve their country.
var geoURL = regexp.MustCompile(`(?i)(unavailable|unsupported|not-?available|geo-?block|geo-?restrict|region-?(block|restrict)|country-?(block|restrict|not-supported)|available-regions|unsupported_country)`)

// A block on this IP (a new IP is the cure), in what the page shows.
var blockText = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`you have been blocked`, `error code:?\s*1020`, `^access denied \|`,
	`you don['’]t have permission to access`, `request blocked`,
	`unusual traffic from your (computer )?network`,
	`your (ip|ip address|network) (address )?(has been|is|was) (blocked|banned|flagged)`,
	`access to this page has been denied`,
	`(detected|appear to be using|turn off|disable)\s+(a\s+|your\s+)?(vpn|proxy)`,
}, "|"))

// A check a real browser passes by itself (it runs a script): the site
// isn't seen, but nothing is known to be wrong.
var browserCheck = regexp.MustCompile(`(?i)^just a moment|enable javascript and cookies to continue|checking (if the site connection is secure|your browser)|vercel security checkpoint|captcha-delivery\.com`)

// unseen: the answer was a browser check, the site wasn't seen.
const unseen = "unseen"

// judge reads one page.
func judge(p Probe, pg *Page) (state, detail string) {
	host := describeHost(p.URL) + " → " + pg.resp.Status
	quote := func(s string) string { return host + " · «" + s + "»" }
	for _, r := range p.Geo {
		if r.match(pg) {
			return Geo, quote(pg.snippet(r))
		}
	}
	if pg.Status == http.StatusUnavailableForLegalReasons {
		return Geo, host
	}
	if m := geoText.FindStringIndex(pg.Text); m != nil {
		return Geo, quote(around(pg.Text, m))
	}
	moved := pg.resp.Header.Get("Location")
	if pg.Final != p.URL {
		moved += " " + pg.Final
	}
	if geoURL.MatchString(moved) {
		return Geo, host + " · " + strings.TrimSpace(moved)
	}
	for _, r := range p.Challenge {
		if r.match(pg) {
			return Challenge, quote(pg.snippet(r))
		}
	}
	if m := blockText.FindStringIndex(pg.Text); m != nil {
		return Challenge, quote(around(pg.Text, m))
	}
	if pg.Status == http.StatusTooManyRequests || strings.Contains(pg.loc, "google.com/sorry") {
		return Challenge, host
	}
	if strings.Contains(strings.ToLower(pg.resp.Header.Get("Cf-Mitigated")), "challenge") || browserCheck.MatchString(pg.Text) {
		return unseen, host + " · " + firstNonEmpty(pg.Title, "browser check")
	}
	if pg.Status >= 500 {
		return Error, host
	}
	if len(p.Expect) > 0 && !slices.ContainsFunc(p.Expect, func(r Rule) bool { return r.match(pg) }) {
		return Geo, host + " · the app didn't load: «" + firstNonEmpty(pg.Title, around(pg.Text, []int{0, 0})) + "»"
	}
	return OK, ""
}

// snippet is what of the page a rule matched, to show.
func (pg *Page) snippet(r Rule) string {
	if r.Text != "" {
		if i := strings.Index(pg.lowTxt, fold(r.Text)); i >= 0 {
			return around(pg.Text, []int{i, i + len(r.Text)})
		}
	}
	if r.Body != "" {
		if i := strings.Index(pg.lowTxt, fold(r.Body)); i >= 0 {
			return around(pg.Text, []int{i, i + len(r.Body)})
		}
		return r.Body
	}
	if r.Location != "" {
		return pg.Final
	}
	return firstNonEmpty(pg.Title, pg.resp.Status)
}

// around is the match with a little of the text on each side.
func around(s string, m []int) string {
	a, b := max(0, m[0]-50), min(len(s), m[1]+70)
	for a > 0 && !utf8Start(s[a]) {
		a--
	}
	for b < len(s) && !utf8Start(s[b]) {
		b++
	}
	out := strings.TrimSpace(s[a:b])
	if a > 0 {
		out = "…" + out
	}
	if b < len(s) {
		out += "…"
	}
	return out
}

func utf8Start(c byte) bool { return c&0xC0 != 0x80 }

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if strings.TrimSpace(x) != "" {
			return strings.TrimSpace(x)
		}
	}
	return ""
}

func describeHost(url string) string {
	host := strings.TrimPrefix(strings.TrimPrefix(url, "https://"), "http://")
	host, _, _ = strings.Cut(host, "/")
	return host
}

// Answer is one probe of a service through one exit, with what came back,
// for the panel's "what did the site answer" view.
type Answer struct {
	URL    string `json:"url"`
	Final  string `json:"final,omitempty"`
	Status int    `json:"status,omitempty"`
	Type   string `json:"type,omitempty"`
	Title  string `json:"title,omitempty"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Size   int    `json:"size"`
	Ms     int    `json:"ms"`
	Text   string `json:"text,omitempty"`   // what the page shows, the start of it
	Source string `json:"source,omitempty"` // the page's code, the start of it
}

// Inspect runs a service's probes through dial and returns each answer.
func Inspect(ctx context.Context, dial Dial, probes []Probe) []Answer {
	var out []Answer
	for _, p := range probes {
		start := time.Now()
		a := Answer{URL: p.URL}
		pg, err := fetch(ctx, dial, p)
		a.Ms = int(time.Since(start).Milliseconds())
		if err != nil {
			a.State, a.Detail = Error, shortErr(err).Error()
			out = append(out, a)
			continue
		}
		a.State, a.Detail = judge(p, pg)
		a.Final, a.Status, a.Type, a.Title, a.Size = pg.Final, pg.Status, pg.Type, pg.Title, len(pg.Source)
		a.Text = cut(pg.Text, 6000)
		a.Source = cut(pg.Source, 300<<10)
		out = append(out, a)
	}
	return out
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n]
}
