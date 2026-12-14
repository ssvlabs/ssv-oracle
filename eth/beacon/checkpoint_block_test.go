package beacon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const (
	testParentHash = "0x1111111111111111111111111111111111111111111111111111111111111111"
	testOwnHash    = "0x2222222222222222222222222222222222222222222222222222222222222222"

	// A Fulu block, cut down to the fields around the one the oracle reads.
	fuluBlock = `{"version":"fulu","execution_optimistic":false,"finalized":true,"data":{"message":{"slot":"100",
		"body":{"graffiti":"0x00","execution_payload":{"parent_hash":"` + testParentHash + `","block_number":"4186799",
		"block_hash":"` + testOwnHash + `"}}},"signature":"0x00"}}`

	// A Gloas block: no execution payload, a signed bid instead.
	gloasBlock = `{"version":"gloas","execution_optimistic":false,"finalized":true,"data":{"message":{"slot":"100",
		"body":{"graffiti":"0x00","signed_execution_payload_bid":{"message":{"parent_block_hash":"` + testParentHash + `",
		"parent_block_root":"0x00","block_hash":"` + testOwnHash + `","slot":"100","builder_index":"7"},"signature":"0x00"},
		"payload_attestations":[],"parent_execution_requests":{}}},"signature":"0x00"}}`
)

type fakeResolver struct {
	numbers map[common.Hash]uint64
	err     error
	asked   []common.Hash
}

func (f *fakeResolver) GetBlockNumberByHash(_ context.Context, hash common.Hash) (uint64, error) {
	f.asked = append(f.asked, hash)
	if f.err != nil {
		return 0, f.err
	}
	num, ok := f.numbers[hash]
	if !ok {
		return 0, errors.New("not found")
	}
	return num, nil
}

func newTestClient(t *testing.T, base string, resolver ExecutionBlockResolver) *Client {
	t.Helper()
	baseURL, err := url.Parse(base)
	require.NoError(t, err)
	return &Client{
		baseURL:    baseURL,
		httpClient: &http.Client{Timeout: 5 * time.Second},
		execution:  resolver,
	}
}

func serveBlock(t *testing.T, status int, body string) (*httptest.Server, *string) {
	t.Helper()
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		require.Equal(t, "application/json", r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &gotPath
}

func TestFetchCheckpoint_PreGloasUsesPayloadBlockNumber(t *testing.T) {
	srv, gotPath := serveBlock(t, http.StatusOK, fuluBlock)
	resolver := &fakeResolver{}
	client := newTestClient(t, srv.URL, resolver)

	root := phase0.Root{0xab}
	checkpoint, err := client.fetchCheckpoint(context.Background(),
		&apiv1.FinalizedCheckpointEvent{Epoch: 10, Block: root})
	require.NoError(t, err)
	require.Equal(t, &FinalizedCheckpoint{Epoch: 10, BlockNum: 4186799, BlockRoot: root}, checkpoint)
	require.Equal(t, "/eth/v2/beacon/blocks/"+root.String(), *gotPath)
	require.Empty(t, resolver.asked, "a block with a payload needs no execution lookup")
}

func TestFetchCheckpoint_GloasResolvesParentBlockHash(t *testing.T) {
	srv, _ := serveBlock(t, http.StatusOK, gloasBlock)
	resolver := &fakeResolver{numbers: map[common.Hash]uint64{
		common.HexToHash(testParentHash): 5000000,
		common.HexToHash(testOwnHash):    5000001,
	}}
	client := newTestClient(t, srv.URL, resolver)

	checkpoint, err := client.fetchCheckpoint(context.Background(),
		&apiv1.FinalizedCheckpointEvent{Epoch: 143617, Block: phase0.Root{0xcd}})
	require.NoError(t, err)
	require.Equal(t, uint64(5000000), checkpoint.BlockNum)
	// The block's own payload may never be revealed, so its hash is not used.
	require.Equal(t, []common.Hash{common.HexToHash(testParentHash)}, resolver.asked)
}

func TestFetchCheckpoint_GloasResolverError(t *testing.T) {
	srv, _ := serveBlock(t, http.StatusOK, gloasBlock)
	client := newTestClient(t, srv.URL, &fakeResolver{err: errors.New("execution node is behind")})

	_, err := client.fetchCheckpoint(context.Background(), &apiv1.FinalizedCheckpointEvent{})
	require.ErrorContains(t, err, "execution node is behind")
	require.ErrorContains(t, err, testParentHash)
	require.True(t, IsRetriable(err), "the execution node may only be behind")
}

// hangingResolver answers only when the caller gives up.
type hangingResolver struct{}

func (hangingResolver) GetBlockNumberByHash(ctx context.Context, _ common.Hash) (uint64, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

func TestFetchCheckpoint_GloasLookupHasDeadline(t *testing.T) {
	srv, _ := serveBlock(t, http.StatusOK, gloasBlock)
	client := newTestClient(t, srv.URL, hangingResolver{})
	client.lookupTimeout = 50 * time.Millisecond

	done := make(chan error, 1)
	go func() {
		_, err := client.fetchCheckpoint(context.Background(), &apiv1.FinalizedCheckpointEvent{})
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, IsRetriable(err), "the next attempt may reach the node")
	case <-time.After(5 * time.Second):
		t.Fatal("the lookup did not stop at its deadline")
	}
}

func TestExecutionBlockNumber_VersionAndFields(t *testing.T) {
	payload := `{"execution_payload":{"block_number":"42"}}`
	bid := `{"signed_execution_payload_bid":{"message":{"parent_block_hash":"` + testParentHash + `"}}}`
	block := func(version, body string) string {
		return `{"version":"` + version + `","data":{"message":{"body":` + body + `}}}`
	}
	tests := []struct {
		name        string
		version     string
		body        string
		want        uint64
		errContains string
	}{
		{"bellatrix with a payload", "bellatrix", payload, 42, ""},
		{"fulu with a payload", "fulu", payload, 42, ""},
		{"gloas with a bid", "gloas", bid, 7, ""},
		{"fulu with a bid", "fulu", bid, 0, "fulu block has a payload bid"},
		{"gloas with a payload", "gloas", payload, 0, "gloas block has an execution payload"},
		// A fork this build doesn't know is read by the fields it has.
		{"later fork with a bid", "heze", bid, 7, ""},
		{"later fork with a payload", "heze", payload, 42, ""},
		{"no version with a payload", "", payload, 42, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := serveBlock(t, http.StatusOK, block(tt.version, tt.body))
			client := newTestClient(t, srv.URL, &fakeResolver{numbers: map[common.Hash]uint64{
				common.HexToHash(testParentHash): 7,
			}})

			got, err := client.executionBlockNumber(context.Background(), phase0.Root{})
			if tt.errContains != "" {
				require.ErrorContains(t, err, tt.errContains)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestExecutionBlockNumber_BadBlocks(t *testing.T) {
	wrap := func(body string) string {
		return `{"version":"gloas","data":{"message":{"body":` + body + `}}}`
	}
	tests := []struct {
		name        string
		body        string
		errContains string
	}{
		{"no payload and no bid", `{"version":"altair","data":{"message":{"body":{}}}}`, "no execution payload and no payload bid"},
		{"both payload and bid", wrap(`{"execution_payload":{"block_number":"1"},
			"signed_execution_payload_bid":{"message":{"parent_block_hash":"` + testParentHash + `"}}}`), "both"},
		{"bid without message", wrap(`{"signed_execution_payload_bid":{}}`), "empty payload bid"},
		{"bid without parent hash", wrap(`{"signed_execution_payload_bid":{"message":{}}}`), "parent block hash"},
		{"short parent hash", wrap(`{"signed_execution_payload_bid":{"message":{"parent_block_hash":"0x1234"}}}`), "2 bytes"},
		{"zero parent hash", wrap(`{"signed_execution_payload_bid":{"message":{"parent_block_hash":"0x` +
			strings.Repeat("00", 32) + `"}}}`), "hash is zero"},
		{"payload without number", `{"version":"fulu","data":{"message":{"body":{"execution_payload":{}}}}}`, "execution block number"},
		{"not JSON", `<html>`, "decode beacon block"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := serveBlock(t, http.StatusOK, tt.body)
			client := newTestClient(t, srv.URL, &fakeResolver{})

			_, err := client.executionBlockNumber(context.Background(), phase0.Root{})
			require.ErrorContains(t, err, tt.errContains)
		})
	}
}

func TestFetchBlock_HTTPErrors(t *testing.T) {
	tests := []struct {
		status    int
		retriable bool
	}{
		{http.StatusNotFound, false},
		{http.StatusTooManyRequests, true},
		{http.StatusServiceUnavailable, true},
	}

	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			srv, _ := serveBlock(t, tt.status, `{"code":0,"message":"nope"}`)
			client := newTestClient(t, srv.URL, &fakeResolver{})

			_, err := client.fetchBlock(context.Background(), phase0.Root{})
			var apiErr *api.Error
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tt.status, apiErr.StatusCode)
			require.Equal(t, tt.retriable, IsRetriable(err))
		})
	}
}

func TestFetchBlock_KeepsBasePathAndQuery(t *testing.T) {
	var gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.URL.RequestURI()
		_, _ = w.Write([]byte(fuluBlock))
	}))
	t.Cleanup(srv.Close)

	client := newTestClient(t, srv.URL+"/key123/?token=abc", &fakeResolver{})
	root := phase0.Root{0x01}
	_, err := client.fetchBlock(context.Background(), root)
	require.NoError(t, err)
	require.Equal(t, "/key123/eth/v2/beacon/blocks/"+root.String()+"?token=abc", gotURI)
}

func TestFetchBlock_ConnectionErrorHidesURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := strings.Replace(srv.URL, "http://", "http://user:s3cret@", 1) + "/key123"
	srv.Close()

	client := newTestClient(t, base, &fakeResolver{})
	_, err := client.fetchBlock(context.Background(), phase0.Root{})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "s3cret")
	require.NotContains(t, err.Error(), "key123")
	require.True(t, IsRetriable(err))
}

func TestParseBaseURL(t *testing.T) {
	tests := []struct {
		address  string
		expected string
	}{
		{"http://beacon:5052", "http://beacon:5052"},
		{"https://beacon.example/key123/", "https://beacon.example/key123/"},
		{"beacon:5052", "http://beacon:5052"},
		{"localhost:5052", "http://localhost:5052"},
	}

	for _, tt := range tests {
		t.Run(tt.address, func(t *testing.T) {
			baseURL, err := parseBaseURL(tt.address)
			require.NoError(t, err)
			require.Equal(t, tt.expected, baseURL.String())
		})
	}

	_, err := parseBaseURL("http://user:s3cret@bad host/")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "s3cret")
}
