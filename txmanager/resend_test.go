package txmanager

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

type testSigner struct{ key *ecdsa.PrivateKey }

func (s *testSigner) Address() common.Address { return crypto.PubkeyToAddress(s.key.PublicKey) }
func (s *testSigner) Close() error            { return nil }
func (s *testSigner) Sign(tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	return types.SignTx(tx, types.LatestSignerForChainID(chainID), s.key)
}

// fakeNode is a JSON-RPC execution node that mines every transaction at once.
// The n-th transaction it receives gets receiptStatus[n], and the n-th gas
// estimate it serves is gasEstimates[n].
type fakeNode struct {
	mu            sync.Mutex
	gasEstimates  []uint64
	receiptStatus []uint64
	replayReverts bool

	estimates int
	sent      []*types.Transaction
}

func (n *fakeNode) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		n.mu.Lock()
		result, rpcErr := n.handle(req.Method, req.Params)
		n.mu.Unlock()

		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func (n *fakeNode) handle(method string, params []json.RawMessage) (any, map[string]any) {
	switch method {
	case "eth_estimateGas":
		gas := n.gasEstimates[min(n.estimates, len(n.gasEstimates)-1)]
		n.estimates++
		return hexutil.Uint64(gas), nil
	case "eth_maxPriorityFeePerGas":
		return "0x3b9aca00", nil
	case "eth_getBlockByNumber":
		return map[string]any{
			"number": "0x10", "hash": common.Hash{1}, "parentHash": common.Hash{}, "nonce": "0x0000000000000000",
			"sha3Uncles": types.EmptyUncleHash, "logsBloom": types.Bloom{}, "transactionsRoot": types.EmptyTxsHash,
			"stateRoot": common.Hash{}, "receiptsRoot": types.EmptyReceiptsHash, "miner": common.Address{},
			"difficulty": "0x0", "extraData": "0x", "gasLimit": "0x1c9c380", "gasUsed": "0x0",
			"timestamp": "0x1", "baseFeePerGas": "0x7", "mixHash": common.Hash{},
		}, nil
	case "eth_getTransactionCount":
		return hexutil.Uint64(len(n.sent)), nil
	case "eth_blockNumber":
		return "0x10", nil
	case "eth_sendRawTransaction":
		var raw hexutil.Bytes
		_ = json.Unmarshal(params[0], &raw)
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(raw); err != nil {
			return nil, map[string]any{"code": -32000, "message": err.Error()}
		}
		n.sent = append(n.sent, tx)
		return tx.Hash(), nil
	case "eth_getTransactionReceipt":
		var hash common.Hash
		_ = json.Unmarshal(params[0], &hash)
		for i, tx := range n.sent {
			if tx.Hash() != hash {
				continue
			}
			return map[string]any{
				"status": hexutil.Uint64(n.receiptStatus[min(i, len(n.receiptStatus)-1)]), "transactionHash": hash,
				"transactionIndex": "0x0", "blockHash": common.Hash{1}, "blockNumber": "0x10",
				"cumulativeGasUsed": hexutil.Uint64(tx.Gas()), "gasUsed": hexutil.Uint64(tx.Gas()),
				"contractAddress": nil, "logs": []any{}, "logsBloom": types.Bloom{}, "type": "0x2",
				"effectiveGasPrice": "0x7",
			}, nil
		}
		return nil, nil
	case "eth_call":
		if n.replayReverts {
			return nil, map[string]any{"code": 3, "message": "execution reverted", "data": "0xdeadbeef"}
		}
		return "0x", nil
	}
	return nil, map[string]any{"code": -32601, "message": fmt.Sprintf("method %s not supported", method)}
}

func newTestManager(t *testing.T, node *fakeNode) *TxManager {
	t.Helper()
	srv := node.serve(t)
	t.Cleanup(srv.Close)

	client, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(client.Close)

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	prev := receiptPollInterval
	receiptPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { receiptPollInterval = prev })

	m, err := New(client, &testSigner{key: key}, big.NewInt(1), &TxPolicy{
		GasBufferPercent: 60, MaxFeePerGasGwei: 100, PendingTimeoutBlocks: 10,
		GasBumpPercent: 10, MaxAttempts: 3, RetryDelay: time.Millisecond,
	}, nil)
	if err != nil {
		t.Fatalf("new tx manager: %v", err)
	}
	return m
}

func TestSendTransaction_OutOfGasIsSentAgainWithNewEstimate(t *testing.T) {
	// The cost of the call rises between the first estimate and the block the
	// transaction lands in, as it did for a commit mined in the first block of
	// a fork that repriced gas.
	node := &fakeNode{
		gasEstimates:  []uint64{116_602, 383_988},
		receiptStatus: []uint64{types.ReceiptStatusFailed, types.ReceiptStatusSuccessful},
	}
	m := newTestManager(t, node)

	receipt, err := m.SendTransaction(context.Background(), &TxOpts{To: common.Address{0xaa}, Data: []byte{1}})
	if err != nil {
		t.Fatalf("SendTransaction: %v", err)
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("receipt status = %d, want success", receipt.Status)
	}
	if len(node.sent) != 2 {
		t.Fatalf("transactions sent = %d, want 2", len(node.sent))
	}
	if got, want := node.sent[0].Gas(), uint64(186_563); got != want {
		t.Errorf("first gas limit = %d, want %d", got, want)
	}
	if got, want := node.sent[1].Gas(), uint64(614_380); got != want {
		t.Errorf("second gas limit = %d, want %d", got, want)
	}
	if node.sent[1].Nonce() != node.sent[0].Nonce()+1 {
		t.Errorf("second nonce = %d, want %d", node.sent[1].Nonce(), node.sent[0].Nonce()+1)
	}
}

func TestSendTransaction_OutOfGasIsSentAgainOnlyOnce(t *testing.T) {
	node := &fakeNode{
		gasEstimates:  []uint64{100_000},
		receiptStatus: []uint64{types.ReceiptStatusFailed},
	}
	m := newTestManager(t, node)

	_, err := m.SendTransaction(context.Background(), &TxOpts{To: common.Address{0xaa}, Data: []byte{1}})
	revertErr, ok := IsRevertError(err)
	if !ok || !revertErr.ReplaySucceeded {
		t.Fatalf("err = %v, want a revert whose replay succeeded", err)
	}
	if len(node.sent) != 2 {
		t.Fatalf("transactions sent = %d, want 2", len(node.sent))
	}
}

func TestSendTransaction_ContractRevertIsNotSentAgain(t *testing.T) {
	node := &fakeNode{
		gasEstimates:  []uint64{100_000},
		receiptStatus: []uint64{types.ReceiptStatusFailed},
		replayReverts: true,
	}
	m := newTestManager(t, node)

	_, err := m.SendTransaction(context.Background(), &TxOpts{To: common.Address{0xaa}, Data: []byte{1}})
	revertErr, ok := IsRevertError(err)
	if !ok || revertErr.ReplaySucceeded {
		t.Fatalf("err = %v, want a contract revert", err)
	}
	if len(node.sent) != 1 {
		t.Fatalf("transactions sent = %d, want 1", len(node.sent))
	}
}

func TestSendTransaction_FixedGasLimitIsNotSentAgain(t *testing.T) {
	node := &fakeNode{
		gasEstimates:  []uint64{100_000},
		receiptStatus: []uint64{types.ReceiptStatusFailed},
	}
	m := newTestManager(t, node)

	_, err := m.SendTransaction(context.Background(), &TxOpts{To: common.Address{0xaa}, Data: []byte{1}, GasLimit: 50_000})
	if _, ok := IsRevertError(err); !ok {
		t.Fatalf("err = %v, want a revert", err)
	}
	if len(node.sent) != 1 {
		t.Fatalf("transactions sent = %d, want 1", len(node.sent))
	}
}
