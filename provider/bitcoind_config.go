package provider

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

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
// key in the URL, so the URL is treated as a secret: it is never logged or put in an error, and
// String and GoString show only its host.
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

// GoString is String, so %#v does not print credentials either.
func (c BitcoindConfig) GoString() string {
	return c.String()
}

// validate checks the config; the error never quotes the URL or the credentials.
func (c BitcoindConfig) validate() error {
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

	if c.RPS < 0 {
		return fmt.Errorf("%w: rps must not be negative", ErrInvalidConfig)
	}

	return nil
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
