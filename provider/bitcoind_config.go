package provider

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/common"

	"github.com/hashicorp/go-hclog"
)

// TLSConfig sets how the client verifies an https endpoint. The zero value verifies the server
// certificate against the system roots.
type TLSConfig struct {
	// CAFile is a PEM file with the CA certificate(s) the server certificate must chain to, for
	// a node with a self-signed or private-CA certificate. The system roots are used when empty.
	CAFile string `json:"caFile"`
	// InsecureSkipVerify turns certificate verification off. Never set it outside tests.
	InsecureSkipVerify bool `json:"insecureSkipVerify"`
}

func (c TLSConfig) isZero() bool {
	return c == TLSConfig{}
}

func (c TLSConfig) build() (*tls.Config, error) {
	//nolint:gosec // InsecureSkipVerify is an explicit opt-in of the config, off by default
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: c.InsecureSkipVerify}

	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("%w: read tls ca file: %w", ErrInvalidConfig, err)
		}

		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%w: tls ca file has no PEM certificate", ErrInvalidConfig)
		}

		cfg.RootCAs = pool
	}

	return cfg, nil
}

// BitcoindConfig configures a BitcoindClient, one per validator or relayer endpoint.
//
// The endpoint may be an own node or a hosted provider. Hosted providers often carry their API
// key in the URL path or query, so the URL is treated as a secret: it is never logged or put in
// an error, and String, GoString, MarshalJSON and LogValue show only scheme and host. The host
// is not a secret: transport errors keep it (as host:port); the path, query, userinfo, user,
// password and cookie contents are what stay hidden.
//
// When the URL holds a secret (userinfo, a path or a query) or credentials are set (user and
// password, or a cookie file), the body of an HTTP error response is not kept at all (only the
// status), and neither is the message of a JSON-RPC error without the request id (only its
// code). The message of a JSON-RPC error with the request id is kept with the secrets replaced
// by "[redacted]": the fragments of the URL (userinfo, every path segment, the query and its
// values) and the user, password and basic-auth token sent with that request, raw and escaped.
// A node's reason such as "min relay fee not met" survives. A short path segment or
// credential is scrubbed wherever it occurs in the message, which can garble the reason (a
// password "1" turns "141 < 1000" into "[redacted]4[redacted] < [redacted]000"); the kind of the
// error is decided before scrubbing and is not affected.
type BitcoindConfig struct {
	// URL is the JSON-RPC endpoint, for example "http://127.0.0.1:8332" or "https://host/key".
	URL string `json:"url"`
	// User and Password are sent as HTTP basic auth (the node's rpcuser/rpcpassword).
	User     string `json:"user"`
	Password string `json:"password"`
	// CookieFile is the node's .cookie file ("__cookie__:<token>"), an alternative to
	// User/Password. It is read again for every request, as the node rewrites it on restart.
	CookieFile string `json:"cookieFile"`
	// TLS configures verification of an https endpoint.
	TLS TLSConfig `json:"tls"`
	// RPS caps the requests per second to the endpoint; 0 means no cap.
	RPS int `json:"rps"`
	// Retry sets the timeout per attempt and the retries.
	Retry RetryConfig `json:"retry"`
	// ScanTimeout bounds one scantxoutset attempt (GetUtxos), which walks the whole UTXO set
	// and takes far longer than other calls. Default 5 minutes. A scan that runs out of time is
	// aborted on the node and not retried.
	ScanTimeout time.Duration `json:"scanTimeout"`
	// Network is the chain the node follows. It decides from which height the BIP141 witness
	// commitment is enforced in GetBlock (mainnet: 481824; the other networks from the genesis
	// block). Before SegWit activated a coinbase output that looks like a commitment is ordinary
	// data. Required: one of common.SupportedNetworks().
	Network common.Network `json:"network"`
	// MaxFeeRate is the fee rate in sat/vB above which an estimate is refused as invalid.
	// DefaultMaxFeeRate when zero.
	MaxFeeRate FeeRate `json:"maxFeeRate"`
	// MaxResponseBytes caps the size of a response. DefaultMaxRPCResponseBytes when zero.
	MaxResponseBytes int64 `json:"maxResponseBytes"`
	// AllowInsecureHTTP permits credentials, or a URL path or query that may hold an API key,
	// over plain http to a host that is not loopback. Without it such a config is refused,
	// because anyone on the path could read the secret.
	AllowInsecureHTTP bool `json:"allowInsecureHttp"`

	// HTTPClient replaces the HTTP client the backend builds (tests, custom transports). TLS
	// and RPS then have no effect.
	HTTPClient *http.Client `json:"-"`
	// Logger receives retry reports and 429 reports; hclog's null logger when nil.
	Logger hclog.Logger `json:"-"`
}

// String shows the config without credentials.
func (c BitcoindConfig) String() string {
	return fmt.Sprintf("BitcoindConfig{host: %s, auth: %t, tls: %t, rps: %d}",
		hostOf(c.URL), c.User != "" || c.CookieFile != "", !c.TLS.isZero(), c.RPS)
}

// MarshalJSON writes the config with the URL cut to scheme and host and the user and password
// replaced by a marker, so a marshalled config (a log line, a debug dump) holds no secret. It is
// output for people only: do not persist it, a config read back from it is refused by
// NewBitcoindClient. Unmarshalling reads the fields as they are.
func (c BitcoindConfig) MarshalJSON() ([]byte, error) {
	type plain BitcoindConfig // drops the methods: no recursion

	redacted := plain(c)
	redacted.URL = redactURL(c.URL)
	redacted.User = redactSecret(c.User)
	redacted.Password = redactSecret(c.Password)

	return json.Marshal(redacted)
}

// LogValue makes slog print String() instead of the fields.
func (c BitcoindConfig) LogValue() slog.Value {
	return slog.StringValue(c.String())
}

// GoString is String, so %#v does not print credentials either.
func (c BitcoindConfig) GoString() string {
	return c.String()
}

// validate checks the config; the error never quotes the URL or the credentials.
func (c BitcoindConfig) validate() error {
	if err := rejectRedacted(c.URL, c.User, c.Password); err != nil {
		return err
	}

	u, err := parseHTTPURL(c.URL)
	if err != nil {
		return fmt.Errorf("%w: url: %w", ErrInvalidConfig, err)
	}

	hasBasic := c.User != "" || c.Password != ""

	if hasBasic && c.CookieFile != "" {
		return fmt.Errorf("%w: set either user/password or cookieFile, not both", ErrInvalidConfig)
	}

	if hasBasic && c.User == "" {
		return fmt.Errorf("%w: password set without user", ErrInvalidConfig)
	}

	if !c.TLS.isZero() && u.Scheme != schemeHTTPS {
		return fmt.Errorf("%w: tls settings need an https url", ErrInvalidConfig)
	}

	if c.RPS < 0 || c.ScanTimeout < 0 || c.MaxFeeRate < 0 || c.MaxResponseBytes < 0 {
		return fmt.Errorf("%w: rps, scanTimeout, maxFeeRate and maxResponseBytes must not be negative", ErrInvalidConfig)
	}

	if !slices.Contains(common.SupportedNetworks(), c.Network) {
		return fmt.Errorf("%w: network %q must be one of %v", ErrInvalidConfig, c.Network, common.SupportedNetworks())
	}

	hasSecret := c.hasCredentials()

	return checkTransportSecurity(u, hasSecret, c.AllowInsecureHTTP)
}

// authorization returns the user and password to send, reading the cookie file when set.
func (c BitcoindConfig) authorization() (user, password string, ok bool, err error) {
	if c.CookieFile != "" {
		raw, err := os.ReadFile(c.CookieFile)
		if err != nil {
			return "", "", false, fmt.Errorf("read cookie file: %w", err)
		}

		user, password, found := strings.Cut(strings.TrimSpace(string(raw)), ":")
		if !found {
			return "", "", false, fmt.Errorf("cookie file is not in user:password form")
		}

		return user, password, true, nil
	}

	if c.User != "" {
		return c.User, c.Password, true, nil
	}

	return "", "", false, nil
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "?"
	}

	return u.Host
}

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

// parseHTTPURL parses an absolute http or https URL. The error does not quote the URL.
func parseHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) || u.Host == "" {
		return nil, errors.New("must be an absolute http(s) URL")
	}

	return u, nil
}

// checkTransportSecurity refuses a secret (credentials, or an API key that sits in the URL path
// or query) on plain http to a host that is not loopback.
func checkTransportSecurity(u *url.URL, hasSecret, allowInsecure bool) error {
	if u.Scheme != schemeHTTP || allowInsecure || isLoopbackHost(u.Hostname()) {
		return nil
	}

	if hasSecret || urlHasSecret(u) {
		return fmt.Errorf("%w: credentials or an API key over plain http to a remote host; "+
			"use https or set allowInsecureHttp", ErrInvalidConfig)
	}

	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// urlHasSecret reports whether u may carry a secret: userinfo, a path beyond the root (an API
// key or a wallet name) or a query. It is the rule redactURL and checkTransportSecurity use.
func urlHasSecret(u *url.URL) bool {
	return u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != ""
}

// hasCredentials reports whether the config sends credentials: user and password or a cookie.
func (c BitcoindConfig) hasCredentials() bool {
	return c.User != "" || c.Password != "" || c.CookieFile != ""
}

// credentialSecrets returns the forms in which the credentials of one request may be echoed:
// the user, the password, "user:password" and the basic-auth token.
func credentialSecrets(user, password string) []string {
	pair := user + ":" + password

	return []string{user, password, pair, base64.StdEncoding.EncodeToString([]byte(pair))}
}

// newScrubber returns a replacer that removes the secret fragments of u (userinfo, every path
// segment, the query string and its values) and the extra secrets (plain text, such as
// credentials) from a text, in raw, path-escaped and query-escaped form, or nil when there are
// none.
func newScrubber(u *url.URL, extra ...string) *strings.Replacer {
	seen := map[string]bool{}

	var fragments []string

	keep := func(forms ...string) {
		for _, f := range forms {
			if f != "" && !seen[f] {
				seen[f] = true
				fragments = append(fragments, f)
			}
		}
	}

	// addPlain adds a secret given as plain text (a credential, decoded userinfo) and its
	// escaped forms. It is not unescaped: a '%' in a password is a literal '%'.
	addPlain := func(plain string) {
		keep(plain, url.PathEscape(plain), url.QueryEscape(plain))
	}

	// add adds a fragment as written in the URL (escaped) and the forms of its decodings: a '+'
	// stands for a space in a query and for itself in a path.
	add := func(raw string) {
		keep(raw)

		for _, unescape := range []func(string) (string, error){url.PathUnescape, url.QueryUnescape} {
			if plain, err := unescape(raw); err == nil {
				addPlain(plain)
			}
		}
	}

	if u.User != nil {
		// the HTTP client sends the userinfo as basic auth, also without a password
		password, _ := u.User.Password()
		for _, secret := range credentialSecrets(u.User.Username(), password) {
			addPlain(secret)
		}
	}

	for _, segment := range strings.Split(u.EscapedPath(), "/") {
		add(segment)
	}

	add(u.RawQuery)

	for _, secret := range extra {
		addPlain(secret)
	}

	for _, pair := range strings.Split(u.RawQuery, "&") {
		if _, value, found := strings.Cut(pair, "="); found {
			add(value) // the value as it was written in the URL
		}
	}

	for _, values := range u.Query() {
		for _, value := range values {
			add(value)
		}
	}

	if len(fragments) == 0 {
		return nil
	}

	// longest first, so a fragment that contains another is replaced whole
	sort.Slice(fragments, func(i, j int) bool { return len(fragments[i]) > len(fragments[j]) })

	pairs := make([]string, 0, 2*len(fragments))
	for _, f := range fragments {
		pairs = append(pairs, f, redactedMarker)
	}

	return strings.NewReplacer(pairs...)
}

// redactURL keeps scheme and host of rawURL, the only parts that are not secret, and marks a
// URL that had more (userinfo, path or query) with a "/[redacted]" path, so a redacted URL is
// never a working one (see rejectRedacted).
func redactURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return redactedMarker
	}

	out := u.Scheme + "://" + u.Host
	if urlHasSecret(u) {
		out += "/" + redactedMarker
	}

	return out
}

const redactedMarker = "[redacted]"

// rejectRedacted fails when a value is the output of the redaction: a config that was
// marshalled, written to a file and read back would otherwise fail later with a confusing
// authentication error.
func rejectRedacted(values ...string) error {
	for _, v := range values {
		if strings.Contains(v, redactedMarker) {
			return fmt.Errorf("%w: value is the redacted form of a config; MarshalJSON output is not "+
				"for storing, write the real configuration", ErrInvalidConfig)
		}
	}

	return nil
}

func redactSecret(s string) string {
	if s == "" {
		return ""
	}

	return redactedMarker
}
