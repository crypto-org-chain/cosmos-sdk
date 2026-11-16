package tx_test

import (
	"context"
	"testing"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/rpc/client/mock"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/std"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/query"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
)

type ctxKey struct{}

// ctxRecordingClient returns one tx and records the context each CometBFT
// call receives, keyed by method name.
type ctxRecordingClient struct {
	mock.Client
	txBytes []byte
	ctxs    map[string]context.Context
}

func (c *ctxRecordingClient) TxSearch(ctx context.Context, _ string, _ bool, _, _ *int, _ string) (*coretypes.ResultTxSearch, error) {
	c.ctxs["TxSearch"] = ctx
	return &coretypes.ResultTxSearch{Txs: []*coretypes.ResultTx{{Tx: c.txBytes, Height: 1}}, TotalCount: 1}, nil
}

func (c *ctxRecordingClient) Tx(ctx context.Context, _ []byte, _ bool) (*coretypes.ResultTx, error) {
	c.ctxs["Tx"] = ctx
	return &coretypes.ResultTx{Tx: c.txBytes, Height: 1}, nil
}

func (c *ctxRecordingClient) Block(ctx context.Context, _ *int64) (*coretypes.ResultBlock, error) {
	c.ctxs["Block"] = ctx
	return &coretypes.ResultBlock{Block: &cmttypes.Block{}}, nil
}

type TxServiceTestSuite struct {
	suite.Suite

	node   *ctxRecordingClient
	server txtypes.ServiceServer
}

func TestTxServiceTestSuite(t *testing.T) {
	suite.Run(t, new(TxServiceTestSuite))
}

func (s *TxServiceTestSuite) SetupTest() {
	encCfg := moduletestutil.MakeTestEncodingConfig()
	txBytes, err := encCfg.TxConfig.TxEncoder()(encCfg.TxConfig.NewTxBuilder().GetTx())
	s.Require().NoError(err)

	s.node = &ctxRecordingClient{txBytes: txBytes, ctxs: map[string]context.Context{}}
	clientCtx := client.Context{}.WithClient(s.node).WithTxConfig(encCfg.TxConfig)
	s.server = authtx.NewTxServer(clientCtx, nil, encCfg.InterfaceRegistry)
}

func (s *TxServiceTestSuite) TestRequestContextReachesNode() {
	testCases := []struct {
		name     string
		call     func(ctx context.Context) error
		expCalls []string
	}{
		{
			name: "GetTxsEvent",
			call: func(ctx context.Context) error {
				_, err := s.server.GetTxsEvent(ctx, &txtypes.GetTxsEventRequest{Query: "message.sender='cosmos1'", Page: 1, Limit: 1})
				return err
			},
			expCalls: []string{"TxSearch", "Block"},
		},
		{
			name: "GetTx",
			call: func(ctx context.Context) error {
				_, err := s.server.GetTx(ctx, &txtypes.GetTxRequest{Hash: "AB"})
				return err
			},
			expCalls: []string{"Tx", "Block"},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx := context.WithValue(context.Background(), ctxKey{}, tc.name)

			s.Require().NoError(tc.call(ctx))
			s.Require().Len(s.node.ctxs, len(tc.expCalls))
			for _, method := range tc.expCalls {
				s.Require().Contains(s.node.ctxs, method)
				s.Require().Equal(tc.name, s.node.ctxs[method].Value(ctxKey{}), method)
			}
		})
	}
}

// blockClient serves a single block with the given txs.
type blockClient struct {
	client.MockClient
	txs []cmttypes.Tx
}

func (c blockClient) Block(_ context.Context, height *int64) (*coretypes.ResultBlock, error) {
	return &coretypes.ResultBlock{Block: cmttypes.MakeBlock(*height, c.txs, nil, nil)}, nil
}

func TestGetBlockWithTxsPagination(t *testing.T) {
	interfaceRegistry := testutil.CodecOptions{}.NewInterfaceRegistry()
	std.RegisterInterfaces(interfaceRegistry)
	txConfig := authtx.NewTxConfig(codec.NewProtoCodec(interfaceRegistry), authtx.DefaultSignModes)

	memos := []string{"tx0", "tx1", "tx2"}
	blockTxs := make([]cmttypes.Tx, len(memos))
	for i, memo := range memos {
		builder := txConfig.NewTxBuilder()
		builder.SetMemo(memo)
		bz, err := txConfig.TxEncoder()(builder.GetTx())
		require.NoError(t, err)
		blockTxs[i] = bz
	}

	clientCtx := client.Context{}.WithTxConfig(txConfig).WithClient(blockClient{txs: blockTxs})
	srv := authtx.NewTxServer(clientCtx, nil, interfaceRegistry)
	ctx := sdk.NewContext(nil, cmtproto.Header{Height: 1}, false, log.NewNopLogger())

	tests := []struct {
		name       string
		pagination *query.PageRequest
		want       []string
	}{
		{"no pagination", nil, []string{"tx0", "tx1", "tx2"}},
		{"explicit limit", &query.PageRequest{Limit: 2}, []string{"tx0", "tx1"}},
		{"offset without limit", &query.PageRequest{Offset: 1}, []string{"tx1", "tx2"}},
		{"count_total without limit", &query.PageRequest{CountTotal: true}, []string{"tx0", "tx1", "tx2"}},
		{"reverse", &query.PageRequest{Reverse: true}, []string{"tx2", "tx1", "tx0"}},
		{"reverse with limit", &query.PageRequest{Reverse: true, Limit: 2}, []string{"tx2", "tx1"}},
		{"reverse with offset", &query.PageRequest{Reverse: true, Offset: 1}, []string{"tx1", "tx0"}},
		{"reverse with offset and limit", &query.PageRequest{Reverse: true, Offset: 1, Limit: 1}, []string{"tx1"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := srv.GetBlockWithTxs(ctx, &txtypes.GetBlockWithTxsRequest{Height: 1, Pagination: tc.pagination})
			require.NoError(t, err)

			got := make([]string, len(res.Txs))
			for i, theTx := range res.Txs {
				got[i] = theTx.Body.Memo
			}
			require.Equal(t, tc.want, got)
			require.Equal(t, uint64(len(memos)), res.Pagination.Total)
		})
	}
}
