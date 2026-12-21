package api

import (
	"encoding/base64"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/kodestar/audiosilo-server/internal/config"
)

// PairingPayload is returned by the redeem/pair endpoints so a client can render
// a QR code (PNGDataURI) or deep-link directly. The QR encodes WebURL: an HTTPS
// link to the embedded web player's connect route, which exchanges the pairing
// token. A phone's camera opens it in the browser: the store apps claim no
// domain (a self-hosted server's domain is its own), so only the app's own
// scanner (Scan a QR code) pairs the app; a server whose app_links config names
// a build that claims its domain is the exception. URI is the custom-scheme
// equivalent for an explicit "Open in app" action (custom schemes are not
// domain-bound, so they launch an installed app on any self-hosted domain). The pairing token is as redeemable as
// its origin: redeemed from an invite it inherits the invite's uses and expiry (one
// QR can pair several devices); from a recovery code it carries a short TTL of its
// own; from /auth/pair or the demo flow it is single-use and lasts pairingTTL
// (/auth/pair's ttl_seconds can shorten it: pairTTL).
type PairingPayload struct {
	ServerName string `json:"server_name"`
	// ServerID is the server's stable id (GET /server's server_id), also carried
	// by URI and WebURL as sid=, so an app that falls back to the link's home
	// address can check the server answering there is this one before it sends
	// the token (over plain http, where any box on a foreign network may hold the
	// same private address).
	ServerID     string   `json:"server_id"`
	BaseURL      string   `json:"base_url"`
	PairingToken string   `json:"pairing_token"`
	URI          string   `json:"uri"`     // audiosilo://connect?... custom-scheme deep link
	WebURL       string   `json:"web_url"` // https://<base>/web/connect?token=... (encoded in the QR)
	PNGDataURI   string   `json:"qr_png_data_uri"`
	Links        AppLinks `json:"links"`
	// CodeExpiresAt/UsesRemaining describe the parent invite when the token was
	// minted by redeeming one, so the connect page can say how far the QR goes.
	// Advisory: concurrent exchanges may consume uses after the redeem. Empty/nil
	// for recovery codes, /auth/pair and demo tokens (and nil = unlimited).
	CodeExpiresAt string `json:"code_expires_at,omitempty"`
	UsesRemaining *int   `json:"uses_remaining,omitempty"`
	// Admin is set (and true) when the code being redeemed (/auth/redeem: an
	// invite, or a recovery code) pairs an admin's account, so the connect page
	// offers the console only to an admin. Absent for a listener's code and for
	// every other pairing (/auth/pair, the demo).
	Admin bool `json:"admin,omitempty"`
	// Addresses is the server's home and away addresses (the `addresses`
	// capability), also carried by URI and WebURL as home=/away= params; nil when
	// neither is known.
	Addresses *Addresses `json:"addresses,omitempty"`
}

// Addresses is the server's address on the household network (Home) and the one
// that works from anywhere (Away, the public_url). A native app pairs with either
// and switches to Home when it can reach it. Either may be empty.
type Addresses struct {
	Home string `json:"home,omitempty"`
	Away string `json:"away,omitempty"`
}

// addresses is the server's home and away addresses as seen from r: the
// configured lan_url and public_url, else a home address derived from the
// request's own Host when that is a home-network one (config.Addresses).
// A proxied request (one carrying any forwarding header) derives no home
// address because its Host and scheme can describe the proxy's upstream
// connection (a container name, a bridge IP, plain HTTP behind TLS).
func (a *API) addresses(r *http.Request) Addresses {
	host := r.Host
	if proxied(r) {
		host = ""
	}
	home, away := a.config().Addresses(requestScheme(r), host)
	return Addresses{Home: home, Away: away}
}

// proxied reports whether r passed through a reverse proxy: it carries a
// forwarding header. A device on the home network talking to the server
// directly sends none.
func proxied(r *http.Request) bool {
	for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// pairingAddresses is addresses for a pairing payload: nil when both are empty.
func (a *API) pairingAddresses(r *http.Request) *Addresses {
	if ad := a.addresses(r); ad != (Addresses{}) {
		return &ad
	}
	return nil
}

// query is the addresses as link params (home=, away=), only those set; "" for
// none, else a leading "&" so it appends to a link's existing query.
func (ad *Addresses) query() string {
	if ad == nil {
		return ""
	}
	v := url.Values{}
	if ad.Home != "" {
		v.Set("home", ad.Home)
	}
	if ad.Away != "" {
		v.Set("away", ad.Away)
	}
	if len(v) == 0 {
		return ""
	}
	return "&" + v.Encode()
}

// sidQuery is the server's id as a link param ("&sid=..."), "" for a server
// without one (the launcher always mints it; only a bare test config lacks it).
func sidQuery(id string) string {
	if id == "" {
		return ""
	}
	return "&" + url.Values{"sid": {id}}.Encode()
}

// AppLinks points clients at the ways to connect: this server's web player and
// console, and where to get the app (the App Store, Google Play, and the APK
// on the player's GitHub releases for an Android phone without Play; APK is
// additive). The connect page (internal/web/assets/index.html) shows the same
// store links before any redeem.
type AppLinks struct {
	Web     string `json:"web"`
	Admin   string `json:"admin"`
	IOS     string `json:"ios,omitempty"`
	Android string `json:"android,omitempty"`
	APK     string `json:"apk,omitempty"`
}

// Where to get the AudioSilo app. The APK link is the player's latest GitHub
// release page, not a file, so it never names a stale version.
const (
	appStoreURL   = "https://apps.apple.com/us/app/audiosilo/id6783431375"
	googlePlayURL = "https://play.google.com/store/apps/details?id=app.audiosilo"
	apkReleaseURL = "https://github.com/KodeStar/audiosilo-frontend/releases/latest"
)

// inviteURL builds the shareable copy-invite link. The auth code rides in the URL
// fragment so it never reaches the server (and so never lands in access logs): the
// connect page reads it client-side and redeems via POST.
func (a *API) inviteURL(r *http.Request, code string) string {
	return a.baseURL(r) + "/connect#code=" + code
}

// externalHTTPS is an invite display hint: the link reaches the server through
// external TLS (an HTTPS public URL, or HTTPS a trusted proxy reports), so the
// console skips its self-signed certificate notice. It is not "baseURL is
// https": a home-HTTP server's https base is its own self-signed certificate.
func (a *API) externalHTTPS(r *http.Request) bool {
	cfg := a.config()
	if cfg.PublicURL != "" {
		u, err := url.Parse(cfg.PublicURL)
		return err == nil && u.Scheme == "https"
	}
	return trustedProxyHTTPS(r, cfg.proxies)
}

// trustedProxyHTTPS reports whether r came from a trusted_proxies peer that
// says, unambiguously, that the client used HTTPS: X-Forwarded-Proto when the
// proxy sends it, else a single RFC 7239 Forwarded element (quoted values
// included). An untrusted peer's headers count for nothing.
func trustedProxyHTTPS(r *http.Request, proxies []*net.IPNet) bool {
	if !isTrusted(peerIP(r.RemoteAddr), proxies) {
		return false
	}
	if proto := r.Header.Values("X-Forwarded-Proto"); len(proto) > 0 {
		return len(proto) == 1 && strings.EqualFold(strings.TrimSpace(proto[0]), "https")
	}
	if forwarded := r.Header.Values("Forwarded"); len(forwarded) == 1 {
		_, params, err := mime.ParseMediaType("forwarded;" + forwarded[0])
		return err == nil && strings.EqualFold(params["proto"], "https")
	}
	return false
}

// baseURL is the base of the links a person opens (pairing, invites): PublicURL
// when configured, else a trusted proxy that reports HTTPS (trustedProxyHTTPS)
// gives an https base at the request's Host, so those links skip the proxy's
// http to https redirect; else directBaseURL.
func (a *API) baseURL(r *http.Request) string {
	cfg := a.config()
	if cfg.PublicURL == "" && trustedProxyHTTPS(r, cfg.proxies) {
		return "https://" + r.Host
	}
	return a.directBaseURL(r)
}

// directBaseURL is baseURL without a trusted proxy's word on the scheme:
// PublicURL when configured, else derived from the request's own connection. A
// server that serves home HTTP is still an https server: a request that came
// over plain HTTP gets the https base (the same port answers TLS; a Host
// without a port came in on 80), and the http address rides only as the home
// one (config.Addresses), so a link copied from a console opened over http
// doesn't take every browser that opens it to plain HTTP. A proxied request's
// port-less Host is the proxy's own address, so it keeps https's default port
// (where a proxy terminates TLS) rather than 80, which never answers TLS on a
// proxy.
func (a *API) directBaseURL(r *http.Request) string {
	cfg := a.config()
	if u := cfg.PublicURL; u != "" {
		return strings.TrimRight(u, "/")
	}
	if r.TLS == nil && cfg.ServesHomeHTTP() {
		if proxied(r) {
			return "https://" + r.Host
		}
		return "https://" + config.HostWithPort(r.Host, "80")
	}
	return requestScheme(r) + "://" + r.Host
}

// clientScheme is the scheme the client used to reach r's Host: https when a
// trusted proxy reports it (trustedProxyHTTPS, which baseURL follows too),
// else the connection's own (requestScheme).
func clientScheme(r *http.Request, proxies []*net.IPNet) string {
	if trustedProxyHTTPS(r, proxies) {
		return "https"
	}
	return requestScheme(r)
}

// requestScheme is the scheme r arrived over: https on a TLS connection, else http.
func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// buildPairing constructs the pairing payload (and QR PNG) for a token.
func (a *API) buildPairing(r *http.Request, token string) (*PairingPayload, error) {
	cfg := a.config()
	base := a.baseURL(r)
	addrs := a.pairingAddresses(r)
	// HTTPS handoff encoded in the QR: the app's own scanner reads the token from
	// it; a phone's camera opens the embedded web player's connect route, which
	// exchanges the pairing token (the native app only when a build claims this
	// domain: app_links).
	// The home/away params come after the existing ones, so a link without them
	// reads exactly as before (older clients ignore params they don't know).
	// sid= (the server's id) comes last, after them.
	tail := addrs.query() + sidQuery(cfg.ServerID)
	webURL := base + "/web/connect?" + url.Values{"token": {token}}.Encode() + tail
	// Custom-scheme deep link for an explicit "Open in app" button. Custom schemes
	// are not domain-bound, so this launches an installed app on any self-hosted
	// domain. How many devices can exchange the token is governed by its origin
	// (see PairingPayload): an invite-derived token honors the invite's uses.
	appURI := "audiosilo://connect?" + url.Values{
		"server": {base},
		"token":  {token},
	}.Encode() + tail

	png, err := qrcode.Encode(webURL, qrcode.Medium, 512)
	if err != nil {
		return nil, err
	}
	return &PairingPayload{
		ServerName:   cfg.DisplayName(),
		ServerID:     cfg.ServerID,
		BaseURL:      base,
		PairingToken: token,
		URI:          appURI,
		WebURL:       webURL,
		PNGDataURI:   "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		Addresses:    addrs,
		Links: AppLinks{
			Web:     base + "/web",
			Admin:   base + "/admin",
			IOS:     appStoreURL,
			Android: googlePlayURL,
			APK:     apkReleaseURL,
		},
	}, nil
}
