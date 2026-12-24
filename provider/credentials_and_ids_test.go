package provider_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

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
			cfg:     provider.BitcoindConfig{Network: "regtest", URL: nodeURL, User: "alice-user", Password: "hunter2/p+ss w", Retry: fastRetry},
			secrets: []string{"alice-user", "hunter2/p+ss w", url.QueryEscape("hunter2/p+ss w"), url.PathEscape("hunter2/p+ss w")},
		},
		"cookie file": {
			cfg:     provider.BitcoindConfig{Network: "regtest", URL: nodeURL, CookieFile: cookie, Retry: fastRetry},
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

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{Network: "regtest", URL: srv.URL, CookieFile: cookie, Retry: fastRetry})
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
	// runs in the server's goroutine: Errorf, not require
	other := func(id string) string {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			t.Errorf("request id %s is not a number", id)
		}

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
		"result with the id as a float": {
			reply: func(id string) (int, string) { return 200, `{"id":` + id + `.0,"result":` + hash + `,"error":null}` },
			check: func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, provider.ErrInvalidResponse) },
		},
		"error with another id on status 200": {
			reply: func(id string) (int, string) {
				return 200, `{"id":` + other(id) + `,"result":null,"error":{"code":-26,"message":"txn-already-in-mempool"}}`
			},
			check: func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, provider.ErrInvalidResponse)
				require.NotErrorIs(t, err, provider.ErrAlreadyKnown)
			},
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
		"error with null id is not classified": {
			reply: func(string) (int, string) {
				return 404, `{"id":null,"result":null,"error":{"code":-32601,"message":"Method not found"}}`
			},
			check: func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, provider.ErrInvalidResponse)
				require.NotErrorIs(t, err, provider.ErrMethodNotFound)
				require.ErrorContains(t, err, "(code -32601): Method not found")
			},
		},
		"error without id is not classified": {
			reply: func(string) (int, string) {
				return 200, `{"result":null,"error":{"code":-32700,"message":"Parse error"}}`
			},
			check: func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, provider.ErrInvalidResponse)
				require.ErrorContains(t, err, "without the request id (code -32700): Parse error")

				var rpcErr *provider.RPCError

				require.False(t, errors.As(err, &rpcErr), "an uncorrelated error is not an RPCError")
			},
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

// A response with another id is refused at once: the attempt is not repeated.
func TestBitcoindMismatchedIDIsNotRetried(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	srv := answerNode(t, func(string, string) (int, string) {
		calls.Add(1)

		return 200, `{"id":999999,"result":"` + strings.Repeat("ab", 32) + `","error":null}`
	})

	_, err := newTestBitcoind(t, srv.URL).GetBestBlockHash(context.Background())
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.EqualValues(t, 1, calls.Load())
}

// A credential is plain text: a '%' in it is a literal '%', and its escaped forms are scrubbed
// as well, for credentials in the config and in the URL userinfo alike.
func TestBitcoindScrubsCredentialsWithPercent(t *testing.T) {
	t.Parallel()

	for _, password := range []string{"50%off-pass", "a%41-pass"} {
		forms := []string{password, url.PathEscape(password), url.QueryEscape(password)}

		srv := answerNode(t, func(id, _ string) (int, string) {
			return http.StatusInternalServerError, `{"id":` + id + `,"result":null,"error":{"code":-1,"message":"refused ` +
				strings.Join(forms, " ") + `"}}`
		})

		host := strings.TrimPrefix(srv.URL, "http://")

		for name, cfg := range map[string]provider.BitcoindConfig{
			"config":   {Network: "regtest", URL: srv.URL, User: "alice-user", Password: password, Retry: fastRetry},
			"userinfo": {Network: "regtest", URL: "http://" + url.UserPassword("alice-user", password).String() + "@" + host, Retry: fastRetry},
		} {
			t.Run(password+" in "+name, func(t *testing.T) {
				t.Parallel()

				client, err := provider.NewBitcoindClient(cfg)
				require.NoError(t, err)

				_, err = client.GetBestBlockHash(context.Background())
				require.ErrorContains(t, err, "refused [redacted] [redacted] [redacted]")

				for _, form := range forms {
					require.NotContains(t, err.Error(), form)
				}
			})
		}
	}
}

// An error that Broadcast takes as success (already known, already in chain) needs the id of its
// request: without it the transaction would count as sent.
func TestBitcoindSuccessLikeErrorNeedsID(t *testing.T) {
	t.Parallel()

	for name, rpcError := range map[string]string{
		"already known":    `{"code":-26,"message":"txn-already-known"}`,
		"already in chain": `{"code":-27,"message":"Transaction outputs already in utxo set"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := answerNode(t, func(string, string) (int, string) {
				return http.StatusInternalServerError, `{"id":null,"result":null,"error":` + rpcError + `}`
			})

			txid, err := newTestBitcoind(t, srv.URL).Broadcast(context.Background(), sampleTx(t, 2, 1))
			require.ErrorIs(t, err, provider.ErrInvalidResponse)
			require.NotErrorIs(t, err, provider.ErrAlreadyKnown)
			require.NotErrorIs(t, err, provider.ErrAlreadyInChain)
			require.Zero(t, txid)
		})
	}
}

// Request ids start at a random value below 2^52 (exact as a float64), not at 1 in every client.
func TestBitcoindRequestIDsStartRandom(t *testing.T) {
	t.Parallel()

	ids := make(chan string, 2)

	srv := answerNode(t, func(id, _ string) (int, string) {
		ids <- id

		return 200, `{"id":` + id + `,"result":"` + strings.Repeat("ab", 32) + `","error":null}`
	})

	for range 2 {
		_, err := newTestBitcoind(t, srv.URL).GetBestBlockHash(context.Background())
		require.NoError(t, err)
	}

	first, second := <-ids, <-ids
	require.NotEqual(t, first, second)

	for _, id := range []string{first, second} {
		n, err := strconv.ParseUint(id, 10, 64)
		require.NoError(t, err)
		require.Less(t, n, uint64(1)<<52)
	}
}

// rpcErrorNode answers every call with an RPC error with a null id on the given status, and
// counts the calls.
func rpcErrorNode(t *testing.T, status, code int, message string) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	calls := &atomic.Int32{}

	srv := answerNode(t, func(string, string) (int, string) {
		calls.Add(1)

		return status, `{"id":null,"result":null,"error":{"code":` + strconv.Itoa(code) + `,"message":"` + message + `"}}`
	})

	return srv, calls
}

// A null-id "not found" error is not taken as this call's answer: GetTx does not report the
// transaction as missing, and GetTxStatus does not report it as unknown.
func TestBitcoindNullIDErrorIsNotMethodState(t *testing.T) {
	t.Parallel()

	srv, _ := rpcErrorNode(t, http.StatusInternalServerError, -5,
		"No such mempool or blockchain transaction. Use gettransaction for wallet transactions.")
	client := newTestBitcoind(t, srv.URL)

	_, err := client.GetTx(context.Background(), sampleTx(t, 2, 1).TxHash())
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.NotErrorIs(t, err, provider.ErrNotFound)

	// TxStateNotFound is the zero state: the fix is that an error comes back, not (NotFound, nil).
	_, err = client.GetTxStatus(context.Background(), sampleTx(t, 2, 1).TxHash())
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
}

// A null-id error on a 503 is retried like the status, but text in it is never classified: a
// "txn-already-known" page does not make Broadcast report success.
func TestBitcoindNullIDErrorKeepsOnlyItsStatus(t *testing.T) {
	t.Parallel()

	srv, calls := rpcErrorNode(t, http.StatusServiceUnavailable, -26, "txn-already-known")

	txid, err := newTestBitcoind(t, srv.URL).Broadcast(context.Background(), sampleTx(t, 2, 1))
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.NotErrorIs(t, err, provider.ErrAlreadyKnown)
	require.Zero(t, txid)

	var statusErr *provider.HTTPStatusError

	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusServiceUnavailable, statusErr.StatusCode)
	require.Empty(t, statusErr.Body)
	require.EqualValues(t, fastRetry.RetryCount, calls.Load(), "a 503 is retried (RetryCount is the attempts)")
}

// With a secret URL or credentials the message of an uncorrelated error is withheld, like an
// error body; only the code is kept.
func TestBitcoindNullIDErrorMessageWithheldWhenRedacting(t *testing.T) {
	t.Parallel()

	srv, _ := rpcErrorNode(t, http.StatusOK, -32600, "bad request from hunter2-pass via KEY123 and KEY")

	for name, cfg := range map[string]provider.BitcoindConfig{
		"credentials": {Network: "regtest", URL: srv.URL, User: "alice-user", Password: "hunter2-pass", Retry: fastRetry},
		"url key":     {Network: "regtest", URL: srv.URL + "/KEY123", Retry: fastRetry},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client, err := provider.NewBitcoindClient(cfg)
			require.NoError(t, err)

			_, err = client.GetBestBlockHash(context.Background())
			require.ErrorIs(t, err, provider.ErrInvalidResponse)
			require.ErrorContains(t, err, "without the request id (code -32600)")
			require.NotContains(t, err.Error(), "bad request")
			require.NotContains(t, err.Error(), "KEY")
		})
	}
}

// Without secrets the message is kept, cut on a rune boundary.
func TestBitcoindNullIDErrorMessageKeptAndCut(t *testing.T) {
	t.Parallel()

	srv, _ := rpcErrorNode(t, http.StatusOK, -32600, "bad request "+strings.Repeat("€", 400))

	_, err := newTestBitcoind(t, srv.URL).GetBestBlockHash(context.Background())
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.ErrorContains(t, err, "(code -32600): bad request €")
	require.True(t, utf8.ValidString(err.Error()))
	require.Less(t, len(err.Error()), 700)
}

// A null-id error is retried exactly when its status is: 408, 429 and 5xx, not 404 or 200.
func TestBitcoindNullIDErrorRetriesByStatus(t *testing.T) {
	t.Parallel()

	for status, attempts := range map[int]int32{
		http.StatusRequestTimeout:      int32(fastRetry.RetryCount),
		http.StatusTooManyRequests:     int32(fastRetry.RetryCount),
		http.StatusInternalServerError: int32(fastRetry.RetryCount),
		http.StatusNotFound:            1,
		http.StatusOK:                  1,
	} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()

			srv, calls := rpcErrorNode(t, status, -5, "No such mempool or blockchain transaction")

			_, err := newTestBitcoind(t, srv.URL).GetBestBlockHash(context.Background())
			require.ErrorIs(t, err, provider.ErrInvalidResponse)
			require.Equal(t, attempts, calls.Load())
		})
	}
}

// The relayer's mempool lookup does not take a null-id "not found" as its answer either.
func TestBitcoindNullIDErrorIsNotMempoolState(t *testing.T) {
	t.Parallel()

	srv, _ := rpcErrorNode(t, http.StatusInternalServerError, -5, "Transaction not in mempool")

	_, err := newTestBitcoind(t, srv.URL).GetMempoolEntry(context.Background(), sampleTx(t, 2, 1).TxHash())
	require.ErrorIs(t, err, provider.ErrInvalidResponse)
	require.NotErrorIs(t, err, provider.ErrNotFound)
}

// No answer without this request's id becomes a broadcast result, whatever its JSON shape.
func TestBitcoindBroadcastNeedsCorrelatedRejection(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"null-id error with a wrong-typed result": {
			http.StatusInternalServerError,
			`{"id":null,"result":1,"error":{"code":-26,"message":"txn-already-known"}}`,
		},
		"plain-text 400":         {http.StatusBadRequest, "txn-already-known"},
		"result text on a 500":   {http.StatusInternalServerError, `{"result":"txn-already-known","error":null}`},
		"missing inputs in text": {http.StatusInternalServerError, "bad-txns-inputs-missingorspent"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := answerNode(t, func(string, string) (int, string) { return tc.status, tc.body })

			txid, err := newTestBitcoind(t, srv.URL).Broadcast(context.Background(), sampleTx(t, 2, 1))
			require.Error(t, err)
			require.NotErrorIs(t, err, provider.ErrAlreadyKnown)
			require.NotErrorIs(t, err, provider.ErrAlreadyInChain)
			require.NotErrorIs(t, err, provider.ErrMissingInputs)
			require.Zero(t, txid)
		})
	}
}

// Userinfo in the URL is sent as a basic-auth token, which an endpoint can echo as well.
func TestBitcoindScrubURLUserinfo(t *testing.T) {
	t.Parallel()

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: "regtest", URL: "https://alice-user:hunter2@node.example",
	})
	require.NoError(t, err)

	token := base64.StdEncoding.EncodeToString([]byte("alice-user:hunter2"))
	require.Equal(t, "seen Basic [redacted] of [redacted]", client.Scrub("seen Basic "+token+" of alice-user"))
}
