package beacon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/ssvlabs/ssv-oracle/logger"
)

const (
	// maxBlockResponseBytes bounds the JSON of one beacon block.
	maxBlockResponseBytes = 128 << 20
	// maxErrorBodyBytes bounds how much of an error response is kept.
	maxErrorBodyBytes = 1024
	// executionLookupTimeout bounds the execution block lookup of one attempt.
	// The lookup runs in the finalized checkpoint handler, so a node that never
	// answers would otherwise hold back every later checkpoint.
	executionLookupTimeout = 30 * time.Second
)

// blockCarries says what a block of a known fork carries: its execution
// payload, or a bid for one.
type blockCarries int

const (
	carriesPayload blockCarries = iota
	carriesBid
)

// knownBlockVersions lists the forks whose block layout is known. A block of
// one of them that carries the other fork's field is rejected. A version that
// isn't listed is read by the fields it has, so a later fork that keeps the
// layout doesn't stop the oracle.
var knownBlockVersions = map[string]blockCarries{
	"bellatrix": carriesPayload,
	"capella":   carriesPayload,
	"deneb":     carriesPayload,
	"electra":   carriesPayload,
	"fulu":      carriesPayload,
	"gloas":     carriesBid,
}

// ExecutionBlockResolver resolves an execution block hash to its number.
type ExecutionBlockResolver interface {
	GetBlockNumberByHash(ctx context.Context, hash common.Hash) (uint64, error)
}

// blockResponse holds the few fields of a beacon block that the oracle reads.
// Decoding only these keeps the oracle independent of the rest of the block's
// layout, which changes with every fork.
type blockResponse struct {
	Version string `json:"version"`
	Data    struct {
		Message struct {
			Body struct {
				// Bellatrix to Fulu: the block carries its execution payload.
				ExecutionPayload *struct {
					BlockNumber string `json:"block_number"`
				} `json:"execution_payload"`
				// Gloas onward: the block carries a builder's bid instead.
				SignedExecutionPayloadBid *struct {
					Message *struct {
						ParentBlockHash string `json:"parent_block_hash"`
					} `json:"message"`
				} `json:"signed_execution_payload_bid"`
			} `json:"body"`
		} `json:"message"`
	} `json:"data"`
}

// executionBlockNumber returns the number of the latest execution block that
// the beacon block with the given root includes.
//
// Up to Fulu that is the block's own execution payload.
//
// From Gloas on, a beacon block carries a bid, and the payload it commits to is
// revealed later or not at all, so the block doesn't tell whether its own
// payload is part of the chain. The bid's parent_block_hash always is: the
// state transition requires it to equal state.latest_block_hash, the last
// execution block the beacon chain included before this block. A finalized
// beacon block therefore finalizes that execution block, and every oracle
// resolves the same number for it.
func (c *Client) executionBlockNumber(ctx context.Context, root phase0.Root) (uint64, error) {
	block, err := c.fetchBlock(ctx, root)
	if err != nil {
		return 0, err
	}

	body := block.Data.Message.Body
	if body.SignedExecutionPayloadBid != nil && body.ExecutionPayload != nil {
		return 0, fmt.Errorf("%s block has both an execution payload and a payload bid", block.Version)
	}
	carries, known := knownBlockVersions[block.Version]
	switch {
	case known && carries == carriesPayload && body.SignedExecutionPayloadBid != nil:
		return 0, fmt.Errorf("%s block has a payload bid, want an execution payload", block.Version)
	case known && carries == carriesBid && body.ExecutionPayload != nil:
		return 0, fmt.Errorf("%s block has an execution payload, want a payload bid", block.Version)
	case !known && (body.SignedExecutionPayloadBid != nil || body.ExecutionPayload != nil):
		logger.Warnw("Beacon block version is not known, reading it by its fields",
			"version", block.Version,
			"block", root.String())
	}

	switch {
	case body.SignedExecutionPayloadBid != nil:
		if body.SignedExecutionPayloadBid.Message == nil {
			return 0, fmt.Errorf("%s block has an empty payload bid", block.Version)
		}
		hash, err := parseHash(body.SignedExecutionPayloadBid.Message.ParentBlockHash)
		if err != nil {
			return 0, fmt.Errorf("%s block: parent block hash: %w", block.Version, err)
		}
		lookupCtx, cancel := context.WithTimeout(ctx, c.executionLookupTimeout())
		defer cancel()
		blockNum, err := c.execution.GetBlockNumberByHash(lookupCtx, hash)
		if err != nil {
			return 0, fmt.Errorf("resolve execution block %s: %w", hash, err)
		}
		return blockNum, nil

	case body.ExecutionPayload != nil:
		blockNum, err := strconv.ParseUint(body.ExecutionPayload.BlockNumber, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s block: execution block number %q: %w",
				block.Version, body.ExecutionPayload.BlockNumber, err)
		}
		return blockNum, nil

	default:
		return 0, fmt.Errorf("%s block has no execution payload and no payload bid", block.Version)
	}
}

// executionLookupTimeout returns the deadline of one execution block lookup.
func (c *Client) executionLookupTimeout() time.Duration {
	if c.lookupTimeout > 0 {
		return c.lookupTimeout
	}
	return executionLookupTimeout
}

// fetchBlock reads a beacon block from the standard block endpoint, as JSON.
func (c *Client) fetchBlock(ctx context.Context, root phase0.Root) (*blockResponse, error) {
	const method = "GET"
	endpoint := "/eth/v2/beacon/blocks/" + root.String()

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL.JoinPath(endpoint).String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create block request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// A *url.Error prints the whole URL, which may hold credentials.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("get beacon block: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, fmt.Errorf("get beacon block: %w", &api.Error{
			Method:     method,
			Endpoint:   endpoint,
			StatusCode: resp.StatusCode,
			Data:       data,
		})
	}

	var block blockResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBlockResponseBytes)).Decode(&block); err != nil {
		return nil, fmt.Errorf("decode beacon block: %w", err)
	}
	return &block, nil
}

func parseHash(s string) (common.Hash, error) {
	raw, err := hexutil.Decode(s)
	if err != nil {
		return common.Hash{}, err
	}
	if len(raw) != common.HashLength {
		return common.Hash{}, fmt.Errorf("%q is %d bytes, want %d", s, len(raw), common.HashLength)
	}
	hash := common.BytesToHash(raw)
	if hash == (common.Hash{}) {
		return common.Hash{}, errors.New("hash is zero")
	}
	return hash, nil
}
