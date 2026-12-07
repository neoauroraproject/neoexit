// Package hola uses the free proxies of the Hola browser extension as an
// exit, in the country chosen. The API steps follow
// github.com/Snawoot/hola-proxy (MIT): an anonymous user is registered
// (background_init), the country's proxies asked for (zgettunnels), and
// each proxy is an HTTPS proxy that takes CONNECT with that user's login.
//
// These are Hola's own servers (datacenter IPs). Hola's "lum" pool, said
// to be home connections, was tried: for a free user it leaves from the
// same kind of server, so it isn't offered.
//
// This is not an official API. It may stop working; the panel then shows
// the error and the other exits take over.
package hola

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"neoexit/internal/dns"
)

const (
	cgi       = "https://client.hola.org/client_cgi/"
	extID     = "gkojfkhlekighikafcpjkiklfbnlmeio" // the Chrome extension
	extVerDef = "1.236.794"                        // if the store doesn't answer
	userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36"
	// A new user (and so new proxies) this often.
	rotateEvery = 24 * time.Hour
)

// apiDial connects to Hola's API from the server, names resolved by
// NeoExit's own DNS.
var apiDial = dns.Dial

// proxyDial connects to Hola's proxies from the server.
var proxyDial = dns.Dial

var api = apiClient(func(ctx context.Context, n, a string) (net.Conn, error) { return apiDial(ctx, n, a) })

func apiClient(dial func(ctx context.Context, n, a string) (net.Conn, error)) *http.Client {
	return &http.Client{Timeout: 25 * time.Second, Transport: &http.Transport{
		Proxy:               nil,
		TLSHandshakeTimeout: 15 * time.Second,
		DialContext:         dial,
		DisableKeepAlives:   true,
	}}
}

// When Hola's API can't be reached (its name is filtered), its calls go
// through one of Hola's relays, as the extension does. The relay list is
// published on S3 and Dropbox.
var relayLists = []string{
	"https://vdkd6nz8qr.s3.amazonaws.com/cloud_failover.conf",
	"https://www.dropbox.com/s/jemizcvpmf2qb9v/cloud_failover.conf?dl=1",
}

type relay struct {
	Name string `json:"name"`
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

var (
	relayMu    sync.Mutex
	relays     []relay
	relaysTill time.Time
	goodRelay  relay
)

// getRelays fetches (or reuses) the relay list: base64 JSON whose last
// three characters were moved to the end.
func getRelays(ctx context.Context) ([]relay, error) {
	relayMu.Lock()
	defer relayMu.Unlock()
	if len(relays) > 0 && time.Now().Before(relaysTill) {
		return relays, nil
	}
	var last error
	for _, u := range relayLists {
		b, err := get(ctx, api, u)
		if err != nil {
			last = err
			continue
		}
		b = bytes.TrimSpace(b)
		if len(b) < 4 {
			last = errors.New("relay list too short")
			continue
		}
		rot := string(b[len(b)-3:]) + string(b[:len(b)-3])
		raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(rot, "="))
		if err != nil {
			last = err
			continue
		}
		var conf struct {
			Agents  []relay `json:"agents"`
			Updated int64   `json:"updated_ts"`
			TTL     int64   `json:"ttl_ms"`
		}
		if err := json.Unmarshal(raw, &conf); err != nil || len(conf.Agents) == 0 {
			last = fmt.Errorf("relay list: %v", err)
			continue
		}
		till := time.UnixMilli(conf.Updated + conf.TTL)
		if till.Before(time.Now()) {
			till = time.Now().Add(time.Hour) // stale, but better than none
		}
		relays, relaysTill = conf.Agents, till
		return relays, nil
	}
	return nil, last
}

func get(ctx context.Context, c *http.Client, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New(resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// Countries Hola's free proxies were in (its vpn_countries.json, with
// GB for its "uk"), for the panel.
var Countries = []string{"AE", "AR", "AT", "AU", "BD", "BE", "BG", "BR", "CA", "CH", "CL", "CO", "CZ", "DE", "DK", "EG",
	"ES", "FI", "FR", "GB", "GR", "HK", "HR", "HU", "ID", "IE", "IL", "IN", "IS", "IT", "JP", "KR", "MX", "NL", "NO",
	"NZ", "PE", "PH", "PL", "PT", "RO", "SA", "SE", "SG", "SK", "US", "VE"}

// Dialer is one anonymous Hola user and its proxies in one country.
type Dialer struct {
	country string

	mu   sync.Mutex
	eps  []endpoint
	auth string
	stop chan struct{}
	extV string
}

type endpoint struct{ addr, name string } // ip:port, and the name its certificate has

// Start registers a user and finds the country's proxies.
func Start(ctx context.Context, country string) (*Dialer, error) {
	country = strings.ToLower(strings.TrimSpace(country))
	if country == "" {
		country = "us"
	}
	if country == "gb" {
		country = "uk"
	}
	d := &Dialer{country: country, stop: make(chan struct{}), extV: extVersion(ctx)}
	if err := d.refresh(ctx); err != nil {
		return nil, err
	}
	go d.keepFresh()
	return d, nil
}

type tunnels struct {
	AgentKey string            `json:"agent_key"`
	IPList   map[string]string `json:"ip_list"`
	Port     struct {
		Direct uint16 `json:"direct"`
		Trial  uint16 `json:"trial"`
	} `json:"port"`
}

// refresh registers a fresh user and takes its proxies.
func (d *Dialer) refresh(ctx context.Context) error {
	id := make([]byte, 16)
	rand.Read(id)
	uid := hex.EncodeToString(id)

	b, err := call(ctx, http.MethodPost, cgi+"background_init", url.Values{"uuid": {uid}}, url.Values{"login": {"1"}, "ver": {d.extV}})
	if err != nil {
		return fmt.Errorf("Hola: register: %w", err)
	}
	var init struct {
		Key       int64 `json:"key"`
		Blocked   bool  `json:"blocked"`
		Permanent bool  `json:"permanent"`
	}
	if err := json.Unmarshal(b, &init); err != nil {
		return fmt.Errorf("Hola: register: %w", err)
	}
	if init.Blocked {
		return errors.New("Hola refused this server (banned)")
	}

	q := url.Values{
		"country": {d.country}, "limit": {"5"}, "ping_id": {fmt.Sprint(time.Now().UnixNano() % 1e9)},
		"ext_ver": {d.extV}, "browser": {"chrome"}, "product": {"cws"}, "uuid": {uid},
		"session_key": {strconv.FormatInt(init.Key, 10)}, "is_premium": {"0"},
	}
	b, err = call(ctx, http.MethodPost, cgi+"zgettunnels", q, nil)
	if err != nil {
		return fmt.Errorf("Hola: proxies: %w", err)
	}
	var t tunnels
	if err := json.Unmarshal(b, &t); err != nil {
		return fmt.Errorf("Hola: proxies: %w", err)
	}
	port := t.Port.Trial
	if port == 0 {
		port = t.Port.Direct
	}
	var eps []endpoint
	for name, ip := range t.IPList {
		if ip != "" && port != 0 {
			eps = append(eps, endpoint{addr: net.JoinHostPort(ip, strconv.Itoa(int(port))), name: name})
		}
	}
	if len(eps) == 0 {
		return fmt.Errorf("Hola has no free proxies in %s right now", strings.ToUpper(d.country))
	}
	login := "user-uuid-" + uid + "-is_prem-0"
	d.mu.Lock()
	d.eps, d.auth = eps, "Basic "+base64.StdEncoding.EncodeToString([]byte(login+":"+t.AgentKey))
	d.mu.Unlock()
	return nil
}

func (d *Dialer) keepFresh() {
	t := time.NewTicker(rotateEvery)
	defer t.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		d.refresh(ctx) // on failure the old login stays
		cancel()
	}
}

// DialContext opens a CONNECT tunnel through one of the proxies, trying
// the next if one doesn't answer. Proxies are tried in the same order, so
// a service stays on one IP while it works.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	eps := append([]endpoint(nil), d.eps...)
	auth := d.auth
	d.mu.Unlock()
	sort.Slice(eps, func(i, j int) bool { return eps[i].name < eps[j].name })
	var last error
	for _, ep := range eps {
		c, err := dialOne(ctx, ep, address, auth)
		if err == nil {
			return c, nil
		}
		last = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, last
}

func dialOne(ctx context.Context, ep endpoint, address, auth string) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	raw, err := proxyDial(dctx, "tcp", ep.addr)
	cancel()
	if err != nil {
		return nil, err
	}
	// Hola's proxies are checked against their own name; no SNI is sent,
	// as hola-proxy does, so the name isn't seen on the wire.
	conn := tls.Client(raw, &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("Hola proxy sent no certificate")
			}
			opts := x509.VerifyOptions{DNSName: ep.name, Intermediates: x509.NewCertPool()}
			for _, c := range cs.PeerCertificates[1:] {
				opts.Intermediates.AddCert(c)
			}
			_, err := cs.PeerCertificates[0].Verify(opts)
			return err
		},
	})
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	} else {
		conn.SetDeadline(time.Now().Add(15 * time.Second))
	}
	req := "CONNECT " + address + " HTTP/1.1\r\nHost: " + address + "\r\n"
	if auth != "" {
		req += "Proxy-Authorization: " + auth + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		raw.Close()
		return nil, err
	}
	if err := readConnectReply(conn); err != nil {
		raw.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// readConnectReply reads the answer byte by byte up to the blank line, so
// nothing of the tunnelled stream is swallowed.
func readConnectReply(c net.Conn) error {
	var buf []byte
	b := make([]byte, 1)
	for len(buf) < 8192 {
		if _, err := c.Read(b); err != nil {
			return err
		}
		buf = append(buf, b[0])
		if n := len(buf); n >= 4 && string(buf[n-4:]) == "\r\n\r\n" {
			break
		}
	}
	line, _, _ := strings.Cut(string(buf), "\r\n")
	if f := strings.Fields(line); len(f) < 2 || f[1] != "200" {
		return fmt.Errorf("Hola proxy refused: %s", line)
	}
	return nil
}

func (d *Dialer) Close() error {
	select {
	case <-d.stop:
	default:
		close(d.stop)
	}
	return nil
}

// call asks Hola's API directly, then through its relays.
func call(ctx context.Context, method, u string, q, form url.Values) ([]byte, error) {
	b, err := callWith(ctx, api, method, u, q, form)
	if err == nil || ctx.Err() != nil {
		return b, err
	}
	rs, rerr := getRelays(ctx)
	if rerr != nil {
		return nil, err
	}
	// the relay that worked last first, then others at random
	relayMu.Lock()
	first := goodRelay
	relayMu.Unlock()
	order := mrand.Perm(len(rs))
	tried := 0
	for k := -1; k < len(order) && tried < 10 && ctx.Err() == nil; k++ {
		var r relay
		if k < 0 {
			if first.IP == "" {
				continue
			}
			r = first
		} else if r = rs[order[k]]; r == first {
			continue
		}
		tried++
		ep := endpoint{addr: net.JoinHostPort(r.IP, strconv.Itoa(r.Port)), name: r.Name + ".hola.org"}
		c := apiClient(func(ctx context.Context, _, addr string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			return dialOne(ctx, ep, addr, "")
		})
		if b, e := callWith(ctx, c, method, u, q, form); e == nil {
			relayMu.Lock()
			goodRelay = r
			relayMu.Unlock()
			return b, nil
		}
	}
	return nil, err
}

func callWith(ctx context.Context, c *http.Client, method, u string, q, form url.Values) ([]byte, error) {
	var body io.Reader

	if form != nil {
		body = bytes.NewReader([]byte(form.Encode()))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if q != nil {
		req.URL.RawQuery = q.Encode()
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, errors.New(resp.Status)
	}
	return b, nil
}

// extVersion is the Hola extension's current version, from the Chrome
// store, as the API wants it.
func extVersion(ctx context.Context) string {
	q := url.Values{"prodversion": {"135.0"}, "acceptformat": {"crx2,crx3"},
		"x": {url.Values{"id": {extID}, "uc": {""}}.Encode()}}
	b, err := call(ctx, http.MethodGet, "https://clients2.google.com/service/update2/crx", q, nil)
	if err != nil {
		return extVerDef
	}
	var r struct {
		App struct {
			Check struct {
				Version string `xml:"version,attr"`
			} `xml:"updatecheck"`
		} `xml:"app"`
	}
	if xml.Unmarshal(b, &r) != nil || r.App.Check.Version == "" {
		return extVerDef
	}
	return r.App.Check.Version
}
