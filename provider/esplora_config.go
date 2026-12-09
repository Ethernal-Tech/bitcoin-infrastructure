package provider

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/hashicorp/go-hclog"
)

// DefaultEsploraRPS is the request rate EsploraConfig.RPS defaults to. Public Esplora and
// mempool.space instances limit anonymous clients to a few requests per second.
const DefaultEsploraRPS = 5

// Default response caps in bytes.
const (
	// DefaultMaxRPCResponseBytes is enough for a verbosity-3 block of 4 MWU.
	DefaultMaxRPCResponseBytes = 64 << 20
	// DefaultMaxEsploraResponseBytes is enough for the UTXO list of an address.
	DefaultMaxEsploraResponseBytes = 32 << 20
)

// EsploraConfig configures an EsploraClient.
//
// A key carried in the URL path or query is a secret: it is never logged or put in an error,
// and String, GoString, MarshalJSON and LogValue show only scheme and host. The host is not a
// secret: transport errors keep it.
type EsploraConfig struct {
	// BaseURL is the API root, for example "https://mempool.space/api" or
	// "https://blockstream.info/api" (testnet: ".../testnet4/api"). Redirects are not followed
	// (a redirect would send the request, and a key in it, to another host): use the final URL,
	// not one that redirects.
	BaseURL string `json:"baseUrl"`
	// RPS caps the requests per second across all calls. DefaultEsploraRPS when zero.
	RPS int `json:"rps"`
	// Retry sets the timeout per attempt and the retries; there is no other client timeout.
	Retry RetryConfig `json:"retry"`
	// MaxFeeRate is the fee rate in sat/vB above which an estimate is refused as invalid.
	// DefaultMaxFeeRate when zero.
	MaxFeeRate FeeRate `json:"maxFeeRate"`
	// MaxResponseBytes caps the size of a response. DefaultMaxEsploraResponseBytes when zero.
	MaxResponseBytes int64 `json:"maxResponseBytes"`
	// AllowInsecureHTTP permits an API key in the URL path or query over plain http to a host
	// that is not loopback. Without it such a config is refused.
	AllowInsecureHTTP bool `json:"allowInsecureHttp"`

	// HTTPClient replaces the rate-limited client of common (tests, custom transports); RPS
	// then has no effect.
	HTTPClient *http.Client `json:"-"`
	// Logger receives retry reports and 429 reports; hclog's null logger when nil.
	Logger hclog.Logger `json:"-"`
}

// String shows the config without the URL path, which may hold an API key.
func (c EsploraConfig) String() string {
	return fmt.Sprintf("EsploraConfig{host: %s, rps: %d}", hostOf(c.BaseURL), c.RPS)
}

// GoString is String, so %#v does not print the URL either.
func (c EsploraConfig) GoString() string {
	return c.String()
}

// MarshalJSON writes the config with the URL cut to scheme and host. It is output for people
// only: do not persist it, a config read back from it is refused by NewEsploraClient.
func (c EsploraConfig) MarshalJSON() ([]byte, error) {
	type plain EsploraConfig // drops the methods: no recursion

	redacted := plain(c)
	redacted.BaseURL = redactURL(c.BaseURL)

	return json.Marshal(redacted)
}

// LogValue makes slog print String() instead of the fields.
func (c EsploraConfig) LogValue() slog.Value {
	return slog.StringValue(c.String())
}

// validate checks the config and returns the base URL as configured; the client trims a trailing
// slash of the path itself when it joins a route (see EsploraClient.requestURL).
func (c EsploraConfig) validate() (string, error) {
	if err := rejectRedacted(c.BaseURL); err != nil {
		return "", err
	}

	u, err := parseHTTPURL(c.BaseURL)
	if err != nil {
		return "", fmt.Errorf("%w: baseUrl: %w", ErrInvalidConfig, err)
	}

	if c.RPS < 0 || c.MaxFeeRate < 0 || c.MaxResponseBytes < 0 {
		return "", fmt.Errorf("%w: rps, maxFeeRate and maxResponseBytes must not be negative", ErrInvalidConfig)
	}

	if err := checkTransportSecurity(u, false, c.AllowInsecureHTTP); err != nil {
		return "", err
	}

	return c.BaseURL, nil
}
