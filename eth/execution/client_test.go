package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

func TestCategorizeBatchError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected batchErrorCategory
	}{
		{"nil error", nil, errCategoryNone},
		{"block range", errors.New("block range too large"), errCategoryBlockRange},
		{"exceed", errors.New("query exceed max"), errCategoryBlockRange},
		{"query returned more", errors.New("query returned more than 10000 results"), errCategoryBlockRange},
		{"rate limited", errors.New("rate limited"), errCategoryRateLimit},
		{"too many requests", errors.New("too many requests"), errCategoryRateLimit},
		{"429", errors.New("error 429"), errCategoryRateLimit},
		{"payload too large", errors.New("payload too large"), errCategoryPayloadTooLarge},
		{"413", errors.New("error 413"), errCategoryPayloadTooLarge},
		{"timeout", errors.New("request timeout"), errCategoryTimeout},
		{"context deadline", errors.New("context deadline"), errCategoryTimeout},
		{"generic limit", errors.New("some limit reached"), errCategoryBlockRange},
		{"unrelated error", errors.New("connection refused"), errCategoryNone},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := categorizeBatchError(tt.err)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestGroupLogsByBlock(t *testing.T) {
	blockTimes := map[uint64]time.Time{
		100: time.Unix(1000, 0).UTC(),
		101: time.Unix(1012, 0).UTC(),
		102: time.Unix(1024, 0).UTC(),
	}

	tests := []struct {
		name        string
		logs        []types.Log
		expected    []BlockLogs
		errContains string
	}{
		{
			name:     "empty logs",
			logs:     nil,
			expected: nil,
		},
		{
			name: "single log",
			logs: []types.Log{
				{BlockNumber: 100, TxIndex: 0, Index: 0},
			},
			expected: []BlockLogs{
				{
					BlockNumber: 100,
					BlockTime:   time.Unix(1000, 0).UTC(),
					Logs:        []types.Log{{BlockNumber: 100, TxIndex: 0, Index: 0}},
				},
			},
		},
		{
			name: "sorts by block, tx, log index",
			logs: []types.Log{
				{BlockNumber: 100, TxIndex: 1, Index: 0},
				{BlockNumber: 100, TxIndex: 0, Index: 1},
				{BlockNumber: 100, TxIndex: 0, Index: 0},
			},
			expected: []BlockLogs{
				{
					BlockNumber: 100,
					BlockTime:   time.Unix(1000, 0).UTC(),
					Logs: []types.Log{
						{BlockNumber: 100, TxIndex: 0, Index: 0},
						{BlockNumber: 100, TxIndex: 0, Index: 1},
						{BlockNumber: 100, TxIndex: 1, Index: 0},
					},
				},
			},
		},
		{
			name: "groups by block",
			logs: []types.Log{
				{BlockNumber: 102, TxIndex: 0, Index: 0},
				{BlockNumber: 100, TxIndex: 0, Index: 0},
				{BlockNumber: 101, TxIndex: 0, Index: 0},
				{BlockNumber: 100, TxIndex: 1, Index: 0},
			},
			expected: []BlockLogs{
				{
					BlockNumber: 100,
					BlockTime:   time.Unix(1000, 0).UTC(),
					Logs: []types.Log{
						{BlockNumber: 100, TxIndex: 0, Index: 0},
						{BlockNumber: 100, TxIndex: 1, Index: 0},
					},
				},
				{
					BlockNumber: 101,
					BlockTime:   time.Unix(1012, 0).UTC(),
					Logs: []types.Log{
						{BlockNumber: 101, TxIndex: 0, Index: 0},
					},
				},
				{
					BlockNumber: 102,
					BlockTime:   time.Unix(1024, 0).UTC(),
					Logs: []types.Log{
						{BlockNumber: 102, TxIndex: 0, Index: 0},
					},
				},
			},
		},
		{
			name: "error on missing block time",
			logs: []types.Log{
				{BlockNumber: 999, TxIndex: 0, Index: 0},
			},
			errContains: "missing block time for block 999",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := groupLogsByBlock(tt.logs, blockTimes)

			if tt.errContains != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.errContains)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expected, result)
			}
		})
	}
}

func newRPCTestClient(t *testing.T, result string) (*Client, *[]json.RawMessage) {
	t.Helper()
	var gotParams []json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, "eth_getBlockByHash", req.Method)
		gotParams = req.Params
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	t.Cleanup(srv.Close)

	rpcClient, err := rpc.Dial(srv.URL)
	require.NoError(t, err)
	t.Cleanup(rpcClient.Close)
	return &Client{rpcClient: rpcClient}, &gotParams
}

func TestGetBlockNumberByHash(t *testing.T) {
	hash := common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	other := common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222")

	t.Run("found", func(t *testing.T) {
		// Fields this go-ethereum version doesn't know must not fail the call.
		client, gotParams := newRPCTestClient(t, `{"number":"0x4c4b40","hash":"`+hash.Hex()+
			`","slotNumber":"0x1","blockAccessListHash":"0x00","someFutureField":{}}`)

		num, err := client.GetBlockNumberByHash(context.Background(), hash)
		require.NoError(t, err)
		require.Equal(t, uint64(5000000), num)
		require.Len(t, *gotParams, 2)
		require.JSONEq(t, `"`+hash.Hex()+`"`, string((*gotParams)[0]))
		require.JSONEq(t, `false`, string((*gotParams)[1]))
	})

	t.Run("unknown block", func(t *testing.T) {
		client, _ := newRPCTestClient(t, `null`)

		_, err := client.GetBlockNumberByHash(context.Background(), hash)
		require.ErrorIs(t, err, ethereum.NotFound)
	})

	t.Run("no number", func(t *testing.T) {
		client, _ := newRPCTestClient(t, `{"hash":"`+hash.Hex()+`"}`)

		_, err := client.GetBlockNumberByHash(context.Background(), hash)
		require.ErrorContains(t, err, "has no number")
	})

	t.Run("wrong block", func(t *testing.T) {
		client, _ := newRPCTestClient(t, `{"number":"0x1","hash":"`+other.Hex()+`"}`)

		_, err := client.GetBlockNumberByHash(context.Background(), hash)
		require.ErrorContains(t, err, "asked for block")
	})
}
