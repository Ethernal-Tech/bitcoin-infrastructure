package regtest

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeNode answers JSON-RPC like bitcoind: results with 200, errors with 500 and a JSON body,
// bad credentials with an empty 401.
func fakeNode(t *testing.T) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "user" || password != "secret" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		switch req.Method {
		case "getblockcount":
			_, _ = w.Write([]byte(`{"result":101,"error":null,"id":1}`))
		case "echo":
			resp, _ := json.Marshal(map[string]any{"result": map[string]any{"path": r.URL.Path, "params": req.Params}})
			_, _ = w.Write(resp)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"result":null,"error":{"code":-32601,"message":"Method not found"},"id":1}`))
		}
	}))
}

func TestClientCall(t *testing.T) {
	t.Parallel()

	server := fakeNode(t)
	defer server.Close()

	client := NewClient(server.URL+"/", "user", "secret")
	ctx := context.Background()

	var height int64

	require.NoError(t, client.Call(ctx, "getblockcount", &height))
	assert.Equal(t, int64(101), height)

	require.NoError(t, client.Call(ctx, "getblockcount", nil), "a nil out skips decoding")

	var echo struct {
		Path   string `json:"path"`
		Params []any  `json:"params"`
	}

	require.NoError(t, client.WithWallet("w 1").Call(ctx, "echo", &echo, "a", 2))
	assert.Equal(t, "/wallet/w 1", echo.Path)
	assert.Equal(t, []any{"a", float64(2)}, echo.Params)

	require.NoError(t, client.Call(ctx, "echo", &echo))
	assert.Equal(t, "/", echo.Path)
	assert.Empty(t, echo.Params, "no params are sent as an empty array")
}

func TestClientCallErrors(t *testing.T) {
	t.Parallel()

	server := fakeNode(t)
	defer server.Close()

	ctx := context.Background()

	err := NewClient(server.URL, "user", "secret").Call(ctx, "nosuchmethod", nil)
	require.ErrorContains(t, err, "nosuchmethod: bitcoind rpc error -32601: Method not found")
	assert.True(t, IsRPCError(err, -32601))
	assert.False(t, IsRPCError(err, RPCErrorCodeInWarmup))

	err = NewClient(server.URL, "user", "wrong").Call(ctx, "getblockcount", nil)
	require.ErrorContains(t, err, "http status 401")
	assert.False(t, IsRPCError(err, -32601))

	var wrongType string

	err = NewClient(server.URL, "user", "secret").Call(ctx, "getblockcount", &wrongType)
	require.ErrorContains(t, err, "decode result")
}

func TestFormatAndParseBTC(t *testing.T) {
	t.Parallel()

	cases := map[int64]string{
		0:                     "0.00000000",
		1:                     "0.00000001",
		12_345_678:            "0.12345678",
		100_000_000:           "1.00000000",
		2_100_000_000:         "21.00000000",
		5_000_000_001:         "50.00000001",
		-150_000_000:          "-1.50000000",
		2_099_999_997_690_000: "20999999.97690000",
	}

	for sats, text := range cases {
		assert.Equal(t, text, FormatBTC(sats))

		parsed, err := ParseBTC(text)
		require.NoError(t, err, text)
		assert.Equal(t, sats, parsed, text)
	}

	short := []struct {
		text string
		sats int64
	}{{"50", 5_000_000_000}, {"1.5", 150_000_000}, {"0.0001", 10_000}, {" 2\n", 200_000_000}}

	for _, tc := range short {
		parsed, err := ParseBTC(tc.text)
		require.NoError(t, err, tc.text)
		assert.Equal(t, tc.sats, parsed, tc.text)
	}

	assert.Equal(t, "-92233720368.54775808", FormatBTC(math.MinInt64))
	assert.Equal(t, "92233720368.54775807", FormatBTC(math.MaxInt64))

	supply, err := ParseBTC("21000000")
	require.NoError(t, err)
	assert.Equal(t, int64(2_100_000_000_000_000), supply)

	for _, bad := range []string{"21000000.00000001", "21000001", "92233720369", "-92233720369", "99999999999999999999", "", ".5", "1.123456789", "abc", "1.2.3", "+1", "1.-5", "1.+5", "1e8", "--1", "-+1"} {
		_, err := ParseBTC(bad)
		require.Error(t, err, bad)
	}
}
