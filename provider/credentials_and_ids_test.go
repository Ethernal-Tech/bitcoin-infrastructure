package provider_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

// answerNode answers every call with the status and body reply builds from the request id and
// the Authorization header.
func answerNode(t *testing.T, reply func(id, auth string) (int, string)) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body := reply(requestID(t, r), r.Header.Get("Authorization"))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	return srv
}

func writeCookie(t *testing.T, path, token string) {
	t.Helper()

	require.NoError(t, os.WriteFile(path, []byte("__cookie__:"+token), 0o600))
}

// credentialConfigs returns a config per kind of credential, on a URL without any secret, with
// the secrets each one sends.
func credentialConfigs(t *testing.T, nodeURL string) map[string]struct {
	cfg     provider.BitcoindConfig
	secrets []string
} {
	t.Helper()

	cookie := filepath.Join(t.TempDir(), ".cookie")
	writeCookie(t, cookie, "cookie-token-1234")

	return map[string]struct {
		cfg     provider.BitcoindConfig
		secrets []string
	}{
		"user and password": {
			cfg:     provider.BitcoindConfig{URL: nodeURL, User: "alice-user", Password: "hunter2/p+ss w", Retry: fastRetry},
			secrets: []string{"alice-user", "hunter2/p+ss w", url.QueryEscape("hunter2/p+ss w"), url.PathEscape("hunter2/p+ss w")},
		},
		"cookie file": {
			cfg:     provider.BitcoindConfig{URL: nodeURL, CookieFile: cookie, Retry: fastRetry},
			secrets: []string{"cookie-token-1234"},
		},
	}
}

// An HTTP error body that echoes the credentials is not kept, though the URL holds no secret.
func TestBitcoindErrorBodyIsRedactedWithCredentials(t *testing.T) {
	t.Parallel()

	srv := answerNode(t, func(_, auth string) (int, string) {
		return http.StatusBadGateway, "upstream refused alice-user hunter2/p+ss w cookie-token-1234 " +
			url.QueryEscape("hunter2/p+ss w") + " " + auth
	})

	for name, tc := range credentialConfigs(t, srv.URL) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client, err := provider.NewBitcoindClient(tc.cfg)
			require.NoError(t, err)

			_, err = client.GetBestBlockHash(context.Background())

			var statusErr *provider.HTTPStatusError

			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, http.StatusBadGateway, statusErr.StatusCode)
			require.Empty(t, statusErr.Body)

			for _, secret := range tc.secrets {
				require.NotContains(t, err.Error(), secret)
			}

			require.NotContains(t, err.Error(), "Basic ")
		})
	}
}

// The message of an RPC error that echoes the credentials of the request (raw, escaped, or as
// the basic-auth token) keeps the node's reason and loses the credentials; it is classified
// before.
func TestBitcoindRPCMessageScrubsCredentials(t *testing.T) {
	t.Parallel()

	srv := answerNode(t, func(id, auth string) (int, string) {
		message := "txn-already-in-mempool; seen from alice-user hunter2/p+ss w " +
			url.QueryEscape("hunter2/p+ss w") + " cookie-token-1234 " + auth

		return http.StatusInternalServerError,
			`{"id":` + id + `,"result":null,"error":{"code":-26,"message":"` + message + `"}}`
	})

	for name, tc := range credentialConfigs(t, srv.URL) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client, err := provider.NewBitcoindClient(tc.cfg)
			require.NoError(t, err)

			_, err = client.Broadcast(context.Background(), sampleTx(t, 2, 1))
			require.ErrorIs(t, err, provider.ErrAlreadyKnown)
			require.Contains(t, err.Error(), "txn-already-in-mempool")

			for _, secret := range tc.secrets {
				require.NotContains(t, err.Error(), secret)
			}

			require.Contains(t, err.Error(), "Basic [redacted]")
		})
	}
}

// The cookie is read for every request, so the scrubbing follows a rewritten cookie.
func TestBitcoindRPCMessageScrubsRotatedCookie(t *testing.T) {
	t.Parallel()

	srv := answerNode(t, func(id, _ string) (int, string) {
		return http.StatusInternalServerError,
			`{"id":` + id + `,"result":null,"error":{"code":-1,"message":"refused rotated-token-5678"}}`
	})

	cookie := filepath.Join(t.TempDir(), ".cookie")
	writeCookie(t, cookie, "first-token-1234")

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{URL: srv.URL, CookieFile: cookie, Retry: fastRetry})
	require.NoError(t, err)

	writeCookie(t, cookie, "rotated-token-5678")

	_, err = client.GetBestBlockHash(context.Background())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "rotated-token-5678")
	require.Contains(t, err.Error(), "refused [redacted]")
}

// A response is accepted only with the id of its request.
func TestBitcoindResponseIDMustMatch(t *testing.T) {
	t.Parallel()

	hash := `"` + strings.Repeat("ab", 32) + `"`
	other := func(id string) string {
		n, err := strconv.ParseUint(id, 10, 64)
		require.NoError(t, err)

		return strconv.FormatUint(n+1, 10)
	}

	for name, tc := range map[string]struct {
		reply func(id string) (int, string)
		check func(t *testing.T, err error)
	}{
		"result with its id": {
			reply: func(id string) (int, string) { return 200, `{"id":` + id + `,"result":` + hash + `,"error":null}` },
			check: func(t *testing.T, err error) { t.Helper(); require.NoError(t, err) },
		},
		"result without id": {
			reply: func(string) (int, string) { return 200, `{"result":` + hash + `,"error":null}` },
			check: func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, provider.ErrInvalidResponse) },
		},
		"result with null id": {
			reply: func(string) (int, string) { return 200, `{"id":null,"result":` + hash + `,"error":null}` },
			check: func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, provider.ErrInvalidResponse) },
		},
		"result with another id": {
			reply: func(id string) (int, string) {
				return 200, `{"id":` + other(id) + `,"result":` + hash + `,"error":null}`
			},
			check: func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, provider.ErrInvalidResponse) },
		},
		"result with the id as a string": {
			reply: func(id string) (int, string) { return 200, `{"id":"` + id + `","result":` + hash + `,"error":null}` },
			check: func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, provider.ErrInvalidResponse) },
		},
		"error with another id": {
			reply: func(id string) (int, string) {
				return 500, `{"id":` + other(id) + `,"result":null,"error":{"code":-32601,"message":"Method not found"}}`
			},
			check: func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, provider.ErrInvalidResponse)
				require.NotErrorIs(t, err, provider.ErrMethodNotFound)
			},
		},
		"error without id keeps its meaning": {
			reply: func(string) (int, string) {
				return 404, `{"id":null,"result":null,"error":{"code":-32601,"message":"Method not found"}}`
			},
			check: func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, provider.ErrMethodNotFound) },
		},
		"proxy page without id keeps its status": {
			reply: func(string) (int, string) { return http.StatusForbidden, `{"message":"plan limit"}` },
			check: func(t *testing.T, err error) {
				t.Helper()

				var statusErr *provider.HTTPStatusError

				require.ErrorAs(t, err, &statusErr)
				require.Equal(t, http.StatusForbidden, statusErr.StatusCode)
				require.NotErrorIs(t, err, provider.ErrInvalidResponse)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := answerNode(t, func(id, _ string) (int, string) { return tc.reply(id) })

			_, err := newTestBitcoind(t, srv.URL).GetBestBlockHash(context.Background())
			tc.check(t, err)
		})
	}
}
