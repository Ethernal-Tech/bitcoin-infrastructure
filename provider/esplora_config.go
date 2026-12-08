package provider

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/go-hclog"
)

// DefaultEsploraRPS is the request rate EsploraConfig.RPS defaults to. Public Esplora and
// mempool.space instances limit anonymous clients to a few requests per second.
const DefaultEsploraRPS = 5

// EsploraConfig configures an EsploraClient.
type EsploraConfig struct {
	// BaseURL is the API root, for example "https://mempool.space/api" or
	// "https://blockstream.info/api" (testnet: ".../testnet4/api"). A key carried in the URL is
	// never logged or put in an error.
	BaseURL string `json:"baseUrl"`
	// RPS caps the requests per second across all calls. DefaultEsploraRPS when zero.
	RPS int `json:"rps"`
	// Retry sets the timeout per attempt and the retries. The HTTP client of common also ends
	// every request after 15s.
	Retry RetryConfig `json:"retry"`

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

// validate checks the config and returns the base URL without a trailing slash.
func (c EsploraConfig) validate() (string, error) {
	if _, err := parseHTTPURL(c.BaseURL); err != nil {
		return "", fmt.Errorf("%w: baseUrl: %w", ErrInvalidConfig, err)
	}

	if c.RPS < 0 {
		return "", fmt.Errorf("%w: rps must not be negative", ErrInvalidConfig)
	}

	return strings.TrimRight(c.BaseURL, "/"), nil
}
