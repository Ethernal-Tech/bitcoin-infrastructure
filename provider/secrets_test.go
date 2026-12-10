package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// syncBuffer is a log sink that can be read while the logger writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func TestEsploraRateLimitLogHasNoURLPath(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)

			return
		}

		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(srv.Close)

	logs := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug})

	// the default HTTP client of the backend, with an API key in the base URL path
	client, err := provider.NewEsploraClient(provider.EsploraConfig{
		BaseURL: srv.URL + "/v1/SECRETKEY123/api", RPS: 100, Retry: fastRetry, Logger: logger,
	})
	require.NoError(t, err)

	_, err = client.GetUtxos(context.Background(), "bc1qsomeaddress")
	require.NoError(t, err)

	out := logs.String()
	require.Contains(t, out, "request rate limited (429)")
	require.Contains(t, out, "GET /address/:addr/utxo")
	require.NotContains(t, out, "SECRETKEY123")
	require.NotContains(t, out, "bc1qsomeaddress")
}

func TestEsploraErrorsDoNotLeakKey(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]int{"server error": http.StatusServiceUnavailable, "client error": http.StatusBadRequest} {
		esplora := newMockEsplora(t, func(esploraReq, int) (int, string) { return status, "no" })

		_, err := newTestEsplora(t, esplora.URL+"/SECRETKEY123/api").GetUtxos(context.Background(), "bc1q")
		require.Error(t, err, name)
		require.NotContains(t, err.Error(), "SECRETKEY123", name)
	}
}

func TestSecretsAreRedacted(t *testing.T) {
	t.Parallel()

	const (
		key      = "SECRETKEY123"
		password = "hunter2"
		user     = "alice"
	)

	bitcoindCfg := provider.BitcoindConfig{
		Network: "regtest",
		URL:     "https://node.example:8332/v2/" + key + "?token=" + key, User: user, Password: password,
	}
	esploraCfg := provider.EsploraConfig{BaseURL: "https://api.example/" + key + "/api"}

	bitcoindClient, err := provider.NewBitcoindClient(bitcoindCfg)
	require.NoError(t, err)

	esploraClient, err := provider.NewEsploraClient(esploraCfg)
	require.NoError(t, err)

	var slogOut bytes.Buffer

	logger := slog.New(slog.NewTextHandler(&slogOut, nil))
	logger.Info("config", "bitcoind", bitcoindCfg, "esplora", esploraCfg)

	marshalled := func(v any) string {
		raw, err := json.Marshal(v)
		require.NoError(t, err)

		return string(raw)
	}

	for name, out := range map[string]string{
		"bitcoind json":       marshalled(bitcoindCfg),
		"bitcoind json ptr":   marshalled(&bitcoindCfg),
		"esplora json":        marshalled(esploraCfg),
		"nested json":         marshalled(map[string]any{"cfg": bitcoindCfg, "list": []provider.EsploraConfig{esploraCfg}}),
		"slog":                slogOut.String(),
		"bitcoind client %+v": fmt.Sprintf("%+v", bitcoindClient),
		"bitcoind client %#v": fmt.Sprintf("%#v", bitcoindClient),
		"bitcoind client %v":  fmt.Sprintf("%v", bitcoindClient),
		"esplora client %+v":  fmt.Sprintf("%+v", esploraClient),
		"esplora client %#v":  fmt.Sprintf("%#v", esploraClient),
		"esplora config %+v":  fmt.Sprintf("%+v", esploraCfg),
		"bitcoind config %+v": fmt.Sprintf("%+v", bitcoindCfg),
		"bitcoind config %#v": fmt.Sprintf("%#v", bitcoindCfg),
		"bitcoind config ptr": fmt.Sprintf("%+v", &bitcoindCfg),
	} {
		require.NotContains(t, out, key, name)
		require.NotContains(t, out, password, name)
		require.NotContains(t, out, user+"\"", name)
		require.Contains(t, out, "example", name, "the host stays visible")
	}

	// Redaction is for output only: a config is still read as written.
	var read provider.BitcoindConfig

	require.NoError(t, json.Unmarshal([]byte(`{"network":"regtest","url":"https://h/k","user":"u","password":"p","rps":3}`), &read))
	require.Equal(t, provider.BitcoindConfig{Network: "regtest", URL: "https://h/k", User: "u", Password: "p", RPS: 3}, read)
}

func TestInsecureHTTPIsRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		cfg provider.BitcoindConfig
		ok  bool
	}{
		"remote http with basic auth":  {provider.BitcoindConfig{Network: "regtest", URL: "http://node.example:8332", User: "u", Password: "p"}, false},
		"remote http with userinfo":    {provider.BitcoindConfig{Network: "regtest", URL: "http://u:p@node.example:8332"}, false},
		"remote http with a key path":  {provider.BitcoindConfig{Network: "regtest", URL: "http://node.example/KEY"}, false},
		"remote http with a key query": {provider.BitcoindConfig{Network: "regtest", URL: "http://node.example/?apikey=KEY"}, false},
		"remote http with a cookie":    {provider.BitcoindConfig{Network: "regtest", URL: "http://node.example", CookieFile: "/x"}, false},
		"remote http opted in":         {provider.BitcoindConfig{Network: "regtest", URL: "http://node.example", User: "u", Password: "p", AllowInsecureHTTP: true}, true},
		"remote http without secrets":  {provider.BitcoindConfig{Network: "regtest", URL: "http://node.example:8332"}, true},
		"loopback ip":                  {provider.BitcoindConfig{Network: "regtest", URL: "http://127.0.0.1:8332", User: "u", Password: "p"}, true},
		"loopback ipv6":                {provider.BitcoindConfig{Network: "regtest", URL: "http://[::1]:8332", User: "u", Password: "p"}, true},
		"localhost":                    {provider.BitcoindConfig{Network: "regtest", URL: "http://localhost:8332/key", User: "u", Password: "p"}, true},
		"remote https":                 {provider.BitcoindConfig{Network: "regtest", URL: "https://node.example/KEY", User: "u", Password: "p"}, true},
	} {
		_, err := provider.NewBitcoindClient(tc.cfg)
		if tc.ok {
			require.NoError(t, err, name)
		} else {
			require.ErrorIs(t, err, provider.ErrInvalidConfig, name)
		}
	}

	for name, tc := range map[string]struct {
		cfg provider.EsploraConfig
		ok  bool
	}{
		"remote http with key path": {provider.EsploraConfig{BaseURL: "http://api.example/KEY/api"}, false},
		"opted in":                  {provider.EsploraConfig{BaseURL: "http://api.example/KEY/api", AllowInsecureHTTP: true}, true},
		"loopback":                  {provider.EsploraConfig{BaseURL: "http://127.0.0.1:3000/api"}, true},
		"https":                     {provider.EsploraConfig{BaseURL: "https://api.example/KEY/api"}, true},
	} {
		_, err := provider.NewEsploraClient(tc.cfg)
		if tc.ok {
			require.NoError(t, err, name)
		} else {
			require.ErrorIs(t, err, provider.ErrInvalidConfig, name)
		}
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32

	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(target.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: "regtest",
		URL:     redirector.URL, User: "u", Password: "secret", Retry: fastRetry,
	})
	require.NoError(t, err)

	_, err = client.GetBestBlockHash(context.Background())

	var statusErr *provider.HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusTemporaryRedirect, statusErr.StatusCode)
	require.Zero(t, hits.Load(), "the credentials were sent to the redirect target")

	esplora, err := provider.NewEsploraClient(provider.EsploraConfig{BaseURL: redirector.URL, RPS: 100, Retry: fastRetry})
	require.NoError(t, err)

	_, err = esplora.GetUtxos(context.Background(), "bc1q")
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusTemporaryRedirect, statusErr.StatusCode)
	require.Zero(t, hits.Load())
}

func TestInsecureSkipVerifyIsLogged(t *testing.T) {
	t.Parallel()

	logs := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug})

	_, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: "regtest",
		URL:     "https://node.example/SECRETKEY123", TLS: provider.TLSConfig{InsecureSkipVerify: true}, Logger: logger,
	})
	require.NoError(t, err)
	require.Contains(t, logs.String(), "certificate verification is turned off")
	require.NotContains(t, logs.String(), "SECRETKEY123")
}

// MarshalJSON output is for people: a config read back from it is refused, not used with its
// redacted values.
func TestRedactedConfigIsRefused(t *testing.T) {
	t.Parallel()

	bitcoind := provider.BitcoindConfig{Network: "regtest", URL: "https://node.example/SECRETKEY123", User: "alice", Password: "hunter2"}
	esplora := provider.EsploraConfig{BaseURL: "https://api.example/SECRETKEY123/api"}

	raw, err := json.Marshal(bitcoind)
	require.NoError(t, err)

	var readBack provider.BitcoindConfig

	require.NoError(t, json.Unmarshal(raw, &readBack))

	_, err = provider.NewBitcoindClient(readBack)
	require.ErrorIs(t, err, provider.ErrInvalidConfig)

	raw, err = json.Marshal(esplora)
	require.NoError(t, err)

	var readBackEsplora provider.EsploraConfig

	require.NoError(t, json.Unmarshal(raw, &readBackEsplora))

	_, err = provider.NewEsploraClient(readBackEsplora)
	require.ErrorIs(t, err, provider.ErrInvalidConfig)

	// each secret on its own
	for name, cfg := range map[string]provider.BitcoindConfig{
		"user":     {Network: "regtest", URL: "https://node.example", User: "[redacted]", Password: "p"},
		"password": {Network: "regtest", URL: "https://node.example", User: "u", Password: "[redacted]"},
		"url":      {Network: "regtest", URL: "https://node.example/[redacted]"},
	} {
		_, err = provider.NewBitcoindClient(cfg)
		require.ErrorIs(t, err, provider.ErrInvalidConfig, name)
	}

	// a URL without secret parts stays valid through the round trip
	plain, err := json.Marshal(provider.BitcoindConfig{Network: "regtest", URL: "https://node.example:8332"})
	require.NoError(t, err)

	var plainRead provider.BitcoindConfig

	require.NoError(t, json.Unmarshal(plain, &plainRead))

	_, err = provider.NewBitcoindClient(plainRead)
	require.NoError(t, err)
}
